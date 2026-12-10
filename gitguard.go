package main

// Git guard: the workspace is shared read-write with the guest, but anything under
// .git (hooks, config: core.fsmonitor, core.pager, aliases, filters...) is code the
// HOST runs on routine git commands, and none of it shows up in `git diff`.
// So every .git found in the workspace is bind-mounted read-only in a private
// user+mount namespace in which virtiofsd runs: enforced by the host kernel, the
// guest (even root) cannot write it. A .git created later by the guest cannot be
// pre-protected: it is detected and reported (start/stop/check).

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"syscall"
)

const maxWalk = 2_000_000

const guestUID = 1000 // user "agent" in the templates

// findGitPaths returns every entry named .git (dir: repo, file: submodule/worktree).
func findGitPaths(ws string) ([]string, error) {
	var out []string
	n := 0
	err := filepath.WalkDir(ws, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable subtree: skip
		}
		if n++; n > maxWalk {
			return fmt.Errorf("workspace too large to scan (> %d entries)", maxWalk)
		}
		if d.Name() == ".git" && p != ws {
			out = append(out, p)
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// newGitPaths: .git entries present now but not known when the sandbox last booted.
func (s *Sandbox) newGitPaths() ([]string, error) {
	cur, err := findGitPaths(s.Workspace)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, p := range s.KnownGit {
		known[p] = true
	}
	var added []string
	for _, p := range cur {
		if !known[p] {
			added = append(added, p)
		}
	}
	return added, nil
}

func warnNewGit(s *Sandbox) bool {
	added, err := s.newGitPaths()
	if err != nil {
		fmt.Fprintln(os.Stderr, "fcsbx: git scan:", err)
		return false
	}
	if len(added) == 0 {
		return false
	}
	fmt.Fprintf(os.Stderr, "\n!!! fcsbx: %d .git apparu(s) dans le workspace de %s depuis le dernier démarrage :\n", len(added), s.Name)
	for _, p := range added {
		fmt.Fprintln(os.Stderr, "    ", p)
	}
	fmt.Fprintln(os.Stderr, "!!! Créé(s) depuis la VM ou par toi ? Un .git peut contenir des hooks / core.fsmonitor")
	fmt.Fprintln(os.Stderr, "!!! exécutés par l'HÔTE au prochain git. Inspecte (cat <.git>/config, ls <.git>/hooks)")
	fmt.Fprintln(os.Stderr, "!!! avant toute commande git dans ces dossiers. `fcsbx check --accept NAME` pour valider.")
	return true
}

func cmdCheck(args []string) error {
	accept := false
	var names []string
	for _, a := range args {
		if a == "--accept" {
			accept = true
		} else {
			names = append(names, a)
		}
	}
	return forEachName(names, func(n string) error {
		sb, err := loadSandbox(n)
		if err != nil {
			return err
		}
		if !warnNewGit(sb) {
			fmt.Printf("%s: aucun nouveau .git (%d connu(s), protection %s)\n", n, len(sb.KnownGit), map[bool]string{true: "désactivée (--git-rw)", false: "lecture seule"}[sb.GitRW])
			return nil
		}
		if accept {
			cur, err := findGitPaths(sb.Workspace)
			if err != nil {
				return err
			}
			sb.KnownGit = cur
			fmt.Println("accepté; protégé(s) en lecture seule au prochain démarrage")
			return writeJSON(sb.path("sandbox.json"), sb)
		}
		return fmt.Errorf("nouveau(x) .git non validé(s)")
	})
}

// virtiofsdCmd builds the virtiofsd command; unless git-rw, it is wrapped in
// `fcsbx _vfs` running in a fresh user+mount namespace that applies ro binds first.
func virtiofsdCmd(vfsBin string, vfsArgs []string, roPaths []string) *exec.Cmd {
	if len(roPaths) == 0 {
		c := exec.Command(vfsBin, vfsArgs...)
		c.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		return c
	}
	self, _ := os.Executable()
	// In the wrapper namespace the host user is uid/gid 0 (needed to keep CAP_SYS_ADMIN
	// across exec for the mounts); translate it back to the guest's agent (1000).
	vfsArgs = append(vfsArgs,
		fmt.Sprintf("--translate-uid=map:%d:0:1", guestUID), fmt.Sprintf("--translate-gid=map:%d:0:1", guestUID))
	// _vfs RO_PATH... -- VIRTIOFSD ARGS...
	args := append(append(append([]string{"_vfs"}, roPaths...), "--", vfsBin), vfsArgs...)
	c := exec.Command(self, args...)
	uid, gid := os.Getuid(), os.Getgid()
	c.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig:                  syscall.SIGKILL,
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: uid, Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: gid, Size: 1}},
		GidMappingsEnableSetgroups: false,
	}
	return c
}

// statfs ST_* flags that are locked on unprivileged bind remounts (same values as MS_*).
const lockedFlags = syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC |
	syscall.MS_NOATIME | syscall.MS_NODIRATIME | syscall.MS_RELATIME

// vfsHelper runs inside the new namespaces: private propagation, ro binds, exec virtiofsd.
func vfsHelper(args []string) error {
	sep := slices.Index(args, "--")
	if sep < 0 || sep+1 >= len(args) {
		return fmt.Errorf("_vfs: bad args")
	}
	ro, vfsBin, rest := args[:sep], args[sep+1], args[sep+2:]
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make-rprivate: %w", err)
	}
	for _, p := range ro {
		if err := syscall.Mount(p, p, "", syscall.MS_BIND, ""); err != nil {
			return fmt.Errorf("bind %s: %w", p, err)
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(p, &st); err != nil {
			return err
		}
		fl := uintptr(syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY) | (uintptr(st.Flags) & lockedFlags)
		if err := syscall.Mount("", p, "", fl, ""); err != nil {
			return fmt.Errorf("remount ro %s: %w", p, err)
		}
	}
	return syscall.Exec(vfsBin, append([]string{vfsBin}, rest...), os.Environ())
}
