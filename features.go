package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
)

// ======================= ports =======================

// Port publishes HostIP:HostPort (host) -> guest:GuestPort, TCP only.
type Port struct {
	HostIP    string `json:"host_ip"`
	HostPort  int    `json:"host_port"`
	GuestPort int    `json:"guest_port"`
}

func (p Port) key() string    { return net.JoinHostPort(p.HostIP, strconv.Itoa(p.HostPort)) }
func (p Port) String() string { return fmt.Sprintf("%s->%d/tcp", p.key(), p.GuestPort) }

// parsePort: [[HOST_IP:]HOST_PORT:]GUEST_PORT[/tcp]; host IP defaults to 127.0.0.1
// (not 0.0.0.0 like docker: a dev server should not be exposed to the LAN by default).
func parsePort(spec string) (Port, error) {
	s, proto, _ := strings.Cut(spec, "/")
	if proto != "" && proto != "tcp" {
		return Port{}, fmt.Errorf("port %q: only tcp is supported", spec)
	}
	parts := strings.Split(s, ":")
	p := Port{HostIP: "127.0.0.1"}
	atoi := func(x string) (int, error) {
		n, err := strconv.Atoi(x)
		if err != nil || n < 1 || n > 65535 {
			return 0, fmt.Errorf("port %q: invalid port %q", spec, x)
		}
		return n, nil
	}
	var err error
	switch len(parts) {
	case 1:
		if p.GuestPort, err = atoi(parts[0]); err != nil {
			return p, err
		}
		p.HostPort = p.GuestPort
	case 2:
		if p.HostPort, err = atoi(parts[0]); err != nil {
			return p, err
		}
		if p.GuestPort, err = atoi(parts[1]); err != nil {
			return p, err
		}
	case 3:
		if net.ParseIP(parts[0]) == nil || net.ParseIP(parts[0]).To4() == nil {
			return p, fmt.Errorf("port %q: host IP must be IPv4", spec)
		}
		p.HostIP = parts[0]
		if p.HostPort, err = atoi(parts[1]); err != nil {
			return p, err
		}
		if p.GuestPort, err = atoi(parts[2]); err != nil {
			return p, err
		}
	default:
		return p, fmt.Errorf("port %q: expected [[HOST_IP:]HOST_PORT:]GUEST_PORT[/tcp]", spec)
	}
	if strings.HasPrefix(p.HostIP, "10.213.") {
		return p, fmt.Errorf("port %q: cannot bind on the sandbox network", spec)
	}
	return p, nil
}

// portConflict: host address already claimed by another sandbox (or twice here).
func portConflict(name string, ports []Port) error {
	seen := map[string]bool{}
	for _, p := range ports {
		if seen[p.key()] {
			return fmt.Errorf("host port %s published twice", p.key())
		}
		seen[p.key()] = true
	}
	for _, o := range allSandboxes() {
		if o.Name == name {
			continue
		}
		for _, q := range o.Ports {
			if seen[q.key()] {
				return fmt.Errorf("host port %s already published by sandbox %s", q.key(), o.Name)
			}
		}
	}
	return nil
}

// portManager runs in the supervisor: one TCP listener per published port,
// each connection relayed to guestIP:GuestPort. Reloaded on SIGUSR1.
type portManager struct {
	mu        sync.Mutex
	guestIP   string
	statusF   string
	listeners map[string]net.Listener // by Port.String()
}

type portStatus struct {
	Specs map[string]string `json:"specs"` // Port.String() -> "" (ok) or error
}

func newPortManager(guestIP, statusFile string) *portManager {
	return &portManager{guestIP: guestIP, statusF: statusFile, listeners: map[string]net.Listener{}}
}

func (pm *portManager) apply(ports []Port) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	want := map[string]Port{}
	for _, p := range ports {
		want[p.String()] = p
	}
	for k, l := range pm.listeners {
		if _, ok := want[k]; !ok {
			l.Close()
			delete(pm.listeners, k)
			fmt.Println("port unpublished", k)
		}
	}
	st := portStatus{Specs: map[string]string{}}
	for k, p := range want {
		if _, ok := pm.listeners[k]; ok {
			st.Specs[k] = ""
			continue
		}
		l, err := net.Listen("tcp", p.key())
		if err != nil {
			st.Specs[k] = err.Error()
			fmt.Println("port", k, "error:", err)
			continue
		}
		pm.listeners[k] = l
		st.Specs[k] = ""
		fmt.Println("port published", k)
		go pm.serve(l, p)
	}
	writeJSON(pm.statusF, st)
}

func (pm *portManager) serve(l net.Listener, p Port) {
	target := net.JoinHostPort(pm.guestIP, strconv.Itoa(p.GuestPort))
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			g, err := net.DialTimeout("tcp", target, 5*time.Second)
			if err != nil {
				return
			}
			defer g.Close()
			go func() { io.Copy(g, c); g.(*net.TCPConn).CloseWrite() }()
			io.Copy(c, g)
		}()
	}
}

func (pm *portManager) closeAll() {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for _, l := range pm.listeners {
		l.Close()
	}
}

// fcsbx port publish|unpublish NAME SPEC... | ls [NAME]
func cmdPort(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: fcsbx port publish|unpublish NAME SPEC... | port ls [NAME]")
	}
	switch args[0] {
	case "ls":
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "SANDBOX\tHOST\tGUEST\tSTATUS")
		for _, sb := range allSandboxes() {
			if len(args) > 1 && sb.Name != args[1] {
				continue
			}
			var st portStatus
			running := sb.running()
			if data, err := os.ReadFile(sb.path("ports-status.json")); err == nil {
				json.Unmarshal(data, &st)
			}
			for _, p := range sb.Ports {
				status := "stopped"
				if running {
					status = "ok"
					if e, ok := st.Specs[p.String()]; !ok {
						status = "pending"
					} else if e != "" {
						status = "error: " + e
					}
				}
				fmt.Fprintf(tw, "%s\t%s\t%d/tcp\t%s\n", sb.Name, p.key(), p.GuestPort, status)
			}
		}
		return tw.Flush()
	case "publish", "unpublish":
		if len(args) < 3 {
			return fmt.Errorf("usage: fcsbx port %s NAME [[HOST_IP:]HOST_PORT:]GUEST_PORT...", args[0])
		}
		sb, err := loadSandbox(args[1])
		if err != nil {
			return err
		}
		var changed []Port
		for _, spec := range args[2:] {
			p, err := parsePort(spec)
			if err != nil {
				return err
			}
			changed = append(changed, p)
		}
		ports := slices.Clone(sb.Ports)
		if args[0] == "publish" {
			for _, p := range changed {
				if !slices.Contains(ports, p) {
					ports = append(ports, p)
				}
			}
			if err := portConflict(sb.Name, ports); err != nil {
				return err
			}
		} else {
			ports = slices.DeleteFunc(ports, func(p Port) bool {
				for _, c := range changed {
					if c.HostIP == p.HostIP && c.HostPort == p.HostPort {
						return true
					}
				}
				return false
			})
		}
		sb.Ports = ports
		if err := writeJSON(sb.path("sandbox.json"), sb); err != nil {
			return err
		}
		if rt, ok := sb.runtime(); ok {
			return reloadPorts(sb, rt, changed, args[0] == "publish")
		}
		fmt.Println("saved; applied at next start")
		return nil
	}
	return fmt.Errorf("unknown port subcommand %q", args[0])
}

// reloadPorts signals the supervisor and waits for its status on the changed ports.
func reloadPorts(sb *Sandbox, rt *Runtime, changed []Port, publish bool) error {
	os.Remove(sb.path("ports-status.json"))
	if err := syscall.Kill(rt.PID, syscall.SIGUSR1); err != nil {
		return err
	}
	for i := 0; i < 30; i++ {
		time.Sleep(100 * time.Millisecond)
		data, err := os.ReadFile(sb.path("ports-status.json"))
		if err != nil {
			continue
		}
		var st portStatus
		if json.Unmarshal(data, &st) != nil {
			continue
		}
		var errs []string
		var failed []Port
		for _, p := range changed {
			e, ok := st.Specs[p.String()]
			switch {
			case publish && !ok:
				errs = append(errs, p.String()+": not applied")
				failed = append(failed, p)
			case publish && e != "":
				errs = append(errs, p.String()+": "+e)
				failed = append(failed, p)
			case publish:
				fmt.Println("published", p)
			case !ok:
				fmt.Println("unpublished", p)
			}
		}
		if len(failed) > 0 { // do not keep a port that could not be published
			sb.Ports = slices.DeleteFunc(sb.Ports, func(p Port) bool { return slices.Contains(failed, p) })
			writeJSON(sb.path("sandbox.json"), sb)
			syscall.Kill(rt.PID, syscall.SIGUSR1)
		}
		if len(errs) > 0 {
			return fmt.Errorf("%s (not saved)", strings.Join(errs, "; "))
		}
		return nil
	}
	return fmt.Errorf("supervisor did not answer (fcsbx logs --supervisor %s)", sb.Name)
}

// ======================= env =======================

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// parseEnv: KEY=VALUE, or bare KEY taken from the current environment (skipped if unset).
func parseEnv(specs, files []string) ([]string, error) {
	var out []string
	add := func(kv string) error {
		k, v, hasEq := strings.Cut(kv, "=")
		if !envKeyRe.MatchString(k) {
			return fmt.Errorf("invalid environment variable name %q", k)
		}
		if !hasEq {
			var ok bool
			if v, ok = os.LookupEnv(k); !ok {
				return nil
			}
		}
		out = slices.DeleteFunc(out, func(e string) bool { return strings.HasPrefix(e, k+"=") })
		out = append(out, k+"="+v)
		return nil
	}
	for _, f := range files { // files first: --env wins
		fh, err := os.Open(f)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(fh)
		for sc.Scan() {
			l := strings.TrimSpace(sc.Text())
			if l == "" || l[0] == '#' {
				continue
			}
			if err := add(strings.TrimPrefix(l, "export ")); err != nil {
				fh.Close()
				return nil, fmt.Errorf("%s: %w", f, err)
			}
		}
		fh.Close()
	}
	for _, s := range specs {
		if err := add(s); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func mergeEnv(base, over []string) []string {
	out := slices.Clone(base)
	for _, kv := range over {
		k, _, _ := strings.Cut(kv, "=")
		out = slices.DeleteFunc(out, func(e string) bool { return strings.HasPrefix(e, k+"=") })
		out = append(out, kv)
	}
	return out
}

// ======================= cp =======================

// fcsbx cp SRC DST, one side being NAME:PATH (relative guest paths = workspace).
func cmdCp(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: fcsbx cp NAME:PATH HOSTPATH | HOSTPATH NAME:PATH")
	}
	split := func(s string) (*Sandbox, string, bool) {
		n, p, ok := strings.Cut(s, ":")
		if !ok || strings.Contains(n, "/") || n == "" {
			return nil, s, false
		}
		sb, err := loadSandbox(n)
		if err != nil {
			return nil, s, false
		}
		return sb, p, true
	}
	sbS, pS, guestS := split(args[0])
	sbD, pD, guestD := split(args[1])
	if guestS == guestD {
		return fmt.Errorf("exactly one of SRC and DST must be NAME:PATH")
	}
	sb, gp := sbS, pS
	if guestD {
		sb, gp = sbD, pD
	}
	if !filepath.IsAbs(gp) {
		gp = filepath.Join(sb.Workspace, gp)
	}
	if err := startSandbox(sb.Name); err != nil {
		return err
	}
	rt, _ := sb.runtime()
	remote := "agent@" + rt.GuestIP + ":" + gp
	a := append(sshOpts(sb), "-r", "-p")
	if guestS {
		a = append(a, remote, pD)
	} else {
		a = append(a, pS, remote)
	}
	c := exec.Command("scp", a...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

// ======================= inspect / prune / df =======================

func cmdInspect(args []string) error {
	return forEachName(args, func(n string) error {
		sb, err := loadSandbox(n)
		if err != nil {
			return err
		}
		masked := *sb // env values may be secrets
		masked.Env = make([]string, len(sb.Env))
		for i, kv := range sb.Env {
			k, _, _ := strings.Cut(kv, "=")
			masked.Env[i] = k + "=***"
		}
		out := map[string]any{"sandbox": masked, "state": "stopped", "dir": sb.dir()}
		if rt, ok := sb.runtime(); ok {
			out["state"], out["runtime"] = "running", rt
		}
		data, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(data))
		return nil
	})
}

func cmdPrune(args []string) error {
	force := slices.Contains(args, "-f") || slices.Contains(args, "--force")
	var victims []*Sandbox
	for _, sb := range allSandboxes() {
		if !sb.running() {
			victims = append(victims, sb)
		}
	}
	if len(victims) == 0 {
		fmt.Println("no stopped sandbox")
		return nil
	}
	for _, sb := range victims {
		extra := ""
		if sb.Clone {
			extra = "  (clone mode: unfetched commits will be lost)"
		}
		fmt.Printf("  %s\t%s%s\n", sb.Name, sb.Workspace, extra)
	}
	if !force {
		fmt.Printf("Remove these %d stopped sandboxes (workspaces are kept)? [y/N] ", len(victims))
		l, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(l)); a != "y" && a != "yes" {
			return fmt.Errorf("aborted")
		}
	}
	for _, sb := range victims {
		if err := os.RemoveAll(sb.dir()); err != nil {
			return err
		}
		fmt.Println("removed", sb.Name)
	}
	return nil
}

// allocated returns (logical size, bytes actually used on disk) of a sparse file.
func allocated(p string) (int64, int64) {
	var st syscall.Stat_t
	if syscall.Stat(p, &st) != nil {
		return 0, 0
	}
	return st.Size, st.Blocks * 512
}

func human(n int64) string {
	const u = 1024
	if n < u {
		return fmt.Sprintf("%dB", n)
	}
	d, e := int64(u), 0
	for m := n / u; m >= u; m /= u {
		d *= u
		e++
	}
	return fmt.Sprintf("%.1f%c", float64(n)/float64(d), "KMGTPE"[e])
}

func cmdDf() error {
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TYPE\tNAME\tUSED\tSIZE\tPATH")
	var total int64
	imgs, _ := filepath.Glob(filepath.Join(dataDir(), "templates", "*", "rootfs-*.ext4"))
	sort.Strings(imgs)
	used := usedRootfs()
	for _, img := range imgs {
		sz, use := allocated(img)
		total += use
		fmt.Fprintf(tw, "template\t%s/%s (%d sandboxes)\t%s\t%s\t%s\n", filepath.Base(filepath.Dir(img)),
			strings.TrimSuffix(filepath.Base(img), ".ext4"), used[img], human(use), human(sz), img)
	}
	for _, sb := range allSandboxes() {
		sz, use := allocated(sb.path("upper.ext4"))
		total += use
		fmt.Fprintf(tw, "sandbox\t%s\t%s\t%s\t%s\n", sb.Name, human(use), human(sz), sb.path("upper.ext4"))
	}
	fmt.Fprintf(tw, "total\t\t%s\t\t\n", human(total))
	return tw.Flush()
}

// ======================= completion =======================

const bashCompletion = `# fcsbx bash completion: eval "$(fcsbx completion bash)"
_fcsbx() {
  local cur=${COMP_WORDS[COMP_CWORD]} cmd=${COMP_WORDS[1]}
  local cmds="%s"
  if [ "$COMP_CWORD" -eq 1 ]; then COMPREPLY=($(compgen -W "$cmds" -- "$cur")); return; fi
  case "$cmd" in
    start|stop|rm|shell|exec|logs|check|inspect|fetch)
      COMPREPLY=($(compgen -W "$(fcsbx ls -q 2>/dev/null)" -- "$cur")) ;;
    allow)
      if [ "$COMP_CWORD" -eq 2 ]; then COMPREPLY=($(compgen -W "add rm ls" -- "$cur"))
      else COMPREPLY=($(compgen -W "$(fcsbx ls -q 2>/dev/null)" -- "$cur")); fi ;;
    port)
      if [ "$COMP_CWORD" -eq 2 ]; then COMPREPLY=($(compgen -W "publish unpublish ls" -- "$cur"))
      else COMPREPLY=($(compgen -W "$(fcsbx ls -q 2>/dev/null)" -- "$cur")); fi ;;
    template) [ "$COMP_CWORD" -eq 2 ] && COMPREPLY=($(compgen -W "build ls prune" -- "$cur")) ;;
    completion) COMPREPLY=($(compgen -W "bash zsh" -- "$cur")) ;;
    help) COMPREPLY=($(compgen -W "$cmds" -- "$cur")) ;;
    cp) COMPREPLY=($(compgen -W "$(fcsbx ls -q 2>/dev/null | sed 's/$/:/')" -- "$cur")); compopt -o nospace 2>/dev/null ;;
  esac
}
complete -o default -F _fcsbx fcsbx
`

func cmdCompletion(args []string) error {
	var names []string
	for _, c := range commands {
		names = append(names, c.name)
	}
	script := fmt.Sprintf(bashCompletion, strings.Join(names, " "))
	if len(args) == 0 {
		return fmt.Errorf("usage: fcsbx completion bash|zsh")
	}
	switch args[0] {
	case "bash":
		fmt.Print(script)
	case "zsh":
		fmt.Print("# fcsbx zsh completion: eval \"$(fcsbx completion zsh)\"\nautoload -U +X bashcompinit && bashcompinit\n" + script)
	default:
		return fmt.Errorf("unsupported shell %q (bash, zsh)", args[0])
	}
	return nil
}

// ======================= clone mode =======================

// In clone mode the host repository is shared read-only at cloneSrc; the guest
// works on its own clone at the workspace path (origin = the host repo).
const cloneSrc = "/mnt/fcsbx-src"

func isGitTopLevel(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil && st.IsDir()
}

// ensureClone clones the host repo inside the guest on first boot.
func ensureClone(sb *Sandbox, rt *Runtime) error {
	if !sb.Clone {
		return nil
	}
	ident := ""
	for _, k := range []string{"user.name", "user.email"} {
		if out, err := exec.Command("git", "config", "--global", "--get", k).Output(); err == nil {
			ident += " && git -C " + shQuote(sb.Workspace) + " config " + k + " " + shQuote(strings.TrimSpace(string(out)))
		}
	}
	script := "test -e " + shQuote(sb.Workspace+"/.git") + " || { git clone -q " + cloneSrc + " " + shQuote(sb.Workspace) +
		ident + " && echo cloned; }"
	out, err := exec.Command("ssh", append(sshArgs(sb, rt, false), script)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("guest git clone: %v: %s", err, out)
	}
	if strings.Contains(string(out), "cloned") {
		fmt.Fprintf(os.Stderr, "cloned %s into the sandbox (private repository; get commits back with: fcsbx fetch %s)\n", sb.Workspace, sb.Name)
	}
	return nil
}

// fetchClone brings the guest's branches into refs/remotes/fcsbx-NAME/* of the host repo.
func fetchClone(sb *Sandbox) error {
	if !sb.Clone {
		return fmt.Errorf("%s is not a --clone sandbox (its workspace is shared directly)", sb.Name)
	}
	if err := startSandbox(sb.Name); err != nil {
		return err
	}
	rt, _ := sb.runtime()
	remote := "fcsbx-" + sb.Name
	c := exec.Command("git", "-C", sb.Workspace, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"fetch", "--no-tags", "--prune", "ssh://agent@"+rt.GuestIP+sb.Workspace,
		"+refs/heads/*:refs/remotes/"+remote+"/*")
	c.Env = append(os.Environ(), "GIT_SSH_COMMAND=ssh "+strings.Join(sshOpts(sb), " "))
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("git fetch: %w", err)
	}
	out, _ := exec.Command("git", "-C", sb.Workspace, "for-each-ref", "--format=  %(refname:short)  %(objectname:short) %(subject)",
		"refs/remotes/"+remote).Output()
	fmt.Printf("branches of %s:\n%s", sb.Name, out)
	fmt.Printf("review: git log -p HEAD..%s/<branch>   merge: git merge %s/<branch>\n", remote, remote)
	return nil
}

func cmdFetch(args []string) error {
	return forEachName(args, func(n string) error {
		sb, err := loadSandbox(n)
		if err != nil {
			return err
		}
		return fetchClone(sb)
	})
}

// ======================= allow =======================

var domainRe = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9-]{2,63}$`)

func parseDomain(s string) (string, error) {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
	if strings.Contains(d, "://") || strings.ContainsAny(d, "/:") || !domainRe.MatchString(d) {
		return "", fmt.Errorf("invalid domain %q (want example.com or *.example.com, no scheme/port/path)", s)
	}
	return d, nil
}

// normAllow lowercases --allow values given at creation; invalid ones are kept
// as typed (they simply never match) to stay compatible with older sandboxes.
func normAllow(in []string) []string {
	var out []string
	for _, s := range in {
		if d, err := parseDomain(s); err == nil {
			s = d
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// fcsbx allow add|rm NAME DOMAIN... | ls [NAME]
func cmdAllow(args []string) error {
	usage := fmt.Errorf("usage: fcsbx allow add|rm NAME DOMAIN... | allow ls [NAME]")
	if len(args) == 0 {
		return usage
	}
	switch args[0] {
	case "ls":
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "SANDBOX\tDOMAIN")
		for _, sb := range allSandboxes() {
			if len(args) > 1 && sb.Name != args[1] {
				continue
			}
			for _, d := range sb.Allow {
				fmt.Fprintf(tw, "%s\t%s\n", sb.Name, d)
			}
		}
		tw.Flush()
		fmt.Printf("(+ global list for all sandboxes: %s)\n", allowlistPath())
		return nil
	case "add", "rm":
		if len(args) < 3 {
			return usage
		}
		sb, err := loadSandbox(args[1])
		if err != nil {
			return err
		}
		if args[0] == "add" {
			for _, s := range args[2:] {
				if _, err := parseDomain(s); err != nil {
					return err
				}
			}
		}
		allow := slices.Clone(sb.Allow)
		for _, s := range args[2:] {
			d, err := parseDomain(s)
			if err != nil && args[0] == "add" {
				return err
			}
			if err != nil {
				d = s
			}
			if args[0] == "add" {
				if slices.Contains(allow, d) {
					fmt.Println("already allowed", d)
					continue
				}
				allow = append(allow, d)
				fmt.Println("allowed", d)
			} else {
				n := len(allow)
				allow = slices.DeleteFunc(allow, func(x string) bool { return x == d })
				if len(allow) == n {
					fmt.Println("not in list", d)
				} else {
					fmt.Println("removed", d)
				}
			}
		}
		sb.Allow = allow
		return writeJSON(sb.path("sandbox.json"), sb)
	}
	return usage
}
