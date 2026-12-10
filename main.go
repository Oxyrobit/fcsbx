// fcsbx: Docker-Sandboxes-like microVM sandboxes for Claude Code, on Cloud Hypervisor.
//
// One shared read-only rootfs per template, one writable overlay disk per sandbox,
// the host project directory shared live through virtio-fs at the same path,
// egress only through a host proxy (domain allowlist + Anthropic credential injection).
package main

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed assets
var assets embed.FS

const usage = `fcsbx - microVM sandboxes for Claude Code (Cloud Hypervisor)

Usage:
  sudo fcsbx setup [--taps N] [--user U] [--install]   one-time host network setup (root)
  fcsbx doctor                                         check prerequisites
  fcsbx template build [--name N] [--dir D]            build rootfs from Dockerfile (default: embedded claude)
  fcsbx template ls | prune

  fcsbx run [opts] [DIR] [-- CLAUDE_ARGS...]           create/start sandbox for DIR and attach Claude
  fcsbx create [opts] [DIR]                            create only
  fcsbx start NAME | stop NAME | rm [-f] NAME...
  fcsbx ls
  fcsbx shell NAME [CMD...]                            ssh into sandbox (bash or command)
  fcsbx logs [--serial|--supervisor] NAME              proxy log (allow/deny) by default
  fcsbx check [--accept] NAME                          report .git created in the workspace by the guest

Options for run/create:
  --name N        sandbox name (default claude-<dirname>)
  --template T    template (default claude)
  --cpus N        vCPUs (default 4)
  --memory MiB    RAM in MiB (default 4096)
  --disk GiB      writable layer size (default 20)
  --allow DOMAIN  extra allowed egress domain (repeatable, *.example.com ok)
  --shell         attach bash instead of claude (run only)
  --git-rw        let the guest write .git (off: every .git is read-only for the guest,
                  since hooks/config there are executed by the HOST)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "setup":
		err = cmdSetup(args)
	case "doctor":
		err = cmdDoctor()
	case "template":
		err = cmdTemplate(args)
	case "run":
		err = cmdRun(args, true)
	case "create":
		err = cmdRun(args, false)
	case "start":
		err = forEachName(args, func(n string) error { return startSandbox(n) })
	case "stop":
		err = forEachName(args, stopSandbox)
	case "rm":
		err = cmdRm(args)
	case "ls", "list", "ps":
		err = cmdLs()
	case "shell", "exec":
		err = cmdShell(args)
	case "logs":
		err = cmdLogs(args)
	case "check":
		err = cmdCheck(args)
	case "_vfs":
		err = vfsHelper(args)
	case "_supervise":
		err = supervise(args[0])
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fcsbx:", err)
		os.Exit(1)
	}
}

func forEachName(names []string, f func(string) error) error {
	if len(names) == 0 {
		return fmt.Errorf("sandbox name required")
	}
	for _, n := range names {
		if err := f(n); err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
	}
	return nil
}

// ---- paths ----

func home() string { h, _ := os.UserHomeDir(); return h }

func dataDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "fcsbx")
	}
	return filepath.Join(home(), ".local/share/fcsbx")
}

func configDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "fcsbx")
	}
	return filepath.Join(home(), ".config/fcsbx")
}

func sandboxDir(name string) string  { return filepath.Join(dataDir(), "sandboxes", name) }
func templateDir(name string) string { return filepath.Join(dataDir(), "templates", name) }

// hostBin finds a helper binary: $FCSBX_<NAME>, then <data>/bin, then PATH.
func hostBin(name, env string) (string, error) {
	if p := os.Getenv(env); p != "" {
		return p, nil
	}
	p := filepath.Join(dataDir(), "bin", name)
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	return lookPath(name)
}

func kernelPath() string {
	if p := os.Getenv("FCSBX_KERNEL"); p != "" {
		return p
	}
	return filepath.Join(dataDir(), "vmlinux")
}
