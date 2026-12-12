package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Default egress allowlist ("balanced"-like). Written to ~/.config/fcsbx/allowlist
// on first use; edit that file to change the global policy (re-read on every request).
const defaultAllowlist = `# fcsbx egress allowlist: one domain per line, "*.domain" matches subdomains only.
# Re-read on every request. Per-sandbox extras: fcsbx run --allow DOMAIN
# Anthropic API is reached through the credential proxy (ANTHROPIC_BASE_URL), not here.

# git forges
github.com
*.github.com
*.githubusercontent.com
gitlab.com
codeload.github.com
# language registries
registry.npmjs.org
registry.yarnpkg.com
pypi.org
files.pythonhosted.org
proxy.golang.org
sum.golang.org
storage.googleapis.com
crates.io
index.crates.io
static.crates.io
static.rust-lang.org
rubygems.org
repo.maven.apache.org
# distro packages
archive.ubuntu.com
security.ubuntu.com
ports.ubuntu.com
deb.debian.org
# docs
docs.anthropic.com
docs.claude.com
`

// Policy is re-read on every request: the global allowlist file and the
// sandbox's own "allow" list (sandbox.json), so `fcsbx allow` applies live.
type Policy struct {
	name string
}

func (p *Policy) extra() []string {
	if p.name == "" {
		return nil
	}
	sb, err := loadSandbox(p.name)
	if err != nil {
		return nil
	}
	return sb.Allow
}

func allowlistPath() string { return filepath.Join(configDir(), "allowlist") }

func (p *Policy) allowed(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	data, err := os.ReadFile(allowlistPath())
	if err != nil {
		os.MkdirAll(configDir(), 0700)
		os.WriteFile(allowlistPath(), []byte(defaultAllowlist), 0600)
		data = []byte(defaultAllowlist)
	}
	rules := append(strings.Split(string(data), "\n"), p.extra()...)
	for _, r := range rules {
		r = strings.ToLower(strings.TrimSpace(r))
		if r == "" || r[0] == '#' {
			continue
		}
		if s, ok := strings.CutPrefix(r, "*."); ok {
			if strings.HasSuffix(host, "."+s) {
				return true
			}
		} else if host == r {
			return true
		}
	}
	return false
}

// safeDialer refuses non-public destinations, so an allowed name resolving to
// loopback / RFC1918 / link-local cannot be used to reach host or LAN services.
var safeDialer = &net.Dialer{
	Timeout: 15 * time.Second,
	Control: func(network, address string, _ syscall.RawConn) error {
		host, _, _ := net.SplitHostPort(address)
		ip := net.ParseIP(host)
		if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
			ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
			return fmt.Errorf("destination %s not allowed", address)
		}
		return nil
	},
}

var outTransport = &http.Transport{
	Proxy:               nil,
	DialContext:         safeDialer.DialContext,
	ForceAttemptHTTP2:   true,
	MaxIdleConns:        50,
	IdleConnTimeout:     90 * time.Second,
	TLSHandshakeTimeout: 15 * time.Second,
}

type proxyLog struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *proxyLog) printf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.w, time.Now().Format("15:04:05 ")+format+"\n", a...)
}

func startProxies(ctx context.Context, hostIP string, sb *Sandbox, w io.Writer) (func(), error) {
	lg := &proxyLog{w: w}
	pol := &Policy{name: sb.Name}

	target, _ := url.Parse("https://api.anthropic.com")
	rp := &httputil.ReverseProxy{
		Transport:     outTransport,
		FlushInterval: -1, // SSE streaming
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
			pr.Out.Header.Del("X-Forwarded-For")
			injectCredential(pr.Out.Header)
		},
		ModifyResponse: func(resp *http.Response) error {
			lg.printf("API   %s %s -> %d", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode)
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, r *http.Request, err error) {
			lg.printf("API   %s %s -> error %v", r.Method, r.URL.Path, err)
			http.Error(rw, "fcsbx: "+err.Error(), http.StatusBadGateway)
		},
	}
	api := &http.Server{Handler: rp, ReadHeaderTimeout: 30 * time.Second}

	// a client ignoring NO_PROXY sends its API calls to the egress proxy as
	// http://<own gw>:8080/...: serve them with the same credential proxy
	self := net.JoinHostPort(hostIP, strconv.Itoa(apiPort))
	fwd := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect && r.URL.IsAbs() && r.URL.Scheme == "http" &&
			(r.URL.Host == self || r.URL.Host == "fcsbx-host:"+strconv.Itoa(apiPort)) {
			r.Header.Del("Proxy-Connection")
			r.Header.Del("Proxy-Authorization")
			rp.ServeHTTP(rw, r)
			return
		}
		forwardProxy(rw, r, pol, lg)
	}), ReadHeaderTimeout: 30 * time.Second}

	var ls []net.Listener
	for _, s := range []struct {
		srv  *http.Server
		port int
	}{{fwd, proxyPort}, {api, apiPort}} {
		l, err := net.Listen("tcp", net.JoinHostPort(hostIP, strconv.Itoa(s.port)))
		if err != nil {
			for _, l := range ls {
				l.Close()
			}
			return nil, fmt.Errorf("proxy listen: %w", err)
		}
		ls = append(ls, l)
		go s.srv.Serve(l)
	}
	return func() { fwd.Close(); api.Close() }, nil
}

func forwardProxy(rw http.ResponseWriter, r *http.Request, pol *Policy, lg *proxyLog) {
	if r.Method == http.MethodConnect {
		host, port, err := net.SplitHostPort(r.Host)
		if err != nil || (port != "443" && port != "80") || !pol.allowed(host) {
			lg.printf("DENY  CONNECT %s", r.Host)
			http.Error(rw, "fcsbx: blocked by egress policy: "+r.Host, http.StatusForbidden)
			return
		}
		up, err := safeDialer.DialContext(r.Context(), "tcp", r.Host)
		if err != nil {
			lg.printf("FAIL  CONNECT %s: %v", r.Host, err)
			http.Error(rw, "fcsbx: "+err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := rw.(http.Hijacker)
		if !ok {
			up.Close()
			return
		}
		cl, buf, err := hj.Hijack()
		if err != nil {
			up.Close()
			return
		}
		lg.printf("ALLOW CONNECT %s", r.Host)
		cl.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() {
			if n := buf.Reader.Buffered(); n > 0 {
				b, _ := buf.Reader.Peek(n)
				up.Write(b)
			}
			io.Copy(up, cl)
			up.(*net.TCPConn).CloseWrite()
		}()
		io.Copy(cl, up)
		cl.Close()
		up.Close()
		return
	}
	// plain http absolute-form request (apt over http, etc.)
	if !r.URL.IsAbs() || r.URL.Scheme != "http" || !pol.allowed(r.URL.Hostname()) {
		lg.printf("DENY  %s %s", r.Method, r.URL.String())
		http.Error(rw, "fcsbx: blocked by egress policy: "+r.URL.Host, http.StatusForbidden)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Header.Del("Proxy-Connection")
	out.Header.Del("Proxy-Authorization")
	resp, err := outTransport.RoundTrip(out)
	if err != nil {
		lg.printf("FAIL  %s %s: %v", r.Method, r.URL, err)
		http.Error(rw, "fcsbx: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	lg.printf("ALLOW %s %s -> %d", r.Method, r.URL, resp.StatusCode)
	for k, v := range resp.Header {
		rw.Header()[k] = v
	}
	rw.WriteHeader(resp.StatusCode)
	io.Copy(rw, resp.Body)
}

// ---- credentials: never enter the guest ----

type credential struct {
	apiKey, oauth string
	source        string
}

// loadCredential, in order: $ANTHROPIC_API_KEY / $CLAUDE_CODE_OAUTH_TOKEN of the
// supervisor, ~/.config/fcsbx/credentials (KEY=VALUE, chmod 600), then the host
// Claude Code login (~/.claude/.credentials.json access token, refreshed by the
// host claude; re-read on every request).
func loadCredential() (*credential, error) {
	if v := os.Getenv("ANTHROPIC_API_KEY"); v != "" {
		return &credential{apiKey: v, source: "env ANTHROPIC_API_KEY"}, nil
	}
	if v := os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"); v != "" {
		return &credential{oauth: v, source: "env CLAUDE_CODE_OAUTH_TOKEN"}, nil
	}
	if f, err := os.Open(filepath.Join(configDir(), "credentials")); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			k, v, _ := strings.Cut(strings.TrimSpace(sc.Text()), "=")
			v = strings.Trim(v, `"' `)
			switch k {
			case "ANTHROPIC_API_KEY":
				return &credential{apiKey: v, source: "config credentials"}, nil
			case "CLAUDE_CODE_OAUTH_TOKEN":
				return &credential{oauth: v, source: "config credentials"}, nil
			}
		}
	}
	data, err := os.ReadFile(filepath.Join(home(), ".claude/.credentials.json"))
	if err == nil {
		var c struct {
			ClaudeAiOauth struct {
				AccessToken string `json:"accessToken"`
				ExpiresAt   int64  `json:"expiresAt"`
			} `json:"claudeAiOauth"`
		}
		if json.Unmarshal(data, &c) == nil && c.ClaudeAiOauth.AccessToken != "" {
			if c.ClaudeAiOauth.ExpiresAt > time.Now().UnixMilli() {
				return &credential{oauth: c.ClaudeAiOauth.AccessToken, source: "host ~/.claude login"}, nil
			}
			return nil, errors.New("host ~/.claude token expired: run claude on the host, or `claude setup-token` into ~/.config/fcsbx/credentials")
		}
	}
	return nil, errors.New("no credential: set ANTHROPIC_API_KEY, or CLAUDE_CODE_OAUTH_TOKEN=... (from `claude setup-token`) in ~/.config/fcsbx/credentials")
}

func injectCredential(h http.Header) {
	h.Del("X-Api-Key")
	h.Del("Authorization")
	c, err := loadCredential()
	if err != nil {
		return // upstream answers 401, visible in proxy.log
	}
	if c.apiKey != "" {
		h.Set("X-Api-Key", c.apiKey)
		return
	}
	h.Set("Authorization", "Bearer "+c.oauth)
	if b := h.Get("Anthropic-Beta"); !strings.Contains(b, "oauth-2025-04-20") {
		if b == "" {
			h.Set("Anthropic-Beta", "oauth-2025-04-20")
		} else {
			h.Set("Anthropic-Beta", b+",oauth-2025-04-20")
		}
	}
}
