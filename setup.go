package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Network layout: tap fcsbxN, host 10.213.N.1/30, guest 10.213.N.2/30.
const (
	tapPrefix  = "fcsbx"
	proxyPort  = 3128 // forward proxy (allowlist)
	apiPort    = 8080 // Anthropic reverse proxy (credential injection)
	netService = "/etc/systemd/system/fcsbx-net.service"
	netBin     = "/usr/local/libexec/fcsbx-net"
)

func tapName(i int) string { return fmt.Sprintf("%s%d", tapPrefix, i) }
func hostIP(i int) string  { return fmt.Sprintf("10.213.%d.1", i) }
func guestIP(i int) string { return fmt.Sprintf("10.213.%d.2", i) }

// cmdSetup runs as root: creates user-owned persistent taps so that cloud-hypervisor
// never needs privileges, and an nftables table that confines sandbox traffic to
// the sandbox's own proxy ports on the host. Idempotent.
func cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	fs.Usage = flagUsage("setup")
	n := fs.Int("taps", 16, "number of taps (max concurrent sandboxes)")
	u := fs.String("user", os.Getenv("SUDO_USER"), "owner of the taps")
	install := fs.Bool("install", false, "install a systemd unit re-running setup at boot")
	fs.Parse(args)
	if os.Geteuid() != 0 {
		return fmt.Errorf("setup must run as root (sudo %s setup)", os.Args[0])
	}
	if *u == "" || *u == "root" {
		return fmt.Errorf("--user required (non-root owner of the taps)")
	}
	if *n < 1 || *n > 250 {
		return fmt.Errorf("--taps must be 1..250")
	}
	usr, err := user.Lookup(*u)
	if err != nil {
		return err
	}
	for i := 0; i < *n; i++ {
		t := tapName(i)
		if _, err := os.Stat("/sys/class/net/" + t); err != nil {
			if err := run("ip", "tuntap", "add", "dev", t, "mode", "tap", "user", usr.Uid, "group", usr.Gid); err != nil {
				return err
			}
		}
		run("ip", "addr", "flush", "dev", t)
		if err := run("ip", "addr", "add", hostIP(i)+"/30", "dev", t); err != nil {
			return err
		}
		os.WriteFile("/proc/sys/net/ipv6/conf/"+t+"/disable_ipv6", []byte("1"), 0644)
		if err := run("ip", "link", "set", t, "up"); err != nil {
			return err
		}
	}
	// remove taps beyond n (from a previous larger setup)
	for _, i := range existingTaps() {
		if i >= *n {
			run("ip", "link", "del", tapName(i))
		}
	}

	var b strings.Builder
	b.WriteString("table inet fcsbx\ndelete table inet fcsbx\ntable inet fcsbx {\n")
	b.WriteString("  chain input {\n    type filter hook input priority -10; policy accept;\n")
	b.WriteString("    iifname \"" + tapPrefix + "*\" ct state established,related accept\n")
	for i := 0; i < *n; i++ {
		fmt.Fprintf(&b, "    iifname %q ip daddr %s tcp dport { %d, %d } accept\n", tapName(i), hostIP(i), proxyPort, apiPort)
	}
	b.WriteString("    iifname \"" + tapPrefix + "*\" counter drop\n  }\n")
	b.WriteString("  chain forward {\n    type filter hook forward priority -10; policy accept;\n")
	b.WriteString("    iifname \"" + tapPrefix + "*\" counter drop\n    oifname \"" + tapPrefix + "*\" counter drop\n  }\n}\n")
	nft := exec.Command("nft", "-f", "-")
	nft.Stdin = strings.NewReader(b.String())
	nft.Stdout, nft.Stderr = os.Stdout, os.Stderr
	if err := nft.Run(); err != nil {
		return fmt.Errorf("nft: %w", err)
	}

	if *install {
		self, _ := os.Executable()
		os.MkdirAll(filepath.Dir(netBin), 0755)
		data, err := os.ReadFile(self)
		if err != nil {
			return err
		}
		// root-owned copy: a boot-time root unit must not execute a user-writable binary
		if err := os.WriteFile(netBin, data, 0755); err != nil {
			return err
		}
		unit := fmt.Sprintf(`[Unit]
Description=fcsbx sandbox taps and nftables
After=network-pre.target nftables.service
Before=network.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=%s setup --taps %d --user %s

[Install]
WantedBy=multi-user.target
`, netBin, *n, *u)
		if err := os.WriteFile(netService, []byte(unit), 0644); err != nil {
			return err
		}
		run("systemctl", "daemon-reload")
		if err := run("systemctl", "enable", "fcsbx-net.service"); err != nil {
			return err
		}
		fmt.Println("installed", netService)
	}
	fmt.Printf("ok: %d taps (%s0..%s%d) owned by %s, nftables table inet fcsbx loaded\n", *n, tapPrefix, tapPrefix, *n-1, *u)
	return nil
}

func existingTaps() []int {
	ents, _ := os.ReadDir("/sys/class/net")
	var out []int
	for _, e := range ents {
		if s, ok := strings.CutPrefix(e.Name(), tapPrefix); ok {
			if i, err := strconv.Atoi(s); err == nil {
				out = append(out, i)
			}
		}
	}
	sort.Ints(out)
	return out
}

func run(name string, args ...string) error {
	c := exec.Command(name, args...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func lookPath(name string) (string, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s not found (put it in %s or PATH)", name, filepath.Join(dataDir(), "bin"))
	}
	return p, nil
}

func cmdDoctor() error {
	ok := true
	check := func(what string, err error) {
		if err != nil {
			ok = false
			fmt.Printf("  FAIL %-22s %v\n", what, err)
		} else {
			fmt.Printf("  ok   %s\n", what)
		}
	}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err == nil {
		f.Close()
	}
	check("/dev/kvm rw", err)
	_, err = hostBin("cloud-hypervisor", "FCSBX_CH")
	check("cloud-hypervisor", err)
	_, err = hostBin("virtiofsd", "FCSBX_VIRTIOFSD")
	check("virtiofsd", err)
	_, err = os.Stat(kernelPath())
	check("kernel "+kernelPath(), err)
	_, err = lookPath("docker")
	check("docker (template build)", err)
	_, err = lookPath("ssh")
	check("ssh", err)
	if t := existingTaps(); len(t) == 0 {
		check("taps", fmt.Errorf("none: run `sudo %s setup`", os.Args[0]))
	} else {
		check(fmt.Sprintf("taps (%d)", len(t)), nil)
	}
	_, err = currentRootfs("claude")
	check("template claude", err)
	_, err = loadCredential()
	check("anthropic credential", err)
	if !ok {
		return fmt.Errorf("some checks failed")
	}
	return nil
}
