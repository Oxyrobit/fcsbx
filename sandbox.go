package main

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

type Sandbox struct {
	Name      string    `json:"name"`
	Template  string    `json:"template"`
	Rootfs    string    `json:"rootfs"` // exact template image, pinned at creation
	Workspace string    `json:"workspace"`
	CPUs      int       `json:"cpus"`
	MemMiB    int       `json:"mem_mib"`
	DiskGiB   int       `json:"disk_gib"`
	Allow     []string  `json:"allow,omitempty"`
	GitRW     bool      `json:"git_rw,omitempty"`    // disable read-only .git guard
	KnownGit  []string  `json:"known_git,omitempty"` // .git entries accepted by the user
	LastTap   *int      `json:"last_tap,omitempty"`  // preferred tap: keeps the guest gateway stable
	Volumes   []Volume  `json:"volumes,omitempty"`
	Ports     []Port    `json:"ports,omitempty"`
	Env       []string  `json:"env,omitempty"`   // KEY=VALUE baked at creation (may hold secrets: file is 0600)
	Clone     bool      `json:"clone,omitempty"` // guest works on a private git clone, host repo shared read-only
	Created   time.Time `json:"created"`
}

// Runtime is written by the supervisor while the VM runs.
type Runtime struct {
	PID     int    `json:"pid"`
	Tap     int    `json:"tap"`
	GuestIP string `json:"guest_ip"`
	HostIP  string `json:"host_ip"`
}

func (s *Sandbox) dir() string          { return sandboxDir(s.Name) }
func (s *Sandbox) path(f string) string { return filepath.Join(s.dir(), f) }

func loadSandbox(name string) (*Sandbox, error) {
	data, err := os.ReadFile(filepath.Join(sandboxDir(name), "sandbox.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no sandbox %q", name)
		}
		return nil, err
	}
	var s Sandbox
	return &s, json.Unmarshal(data, &s)
}

func allSandboxes() []*Sandbox {
	ents, _ := os.ReadDir(filepath.Join(dataDir(), "sandboxes"))
	var out []*Sandbox
	for _, e := range ents {
		if s, err := loadSandbox(e.Name()); err == nil {
			out = append(out, s)
		}
	}
	return out
}

func writeJSON(p string, v any) error {
	data, _ := json.MarshalIndent(v, "", "  ")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (s *Sandbox) runtime() (*Runtime, bool) {
	if !s.running() {
		return nil, false
	}
	data, err := os.ReadFile(s.path("run.json"))
	if err != nil {
		return nil, false
	}
	var r Runtime
	if json.Unmarshal(data, &r) != nil {
		return nil, false
	}
	return &r, true
}

// running: the supervisor holds an exclusive flock on run.lock for the VM lifetime.
func (s *Sandbox) running() bool {
	f, err := os.OpenFile(s.path("run.lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return false
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return true
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func flockNB(p string) (*os.File, bool) {
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, false
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, false
	}
	return f, true
}

// ---- run / create ----

var nameRe = regexp.MustCompile(`[^a-z0-9-]+`)

func cmdRun(args []string, attach bool) error {
	cmdName := map[bool]string{true: "run", false: "create"}[attach]
	fs := flag.NewFlagSet(cmdName, flag.ExitOnError)
	fs.Usage = flagUsage(cmdName)
	name := fs.String("name", "", "sandbox name")
	tpl := fs.String("template", "claude", "template")
	cpus := fs.Int("cpus", 4, "vCPUs")
	mem := fs.Int("memory", 4096, "RAM MiB")
	disk := fs.Int("disk", 20, "writable layer GiB")
	shell := fs.Bool("shell", false, "attach bash instead of claude")
	gitRW := fs.Bool("git-rw", false, "let the guest write .git (hooks/config run on the host!)")
	clone := fs.Bool("clone", false, "work on a private git clone inside the VM")
	rm := fs.Bool("rm", false, "remove the sandbox when the session ends")
	var detach bool
	fs.BoolVar(&detach, "d", false, "start without attaching")
	fs.BoolVar(&detach, "detach", false, "start without attaching")
	var workdir string
	fs.StringVar(&workdir, "w", "", "session working directory")
	fs.StringVar(&workdir, "workdir", "", "session working directory")
	var allow, volSpecs, portSpecs, envSpecs, envFiles multiFlag
	fs.Var(&allow, "allow", "extra allowed domain")
	fs.Var(&volSpecs, "v", "volume HOST:GUEST[:ro|rw]")
	fs.Var(&volSpecs, "volume", "volume HOST:GUEST[:ro|rw]")
	fs.Var(&portSpecs, "p", "publish [[HOST_IP:]HOST_PORT:]GUEST_PORT")
	fs.Var(&portSpecs, "publish", "publish [[HOST_IP:]HOST_PORT:]GUEST_PORT")
	fs.Var(&envSpecs, "e", "KEY=VALUE or KEY")
	fs.Var(&envSpecs, "env", "KEY=VALUE or KEY")
	fs.Var(&envFiles, "env-file", "file of KEY=VALUE lines")
	fs.Parse(args)
	if !attach && (*shell || *rm || detach || workdir != "") {
		return fmt.Errorf("--shell, --rm, -d and -w only apply to run")
	}
	if *rm && detach {
		return fmt.Errorf("--rm and -d are mutually exclusive")
	}
	rest := fs.Args()
	var extra []string
	for i, a := range rest {
		if a == "--" {
			rest, extra = rest[:i], rest[i+1:]
			break
		}
	}
	dir := "."
	if len(rest) > 0 {
		dir = rest[0]
	}
	if len(rest) > 1 {
		extra = append(rest[1:], extra...)
	}
	ws, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if ws, err = filepath.EvalSymlinks(ws); err != nil {
		return err
	}
	if err := checkWorkspace(ws); err != nil {
		return err
	}
	var vols []Volume
	for _, spec := range volSpecs {
		v, err := parseVolume(spec)
		if err != nil {
			return err
		}
		vols = append(vols, v)
	}
	if err := validateVolumes(vols, ws); err != nil {
		return err
	}
	var ports []Port
	for _, spec := range portSpecs {
		p, err := parsePort(spec)
		if err != nil {
			return err
		}
		ports = append(ports, p)
	}
	env, err := parseEnv(envSpecs, envFiles)
	if err != nil {
		return err
	}
	if *name == "" {
		*name = strings.Trim(nameRe.ReplaceAllString(strings.ToLower("claude-"+filepath.Base(ws)), "-"), "-")
		if old, err := loadSandbox(*name); err == nil && old.Workspace != ws {
			*name = fmt.Sprintf("%s-%x", *name, sha1.Sum([]byte(ws)))[:len(*name)+7]
		}
	}

	sb, err := loadSandbox(*name)
	created := false
	if err != nil {
		if err := portConflict(*name, ports); err != nil {
			return err
		}
		sb = &Sandbox{Name: *name, Template: *tpl, Workspace: ws, CPUs: *cpus, MemMiB: *mem, DiskGiB: *disk,
			Allow: normAllow(allow), GitRW: *gitRW, Volumes: vols, Ports: ports, Env: env, Clone: *clone}
		if err := createSandbox(sb); err != nil {
			return err
		}
		created = true
		fmt.Printf("created %s (workspace %s%s)\n", sb.Name, ws, map[bool]string{true: ", clone mode", false: ""}[sb.Clone])
		for _, v := range vols {
			fmt.Printf("  volume %s\n", v)
		}
		for _, p := range ports {
			fmt.Printf("  port %s\n", p)
		}
	} else {
		if sb.Workspace != ws {
			return fmt.Errorf("sandbox %s is bound to %s", sb.Name, sb.Workspace)
		}
		if len(vols) > 0 && !slices.Equal(vols, sb.Volumes) {
			return fmt.Errorf("volumes of %s are fixed at creation (%d defined): fcsbx rm %s, then create it again", sb.Name, len(sb.Volumes), sb.Name)
		}
		if *clone != sb.Clone && *clone {
			return fmt.Errorf("%s already exists without --clone (fcsbx rm %s first)", sb.Name, sb.Name)
		}
		if len(ports) > 0 {
			fmt.Fprintln(os.Stderr, "fcsbx: -p ignored for an existing sandbox (use fcsbx port publish)")
		}
	}
	if !attach {
		return nil
	}
	if err := startSandbox(sb.Name); err != nil {
		return err
	}
	if detach {
		fmt.Println(sb.Name)
		return nil
	}
	ses := session{env: env, workdir: workdir, wait: *rm}
	if !*shell {
		ses.cmd = append([]string{"claude"}, extra...)
	}
	if created {
		ses.env = nil // baked into the sandbox; on re-attach -e applies to this session only
	}
	err = sb.attach(ses)
	if *rm {
		if sb.Clone {
			if ferr := fetchClone(sb); ferr != nil {
				fmt.Fprintln(os.Stderr, "fcsbx: fetch before --rm failed, sandbox kept:", ferr)
				return err
			}
		}
		stopSandbox(sb.Name)
		os.RemoveAll(sb.dir())
		fmt.Fprintln(os.Stderr, "removed", sb.Name)
	}
	return err
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// checkWorkspace refuses to expose $HOME (or /) to the guest: it would hand over
// ~/.ssh, ~/.claude credentials, ~/.config/fcsbx...
func checkWorkspace(ws string) error {
	st, err := os.Stat(ws)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("workspace %s is not a directory", ws)
	}
	h, _ := filepath.EvalSymlinks(home())
	if ws == "/" || ws == h || strings.HasPrefix(h+"/", ws+"/") {
		return fmt.Errorf("refusing to share %s: it contains your home directory (credentials, ssh keys)", ws)
	}
	for _, p := range []string{dataDir(), configDir(), filepath.Join(h, ".ssh"), filepath.Join(h, ".claude")} {
		if ws == p || strings.HasPrefix(ws+"/", p+"/") {
			return fmt.Errorf("refusing to share %s (sensitive path)", ws)
		}
	}
	return nil
}

func createSandbox(sb *Sandbox) error {
	name := sb.Name
	if nameRe.MatchString(name) || name == "" {
		return fmt.Errorf("invalid name %q (a-z 0-9 -)", name)
	}
	rootfs, err := currentRootfs(sb.Template)
	if err != nil {
		return err
	}
	sb.Rootfs, sb.Created = rootfs, time.Now()
	if sb.Clone && !isGitTopLevel(sb.Workspace) {
		return fmt.Errorf("--clone needs %s to be the top level of a git repository (with a .git directory)", sb.Workspace)
	}
	// .git present before the sandbox ever ran: trusted baseline
	if sb.KnownGit, err = findGitPathsAll(sb.gitRoots()); err != nil {
		return err
	}
	if sb.GitRW && !sb.Clone {
		fmt.Fprintln(os.Stderr, "fcsbx: WARNING --git-rw: the guest can plant git hooks/config that run on the host")
	}
	if err := os.MkdirAll(sb.dir(), 0700); err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(sb.dir())
		}
	}()
	// writable layer: sparse file + empty ext4 (overlay upper, mounted by fcsbx-init)
	up := sb.path("upper.ext4")
	if err := os.WriteFile(up, nil, 0600); err != nil {
		return err
	}
	if err := os.Truncate(up, int64(sb.DiskGiB)<<30); err != nil {
		return err
	}
	mkfs := "/sbin/mkfs.ext4"
	if _, err := os.Stat(mkfs); err != nil {
		mkfs = "mkfs.ext4"
	}
	if out, err := exec.Command(mkfs, "-q", "-F", "-L", "fcsbx-upper", "-m", "0", up).CombinedOutput(); err != nil {
		return fmt.Errorf("mkfs.ext4: %v: %s", err, out)
	}
	// per-sandbox ssh identity
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "fcsbx-"+name,
		"-f", sb.path("id_ed25519")).CombinedOutput(); err != nil {
		return fmt.Errorf("ssh-keygen: %v: %s", err, out)
	}
	if err := writeJSON(sb.path("sandbox.json"), sb); err != nil {
		return err
	}
	ok = true
	return nil
}

// ---- start / stop / rm ----

func startSandbox(name string) error {
	sb, err := loadSandbox(name)
	if err != nil {
		return err
	}
	if !sb.running() {
		// a .git that appeared while the guest ran may carry host-executed hooks
		if warnNewGit(sb) {
			return fmt.Errorf("refusing to start: new .git in a shared directory (fcsbx check NAME)")
		}
		self, _ := os.Executable()
		logf, err := os.OpenFile(sb.path("supervisor.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			return err
		}
		c := exec.Command(self, "_supervise", name)
		c.Stdout, c.Stderr = logf, logf
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := c.Start(); err != nil {
			return err
		}
		logf.Close()
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		fmt.Fprintf(os.Stderr, "starting %s", name)
		t0 := time.Now()
		for {
			select {
			case <-done:
				fmt.Fprintln(os.Stderr)
				tail, _ := os.ReadFile(sb.path("supervisor.log"))
				return fmt.Errorf("supervisor exited:\n%s", tail)
			case <-time.After(200 * time.Millisecond):
			}
			if rt, ok := sb.runtime(); ok && sshReady(sb, rt) {
				fmt.Fprintf(os.Stderr, " ready in %.1fs (%s)\n", time.Since(t0).Seconds(), rt.GuestIP)
				checkVolumesMounted(sb, rt)
				return ensureClone(sb, rt)
			}
			if time.Since(t0) > 90*time.Second {
				fmt.Fprintln(os.Stderr)
				return fmt.Errorf("timeout waiting for guest ssh (fcsbx logs --serial %s)", name)
			}
			fmt.Fprint(os.Stderr, ".")
		}
	}
	return nil
}

// checkVolumesMounted warns when the guest did not mount a volume (template built
// before volume support: its fcsbx-init ignores fcsbx.vol).
func checkVolumesMounted(sb *Sandbox, rt *Runtime) {
	if len(sb.Volumes) == 0 {
		return
	}
	var script []string
	for _, v := range sb.Volumes {
		script = append(script, "mountpoint -q "+shQuote(v.Guest)+" || echo "+shQuote(v.Guest))
	}
	out, err := exec.Command("ssh", append(sshArgs(sb, rt, false), strings.Join(script, "; "))...).Output()
	if err == nil && len(strings.TrimSpace(string(out))) > 0 {
		fmt.Fprintf(os.Stderr, "fcsbx: WARNING volumes not mounted in %s: %s\n  (template too old? fcsbx template build, then recreate the sandbox)\n",
			sb.Name, strings.Join(strings.Fields(string(out)), " "))
	}
}

func sshReady(sb *Sandbox, rt *Runtime) bool {
	c, err := net.DialTimeout("tcp", rt.GuestIP+":22", 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return exec.Command("ssh", append(sshArgs(sb, rt, false), "true")...).Run() == nil
}

func stopSandbox(name string) error {
	sb, err := loadSandbox(name)
	if err != nil {
		return err
	}
	rt, ok := sb.runtime()
	if !ok {
		return nil
	}
	syscall.Kill(rt.PID, syscall.SIGTERM)
	for i := 0; i < 300 && sb.running(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if sb.running() {
		return fmt.Errorf("still running (pid %d)", rt.PID)
	}
	fmt.Println("stopped", name)
	warnNewGit(sb)
	return nil
}

func cmdRm(args []string) error {
	force := false
	var names []string
	for _, a := range args {
		if a == "-f" || a == "--force" {
			force = true
		} else {
			names = append(names, a)
		}
	}
	return forEachName(names, func(n string) error {
		sb, err := loadSandbox(n)
		if err != nil {
			return err
		}
		if sb.running() {
			if !force {
				return fmt.Errorf("running (stop it or use -f)")
			}
			if err := stopSandbox(n); err != nil {
				return err
			}
		}
		fmt.Println("removed", n)
		return os.RemoveAll(sb.dir())
	})
}

func cmdLs(args []string) error {
	if slices.Contains(args, "-q") || slices.Contains(args, "--quiet") {
		for _, sb := range allSandboxes() {
			fmt.Println(sb.Name)
		}
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tIP\tTEMPLATE\tCPU/MEM\tVOLS\tPORTS\tWORKSPACE")
	for _, sb := range allSandboxes() {
		state, ip := "stopped", "-"
		if rt, ok := sb.runtime(); ok {
			state, ip = "running", rt.GuestIP
		}
		var ports []string
		for _, p := range sb.Ports {
			ports = append(ports, fmt.Sprintf("%d->%d", p.HostPort, p.GuestPort))
		}
		pstr := strings.Join(ports, ",")
		if pstr == "" {
			pstr = "-"
		}
		ws := sb.Workspace
		if sb.Clone {
			ws += " (clone)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d/%dM\t%d\t%s\t%s\n", sb.Name, state, ip, sb.Template, sb.CPUs, sb.MemMiB, len(sb.Volumes), pstr, ws)
	}
	return tw.Flush()
}

// ---- ssh ----

// sshOpts: options shared by ssh, scp and git (GIT_SSH_COMMAND); no spaces in values.
func sshOpts(sb *Sandbox) []string {
	return []string{"-i", sb.path("id_ed25519"), "-o", "IdentitiesOnly=yes",
		// host key is regenerated per sandbox on a private point-to-point link
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR", "-o", "ConnectTimeout=2", "-o", "BatchMode=yes"}
}

func sshArgs(sb *Sandbox, rt *Runtime, tty bool) []string {
	a := sshOpts(sb)
	if tty {
		a = append(a, "-t", "-o", "SendEnv=TERM COLORTERM")
	}
	return append(a, "agent@"+rt.GuestIP)
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// session describes what to run over ssh in the guest.
type session struct {
	cmd     []string // argv (quoted); nil = interactive login shell
	script  string   // shell snippet instead of cmd
	env     []string // KEY=VALUE for this session, on top of the sandbox's baked env
	workdir string   // absolute or relative to the workspace
	wait    bool     // run ssh as a child (needed for --rm) instead of exec'ing it
}

// attach runs a session in the workspace through a login shell (so /etc/profile.d
// proxy settings apply). Env values travel on ssh stdin into a 0600 file that the
// session sources and deletes: they never appear on a command line.
func (sb *Sandbox) attach(ses session) error {
	rt, ok := sb.runtime()
	if !ok {
		return fmt.Errorf("%s is not running", sb.Name)
	}
	wd := sb.Workspace
	if ses.workdir != "" {
		wd = ses.workdir
		if !filepath.IsAbs(wd) {
			wd = filepath.Join(sb.Workspace, wd)
		}
	}
	pre := ""
	if env := mergeEnv(sb.Env, ses.env); len(env) > 0 {
		var b strings.Builder
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			b.WriteString("export " + k + "=" + shQuote(v) + "\n")
		}
		f := fmt.Sprintf(".fcsbx/env.%d", time.Now().UnixNano())
		c := exec.Command("ssh", append(sshArgs(sb, rt, false), "umask 077 && mkdir -p ~/.fcsbx && cat > ~/"+f)...)
		c.Stdin = strings.NewReader(b.String())
		if out, err := c.CombinedOutput(); err != nil {
			return fmt.Errorf("sending env: %v: %s", err, out)
		}
		pre = ". ~/" + f + " && rm -f ~/" + f + " && "
	}
	script := "cd " + shQuote(wd) + " && " + pre + "exec bash -l"
	switch {
	case ses.script != "":
		script = "cd " + shQuote(wd) + " && " + pre + "exec bash -lc " + shQuote(ses.script)
	case len(ses.cmd) > 0:
		q := make([]string, len(ses.cmd))
		for i, c := range ses.cmd {
			q[i] = shQuote(c)
		}
		script = "cd " + shQuote(wd) + " && " + pre + "exec bash -lc " + shQuote("exec "+strings.Join(q, " "))
	}
	if ses.wait {
		c := exec.Command("ssh", append(sshArgs(sb, rt, true), script)...)
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		return c.Run()
	}
	return sshRun(sb, rt, script)
}

func sshRun(sb *Sandbox, rt *Runtime, script string) error {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return err
	}
	argv := append([]string{"ssh"}, sshArgs(sb, rt, true)...)
	argv = append(argv, script)
	return syscall.Exec(sshPath, argv, os.Environ())
}

func cmdShell(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("sandbox name required")
	}
	if err := startSandbox(args[0]); err != nil {
		return err
	}
	sb, _ := loadSandbox(args[0])
	if len(args) > 1 { // ssh semantics: words joined, interpreted by the guest shell
		return sb.attach(session{script: strings.Join(args[1:], " ")})
	}
	return sb.attach(session{})
}

func cmdLogs(args []string) error {
	file := "proxy.log"
	var name string
	for _, a := range args {
		switch a {
		case "--serial":
			file = "serial.log"
		case "--supervisor":
			file = "supervisor.log"
		default:
			name = a
		}
	}
	sb, err := loadSandbox(name)
	if err != nil {
		return err
	}
	f, err := os.Open(sb.path(file))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(os.Stdout, f)
	return err
}

// ---- supervisor (detached, one per running sandbox) ----

func supervise(name string) error {
	sb, err := loadSandbox(name)
	if err != nil {
		return err
	}
	lock, ok := flockNB(sb.path("run.lock"))
	if !ok {
		return fmt.Errorf("already running")
	}
	defer lock.Close()

	// claim a free tap
	taps := existingTaps()
	if len(taps) == 0 {
		return fmt.Errorf("no %s* taps: run `sudo fcsbx setup`", tapPrefix)
	}
	tap := -1
	if sb.LastTap != nil { // sticky: try the previous tap first
		taps = append([]int{*sb.LastTap}, taps...)
	}
	for _, i := range taps {
		if _, err := os.Stat("/sys/class/net/" + tapName(i)); err != nil {
			continue
		}
		os.MkdirAll(filepath.Join(dataDir(), "locks"), 0700)
		if f, ok := flockNB(filepath.Join(dataDir(), "locks", tapName(i)+".lock")); ok {
			defer f.Close()
			tap = i
			break
		}
	}
	if tap < 0 {
		return fmt.Errorf("all %d taps busy (sudo fcsbx setup --taps N)", len(taps))
	}
	rt := &Runtime{PID: os.Getpid(), Tap: tap, GuestIP: guestIP(tap), HostIP: hostIP(tap)}
	if sb.LastTap == nil || *sb.LastTap != tap {
		sb.LastTap = &tap
		if err := writeJSON(sb.path("sandbox.json"), sb); err != nil {
			return err
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// egress proxy + anthropic credential proxy bound on the host side of this tap only
	logf, err := os.OpenFile(sb.path("proxy.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer logf.Close()
	stopProxy, err := startProxies(ctx, rt.HostIP, sb, logf)
	if err != nil {
		return err
	}
	defer stopProxy()

	chBin, err := hostBin("cloud-hypervisor", "FCSBX_CH")
	if err != nil {
		return err
	}
	vfsBin, err := hostBin("virtiofsd", "FCSBX_VIRTIOFSD")
	if err != nil {
		return err
	}
	wsSock, apiSock := sb.path("ws.sock"), sb.path("api.sock")
	os.Remove(wsSock)
	os.Remove(apiSock)

	// one virtiofsd per share: the workspace (tag ws) and each volume (tag volN)
	type share struct {
		tag, sock, dir string
		rw             bool
	}
	shares := []share{{"ws", wsSock, sb.Workspace, !sb.Clone}} // clone mode: host repo read-only
	for i, v := range sb.Volumes {
		shares = append(shares, share{fmt.Sprintf("vol%d", i), sb.path(fmt.Sprintf("vol%d.sock", i)), v.Host, v.RW})
	}
	fsArgs := []string{"--fs"}
	for _, sh := range shares {
		os.Remove(sh.sock)
		args := []string{"--socket-path", sh.sock, "--shared-dir", sh.dir,
			"--sandbox", "namespace", "--cache", "auto", "--inode-file-handles=never",
			"--xattr", "--log-level", "warn"}
		var roPaths []string
		if sh.rw && !sb.GitRW {
			if roPaths, err = findGitPaths(sh.dir); err != nil {
				return err
			}
		}
		if !sh.rw {
			args = append(args, "--readonly") // enforced by virtiofsd on the host
		}
		fmt.Printf("share %s %s (%s): read-only .git guard: %d path(s)\n", sh.tag, sh.dir, map[bool]string{true: "rw", false: "ro"}[sh.rw], len(roPaths))
		vfs := virtiofsdCmd(vfsBin, args, roPaths)
		vfs.Stdout, vfs.Stderr = os.Stdout, os.Stderr
		if err := vfs.Start(); err != nil {
			return fmt.Errorf("virtiofsd %s: %w", sh.tag, err)
		}
		defer vfs.Process.Kill()
		if !waitFile(sh.sock, 5*time.Second) {
			return fmt.Errorf("virtiofsd socket %s did not appear", sh.tag)
		}
		fsArgs = append(fsArgs, "tag="+sh.tag+",socket="+sh.sock)
	}

	pub, err := os.ReadFile(sb.path("id_ed25519.pub"))
	if err != nil {
		return err
	}
	cmdline := strings.Join([]string{
		"console=ttyS0", "root=/dev/vda", "ro", "rootfstype=ext4", "init=/sbin/fcsbx-init", "quiet",
		"fcsbx.ip=" + rt.GuestIP + "/30", "fcsbx.gw=" + rt.HostIP,
		"fcsbx.ws=" + sb.Workspace, // validated: no spaces allowed below
		"fcsbx.key=" + base64.StdEncoding.EncodeToString(pub),
		"fcsbx.name=" + sb.Name,
	}, " ")
	if len(sb.Volumes) > 0 {
		cmdline += " fcsbx.vol=" + volumesArg(sb.Volumes)
	}
	if sb.Clone {
		cmdline += " fcsbx.clone=1"
	}
	if len(cmdline) > 2000 {
		return fmt.Errorf("kernel command line too long (%d > 2000 bytes): shorten paths or use fewer volumes", len(cmdline))
	}
	if strings.ContainsAny(sb.Workspace, " \t\n\"'") {
		return fmt.Errorf("workspace path with spaces/quotes not supported")
	}
	mac := fmt.Sprintf("06:fc:5b:00:%02x:02", tap)
	chArgs := []string{
		"--kernel", kernelPath(),
		"--cmdline", cmdline,
		"--cpus", fmt.Sprintf("boot=%d", sb.CPUs),
		"--memory", fmt.Sprintf("size=%dM,shared=on", sb.MemMiB),
		"--disk", "path=" + sb.Rootfs + ",readonly=on,image_type=raw",
		"path=" + sb.path("upper.ext4") + ",image_type=raw",
		"--net", "tap=" + tapName(tap) + ",mac=" + mac,
		"--rng", "src=/dev/urandom",
		"--serial", "file=" + sb.path("serial.log"),
		"--console", "off",
		"--api-socket", "path=" + apiSock,
	}
	ch := exec.Command(chBin, append(chArgs, fsArgs...)...)
	ch.Stdout, ch.Stderr = os.Stdout, os.Stderr
	ch.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := ch.Start(); err != nil {
		return fmt.Errorf("cloud-hypervisor: %w", err)
	}
	if err := writeJSON(sb.path("run.json"), rt); err != nil {
		ch.Process.Kill()
		return err
	}
	defer os.Remove(sb.path("run.json"))
	fmt.Printf("%s supervisor pid %d: tap %s guest %s ch pid %d\n", time.Now().Format(time.RFC3339), rt.PID, tapName(tap), rt.GuestIP, ch.Process.Pid)

	exited := make(chan error, 1)
	go func() { exited <- ch.Wait() }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGUSR1)

	// published ports: host listeners relayed to the guest, reloaded on SIGUSR1
	pm := newPortManager(rt.GuestIP, sb.path("ports-status.json"))
	pm.apply(sb.Ports)
	defer pm.closeAll()
	defer os.Remove(sb.path("ports-status.json"))

wait:
	for {
		select {
		case err := <-exited:
			fmt.Println("vm exited:", err)
			return nil
		case s := <-sig:
			if s == syscall.SIGUSR1 {
				if cur, err := loadSandbox(sb.Name); err == nil {
					pm.apply(cur.Ports)
				}
				continue
			}
			fmt.Println("got", s, "- shutting down guest")
			break wait
		}
	}
	// graceful: flush the writable layer, poweroff via ssh, then ACPI power button, then kill.
	// The explicit sync matters: the overlay upper fs cannot be unmounted at shutdown
	// and systemd's final sync does not reach it (data written just before stop was lost).
	exec.Command("ssh", append(sshArgs(sb, rt, false), "sudo sync -f / ; sync ; sudo systemctl poweroff")...).Run()
	select {
	case <-exited:
		fmt.Println("vm powered off")
		return nil
	case <-time.After(15 * time.Second):
	}
	chAPI(apiSock, "PUT", "vm.power-button")
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		fmt.Println("killing vm")
		ch.Process.Kill()
		<-exited
	}
	return nil
}

func waitFile(p string, d time.Duration) bool {
	for t := time.Now(); time.Since(t) < d; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// chAPI calls the cloud-hypervisor REST API over its unix socket.
func chAPI(sock, method, endpoint string) error {
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}}
	req, _ := http.NewRequest(method, "http://localhost/api/v1/"+endpoint, nil)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
