package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// version is overridden at build time: go build -ldflags "-X main.version=v0.2.0"
var version = "dev"

type cmdDoc struct {
	name, usage, summary, details string
}

var commands = []cmdDoc{
	{"setup", "sudo fcsbx setup [--taps N] [--user USER] [--install]",
		"one-time host network setup (root)",
		`Creates N persistent tap interfaces fcsbx0..fcsbx<N-1> owned by USER, so that
cloud-hypervisor never needs privileges, and loads the nftables table "inet fcsbx":
a sandbox may only reach its own proxy ports (3128, 8080) on the host side of its
tap; no forwarding, no IPv6, no sandbox-to-sandbox traffic. Idempotent.

Options:
  --taps N     number of taps = max concurrent sandboxes (default 16, max 250)
  --user USER  owner of the taps (default: $SUDO_USER)
  --install    copy the binary to /usr/local/libexec/fcsbx-net (root-owned) and enable
               fcsbx-net.service to recreate taps + rules at boot

Network: tap fcsbxN, host 10.213.N.1/30, guest 10.213.N.2/30.`},
	{"doctor", "fcsbx doctor", "check prerequisites",
		`Checks /dev/kvm access, cloud-hypervisor, virtiofsd, guest kernel, docker, ssh,
taps, the default template and an Anthropic credential. Exit status 1 if anything fails.`},
	{"template", "fcsbx template build [--name NAME] [--dir DIR] | ls | prune",
		"build / list / prune rootfs templates",
		`build  Builds DIR/Dockerfile with docker (default: the embedded "claude" template:
       Ubuntu 24.04 + systemd + sshd + the host's Claude Code binary), then flattens
       it into a read-only ext4 image templates/NAME/rootfs-<timestamp>.ext4.
       /sbin/fcsbx-init is always injected. A custom template needs a user "agent"
       (uid 1000), sshd and systemd.
       Existing sandboxes keep the image they were created with.
ls     Lists images; * marks the current one, with the number of sandboxes using it.
prune  Deletes images that are neither current nor used by a sandbox.`},
	{"run", "fcsbx run [OPTIONS] [DIR] [-- CLAUDE_ARGS...]",
		"create/start the sandbox for DIR and attach Claude",
		`DIR defaults to the current directory. The sandbox is named claude-<dirname>
(a hash suffix is added if that name is taken by another directory); it is created
on first use, started if stopped, then Claude Code (bypassPermissions) is launched
over ssh in DIR, mounted at the same path inside the VM.

Options:
  --name NAME       sandbox name (a-z 0-9 -)
  --template T      template (default claude)
  --cpus N          vCPUs (default 4)
  --memory MIB      RAM in MiB (default 4096)
  --disk GIB        size of the writable layer, sparse (default 20)
  --allow DOMAIN    extra allowed egress domain, repeatable; *.example.com = subdomains
  -v, --volume HOST:GUEST[:ro|rw]
                    extra shared directory, repeatable (max 8). READ-ONLY by default
                    (unlike docker); ro is enforced on the host. Directories only.
                    Fixed at creation: rm + create to change them.
  -p, --publish [[HOST_IP:]HOST_PORT:]GUEST_PORT
                    publish a guest TCP port on the host, repeatable. Host IP defaults
                    to 127.0.0.1 (not 0.0.0.0). Applied at creation; later changes:
                    fcsbx port publish/unpublish
  -e, --env KEY=VALUE|KEY
                    environment variable, repeatable (bare KEY: value from your shell).
                    Baked into the sandbox at creation; on re-attach, session only
  --env-file FILE   KEY=VALUE lines (# comments), repeatable; -e wins
  --clone           git workflow: the host repo is shared READ-ONLY and the agent works
                    on a private clone inside the VM (same path, origin = host repo).
                    Get its branches with: fcsbx fetch NAME
  --git-rw          let the guest write .git (default: read-only, see SECURITY)
  --shell           attach bash instead of claude
  -w, --workdir DIR session working directory (absolute or relative to the workspace)
  -d, --detach      create/start and print the name, do not attach
  --rm              remove the sandbox when the session ends (clone mode: fetch first)

Examples:
  fcsbx run
  fcsbx run ~/src/app --allow api.example.com
  fcsbx run -v ~/datasets:/data -v ~/.cache/pip:/home/agent/.cache/pip:rw
  fcsbx run -p 3000 -e NODE_ENV=development
  fcsbx run --clone --rm -- -p "fix issue #42 on a new branch"
  fcsbx run -- -p "run the tests and fix failures"`},
	{"create", "fcsbx create [OPTIONS] [DIR]", "create a sandbox without starting it",
		`Same options as run except --shell, --rm, -d, -w. Records the .git
entries present in DIR and in rw volumes as the trusted baseline.`},
	{"start", "fcsbx start NAME...", "boot sandboxes",
		`Boots the VM (detached supervisor) and waits for ssh. Refuses to start if a .git
appeared in the workspace since the last boot (see fcsbx check).`},
	{"stop", "fcsbx stop NAME...", "shut sandboxes down",
		`Clean poweroff (ssh), then ACPI power button, then kill after 20 s.
Reports .git entries created in the workspace while the sandbox ran.`},
	{"rm", "fcsbx rm [-f] NAME...", "delete sandboxes",
		`Deletes the sandbox state (writable layer, ssh key, logs). The workspace directory
on the host is never touched. -f stops a running sandbox first.`},
	{"ls", "fcsbx ls [-q]", "list sandboxes", `-q prints names only. Aliases: list, ps.`},
	{"inspect", "fcsbx inspect NAME...", "show sandbox details (JSON)",
		`Configuration, runtime (pid, tap, IP) and state. Environment values are masked.`},
	{"allow", "fcsbx allow add|rm NAME DOMAIN... | fcsbx allow ls [NAME]", "manage a sandbox's extra allowed domains",
		`DOMAIN: example.com, or *.example.com for its subdomains (not example.com itself).
Applied immediately, also to a running sandbox (the proxy re-reads it on every request).
Domains allowed for every sandbox: ~/.config/fcsbx/allowlist.

Examples:
  fcsbx allow add claude-app example.com '*.example.com'
  fcsbx allow rm claude-app example.com
  fcsbx allow ls`},
	{"port", "fcsbx port publish|unpublish NAME SPEC... | fcsbx port ls [NAME]", "manage published ports",
		`SPEC: [[HOST_IP:]HOST_PORT:]GUEST_PORT[/tcp] (host IP default 127.0.0.1).
Applied immediately to a running sandbox, saved for the next start otherwise.
unpublish matches on HOST_IP:HOST_PORT.

Example: fcsbx port publish claude-app 8080:3000`},
	{"cp", "fcsbx cp NAME:PATH HOSTPATH | fcsbx cp HOSTPATH NAME:PATH", "copy files to/from a sandbox",
		`Recursive copy (scp). Relative guest paths are relative to the workspace.
Starts the sandbox if needed.`},
	{"fetch", "fcsbx fetch NAME...", "get the branches of a --clone sandbox",
		`Fetches every branch of the guest clone into refs/remotes/fcsbx-NAME/* of the
host repository (host hooks disabled). Review, then merge:
  git log -p HEAD..fcsbx-NAME/main && git merge fcsbx-NAME/main`},
	{"prune", "fcsbx prune [-f]", "remove all stopped sandboxes",
		`Asks for confirmation unless -f. Workspaces are never touched; unfetched commits
of --clone sandboxes are lost.`},
	{"df", "fcsbx df", "disk usage of templates and sandboxes",
		`USED is the space really allocated (images and writable layers are sparse).`},
	{"completion", "fcsbx completion bash|zsh", "print a shell completion script",
		`bash: eval "$(fcsbx completion bash)"   (add it to ~/.bashrc)
zsh:  eval "$(fcsbx completion zsh)"    (add it to ~/.zshrc)`},
	{"shell", "fcsbx shell NAME [COMMAND...]", "shell or command inside a sandbox",
		`Starts the sandbox if needed, then opens a login shell in the workspace, or runs
COMMAND (words joined and interpreted by the guest shell, like ssh). Alias: exec.

Example: fcsbx shell claude-app 'sudo apt-get install -y postgresql-client'`},
	{"logs", "fcsbx logs [--serial|--supervisor] NAME", "show sandbox logs",
		`Default: proxy log (ALLOW/DENY of egress requests, API calls with status).
--serial      guest console (kernel + systemd boot)
--supervisor  host-side supervisor, cloud-hypervisor and virtiofsd messages`},
	{"check", "fcsbx check [--accept] NAME...", "report .git created by the guest",
		`A .git created by the guest inside the workspace or a rw volume (e.g. sub/.git with hooks or
core.fsmonitor) would run code on the host at your next git command there. It cannot
be made read-only before it exists, so it is reported here, on stop, and blocks start.
Inspect it (cat <path>/config; ls <path>/hooks), then --accept: it becomes trusted
and read-only for the guest from the next boot.`},
	{"version", "fcsbx version", "print version", ``},
	{"help", "fcsbx help [COMMAND]", "show help", `Also: fcsbx COMMAND --help`},
}

func findCmd(name string) *cmdDoc {
	switch name {
	case "list", "ps":
		name = "ls"
	case "exec":
		name = "shell"
	}
	for i := range commands {
		if commands[i].name == name {
			return &commands[i]
		}
	}
	return nil
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `fcsbx %s - microVM sandboxes for Claude Code (Cloud Hypervisor)

Usage: fcsbx COMMAND [ARGS]

Commands:
`, version)
	for _, c := range commands {
		fmt.Fprintf(w, "  %-10s %s\n", c.name, c.summary)
	}
	fmt.Fprint(w, `
Quick start:
  sudo fcsbx setup --user $USER --install   # once
  fcsbx template build                      # once (and after upgrading Claude Code)
  cd ~/src/project && fcsbx run

Files: ~/.local/share/fcsbx (state), ~/.config/fcsbx/{allowlist,credentials}
Run 'fcsbx help COMMAND' or 'fcsbx COMMAND --help' for details.
`)
}

func printCmdHelp(w io.Writer, name string) bool {
	c := findCmd(name)
	if c == nil {
		return false
	}
	fmt.Fprintf(w, "Usage: %s\n\n%s.\n", c.usage, strings.ToUpper(c.summary[:1])+c.summary[1:])
	if c.details != "" {
		fmt.Fprintf(w, "\n%s\n", c.details)
	}
	return true
}

func isHelpFlag(s string) bool { return s == "-h" || s == "--help" || s == "-help" }

// flagUsage plugs the command help into a flag.FlagSet (used for -h and flag errors).
func flagUsage(name string) func() {
	return func() { printCmdHelp(os.Stderr, name) }
}
