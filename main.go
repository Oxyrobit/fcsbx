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

func main() {
	if len(os.Args) < 2 {
		printUsage(os.Stderr)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	// `fcsbx CMD --help` (only as first argument: later ones belong to the command,
	// e.g. `fcsbx shell NAME ls --help` or `fcsbx run -- --help`)
	if len(args) > 0 && isHelpFlag(args[0]) && printCmdHelp(os.Stdout, cmd) {
		return
	}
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
		err = cmdLs(args)
	case "port":
		err = cmdPort(args)
	case "allow":
		err = cmdAllow(args)
	case "cp":
		err = cmdCp(args)
	case "inspect":
		err = cmdInspect(args)
	case "prune":
		err = cmdPrune(args)
	case "df":
		err = cmdDf()
	case "completion":
		err = cmdCompletion(args)
	case "fetch":
		err = cmdFetch(args)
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
	case "version", "--version", "-v":
		fmt.Println("fcsbx", version)
	case "-h", "--help", "help":
		if len(args) > 0 {
			if !printCmdHelp(os.Stdout, args[0]) {
				err = fmt.Errorf("unknown command %q", args[0])
			}
		} else {
			printUsage(os.Stdout)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		printUsage(os.Stderr)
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
