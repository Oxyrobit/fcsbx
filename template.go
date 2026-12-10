package main

import (
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// mkfsImage converts a `docker export` tarball into an ext4 image (mkfs.ext4 -d
// reads tarballs since e2fsprogs 1.47.1; needs libarchive). Runs in a container so
// file ownership is preserved without host root.
const mkfsImage = "fcsbx-mkfs:1"
const mkfsDockerfile = `FROM debian:trixie
RUN apt-get update && apt-get install -y --no-install-recommends e2fsprogs libarchive13t64 && rm -rf /var/lib/apt/lists/*
ENV LANG=C.UTF-8 LC_ALL=C.UTF-8
`

func cmdTemplate(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("template build|ls|prune")
	}
	switch args[0] {
	case "build":
		fs := flag.NewFlagSet("template build", flag.ExitOnError)
		fs.Usage = flagUsage("template")
		name := fs.String("name", "claude", "template name")
		dir := fs.String("dir", "", "build context with a Dockerfile (default: embedded claude template)")
		fs.Parse(args[1:])
		return buildTemplate(*name, *dir)
	case "ls":
		ents, _ := os.ReadDir(filepath.Join(dataDir(), "templates"))
		used := usedRootfs()
		for _, e := range ents {
			cur, _ := currentRootfs(e.Name())
			imgs, _ := filepath.Glob(filepath.Join(templateDir(e.Name()), "rootfs-*.ext4"))
			for _, img := range imgs {
				mark := " "
				if img == cur {
					mark = "*"
				}
				fmt.Printf("%s %-10s %s  (%d sandboxes)\n", mark, e.Name(), filepath.Base(img), used[img])
			}
		}
		return nil
	case "prune":
		used := usedRootfs()
		imgs, _ := filepath.Glob(filepath.Join(dataDir(), "templates", "*", "rootfs-*.ext4"))
		for _, img := range imgs {
			cur, _ := currentRootfs(filepath.Base(filepath.Dir(img)))
			if img != cur && used[img] == 0 {
				fmt.Println("rm", img)
				os.Remove(img)
			}
		}
		return nil
	}
	return fmt.Errorf("unknown template subcommand %q", args[0])
}

// currentRootfs resolves templates/<name>/current -> rootfs-<ts>.ext4.
func currentRootfs(name string) (string, error) {
	p, err := filepath.EvalSymlinks(filepath.Join(templateDir(name), "current"))
	if err != nil {
		return "", fmt.Errorf("template %q not built (fcsbx template build --name %s)", name, name)
	}
	return p, nil
}

func usedRootfs() map[string]int {
	m := map[string]int{}
	for _, sb := range allSandboxes() {
		m[sb.Rootfs]++
	}
	return m
}

func buildTemplate(name, dir string) error {
	docker, err := lookPath("docker")
	if err != nil {
		return err
	}
	ctx, err := os.MkdirTemp("", "fcsbx-tpl-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(ctx)

	if dir == "" {
		if name != "claude" {
			return fmt.Errorf("--dir required for a non-default template")
		}
		if err := copyEmbedded("assets/claude", ctx); err != nil {
			return err
		}
	} else if err := run("cp", "-a", dir+"/.", ctx); err != nil {
		return err
	}
	// guest init shim is always injected
	initData, _ := assets.ReadFile("assets/fcsbx-init")
	if err := os.WriteFile(filepath.Join(ctx, "fcsbx-init"), initData, 0755); err != nil {
		return err
	}
	// Claude Code binary from the host install (same version as the host)
	if _, err := os.Stat(filepath.Join(ctx, "claude")); err != nil {
		if src, err := exec.LookPath("claude"); err == nil {
			src, _ = filepath.EvalSymlinks(src)
			if err := run("cp", src, filepath.Join(ctx, "claude")); err != nil {
				return err
			}
		}
	}

	tag := "fcsbx-tpl:" + name
	fmt.Println("==> docker build", tag)
	if err := run(docker, "build", "-t", tag, ctx); err != nil {
		return err
	}
	if exec.Command(docker, "image", "inspect", mkfsImage).Run() != nil {
		fmt.Println("==> building", mkfsImage)
		b := exec.Command(docker, "build", "-q", "-t", mkfsImage, "-")
		b.Stdin = strings.NewReader(mkfsDockerfile)
		b.Stdout, b.Stderr = os.Stdout, os.Stderr
		if err := b.Run(); err != nil {
			return err
		}
	}

	out, err := exec.Command(docker, "create", tag, "/bin/true").Output()
	if err != nil {
		return fmt.Errorf("docker create: %w", err)
	}
	cid := strings.TrimSpace(string(out))
	defer exec.Command(docker, "rm", "-f", cid).Run()

	tdir := templateDir(name)
	if err := os.MkdirAll(tdir, 0755); err != nil {
		return err
	}
	img := fmt.Sprintf("rootfs-%s.ext4", time.Now().Format("20060102-150405"))
	fmt.Println("==> export + mkfs.ext4", filepath.Join(tdir, img))
	exp := exec.Command(docker, "export", cid)
	mk := exec.Command(docker, "run", "--rm", "-i", "--network", "none", "-v", tdir+":/out", mkfsImage, "sh", "-ec",
		fmt.Sprintf(`cat > /tmp/r.tar
SZ=$(( $(stat -c%%s /tmp/r.tar) / 1048576 * 13 / 10 + 512 ))
mkfs.ext4 -q -L fcsbx-root -m 0 -d /tmp/r.tar -F /out/%[1]s ${SZ}M
chown %[2]d:%[3]d /out/%[1]s
echo "size ${SZ}M"`, img, os.Getuid(), os.Getgid()))
	pipe, err := exp.StdoutPipe()
	if err != nil {
		return err
	}
	mk.Stdin = pipe
	mk.Stdout, mk.Stderr, exp.Stderr = os.Stdout, os.Stderr, os.Stderr
	if err := exp.Start(); err != nil {
		return err
	}
	if err := mk.Run(); err != nil {
		exp.Process.Kill()
		return fmt.Errorf("mkfs: %w", err)
	}
	if err := exp.Wait(); err != nil {
		return fmt.Errorf("docker export: %w", err)
	}
	// rootfs is shared read-only by every sandbox: make that explicit on disk too
	os.Chmod(filepath.Join(tdir, img), 0444)
	cur := filepath.Join(tdir, "current")
	os.Remove(cur + ".tmp")
	if err := os.Symlink(img, cur+".tmp"); err != nil {
		return err
	}
	if err := os.Rename(cur+".tmp", cur); err != nil {
		return err
	}
	fmt.Printf("ok: template %s -> %s (existing sandboxes keep their rootfs; `fcsbx template prune` cleans unused)\n", name, img)
	return nil
}

func copyEmbedded(root, dst string) error {
	return fs.WalkDir(assets, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		t := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(t, 0755)
		}
		in, err := assets.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.Create(t)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}

func sortedKeys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for s := range m {
		k = append(k, s)
	}
	sort.Strings(k)
	return k
}
