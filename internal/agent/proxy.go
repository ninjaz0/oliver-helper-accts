package agent

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Proxy support for every ACCTS HTTP and WebSocket client.
//
// Order: loopback hosts always connect directly; then HTTPS_PROXY/HTTP_PROXY
// (http.ProxyFromEnvironment, which honours NO_PROXY); then ALL_PROXY; then the
// operating-system proxy (macOS network settings, Windows Internet Settings)
// with its bypass list. Proxy auto-configuration (PAC) is not evaluated.

// proxySettings is the manual proxy configuration of the operating system.
// Values are "host:port" or a URL with an http, https or socks5 scheme.
type proxySettings struct {
	HTTP, HTTPS, SOCKS string
	Bypass             []string
	PAC                bool
	BypassLocal        bool // <local> / ExcludeSimpleHostnames: names without a dot
}

func (p proxySettings) pacOnly() bool { return p.PAC && p.HTTP == "" && p.HTTPS == "" && p.SOCKS == "" }
func PACOnly() bool                   { return cachedSystemProxy().pacOnly() }

type proxyEnv struct{ all, noProxy string }

func readProxyEnv() proxyEnv {
	return proxyEnv{all: firstEnv("ALL_PROXY", "all_proxy"), noProxy: firstEnv("NO_PROXY", "no_proxy")}
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// systemProxyTTL bounds how long a proxy switch in the OS takes to apply.
const systemProxyTTL = 2 * time.Second

var sysProxyCache struct {
	sync.Mutex
	at  time.Time
	cfg proxySettings
}

func cachedSystemProxy() proxySettings {
	sysProxyCache.Lock()
	defer sysProxyCache.Unlock()
	if !sysProxyCache.at.IsZero() && time.Since(sysProxyCache.at) < systemProxyTTL {
		return sysProxyCache.cfg
	}
	sysProxyCache.cfg = readSystemProxy()
	sysProxyCache.at = time.Now()
	return sysProxyCache.cfg
}

// systemProxyFunc is the http.Transport.Proxy of every ACCTS client.
func systemProxyFunc(req *http.Request) (*url.URL, error) {
	return resolveProxy(req, http.ProxyFromEnvironment, readProxyEnv(), cachedSystemProxy)
}

func resolveProxy(req *http.Request, fromEnv func(*http.Request) (*url.URL, error), env proxyEnv, system func() proxySettings) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	u := req.URL
	host := u.Hostname()
	// Local servers (including httptest) never go through a proxy.
	if host == "" || isLoopbackHost(host) {
		return nil, nil
	}
	if fromEnv != nil {
		if p, err := fromEnv(req); err != nil || p != nil {
			return p, err
		}
	}
	port := u.Port()
	if port == "" {
		port = defaultPort(u.Scheme)
	}
	if env.noProxy != "" && matchBypass(host, port, strings.Split(env.noProxy, ","), false) {
		return nil, nil
	}
	if env.all != "" {
		if p := proxyURL(env.all, "http"); p != nil {
			return p, nil
		}
	}
	if system == nil {
		return nil, nil
	}
	cfg := system()
	if matchBypass(host, port, cfg.Bypass, cfg.BypassLocal) {
		return nil, nil
	}
	return pickSystemProxy(u.Scheme, cfg), nil
}

func defaultPort(scheme string) string {
	switch strings.ToLower(scheme) {
	case "https", "wss":
		return "443"
	case "http", "ws":
		return "80"
	}
	return ""
}

// pickSystemProxy prefers the HTTPS proxy for TLS targets, then the HTTP
// proxy, then SOCKS; plain-HTTP targets use the HTTP proxy, then SOCKS.
func pickSystemProxy(scheme string, cfg proxySettings) *url.URL {
	type entry struct{ value, scheme string }
	var order []entry
	switch strings.ToLower(scheme) {
	case "https", "wss":
		order = []entry{{cfg.HTTPS, "http"}, {cfg.HTTP, "http"}, {cfg.SOCKS, "socks5"}}
	case "http", "ws":
		order = []entry{{cfg.HTTP, "http"}, {cfg.SOCKS, "socks5"}}
	}
	for _, e := range order {
		if p := proxyURL(e.value, e.scheme); p != nil {
			return p
		}
	}
	return nil
}

// proxyURL parses "host:port" (with defScheme) or a proxy URL. Unsupported or
// malformed values yield nil so a bad OS setting falls back to a direct dial.
func proxyURL(value, defScheme string) *url.URL {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if !strings.Contains(value, "://") {
		value = defScheme + "://" + value
	}
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return nil
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	case "socks":
		scheme = "socks5"
	default:
		return nil
	}
	return &url.URL{Scheme: scheme, Host: u.Host, User: u.User}
}

// isLoopbackHost covers localhost, loopback IPs and mDNS .local names.
func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if i := strings.IndexByte(h, '%'); i >= 0 {
		h = h[:i]
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// matchBypass reports whether host matches a bypass list: "*", exact names,
// ".example.com"/"example.com" (the domain and its subdomains), wildcards such
// as "*.example.com" or "192.168.*", IPs, CIDRs, "<local>" and "host:port".
func matchBypass(host, port string, rules []string, local bool) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	ip := net.ParseIP(h)
	simple := ip == nil && !strings.Contains(h, ".")
	if local && simple {
		return true
	}
	for _, r := range rules {
		r = strings.ToLower(strings.TrimSpace(r))
		if i := strings.Index(r, "://"); i >= 0 {
			r = r[i+3:]
		}
		switch {
		case r == "":
			continue
		case r == "*":
			return true
		case r == "<local>":
			if simple {
				return true
			}
			continue
		}
		if n := parseCIDR(r); n != nil {
			if ip != nil && n.Contains(ip) {
				return true
			}
			continue
		}
		rh := r
		if hh, pp, err := net.SplitHostPort(r); err == nil {
			if pp != port {
				continue
			}
			rh = hh
		}
		rh = strings.TrimSuffix(strings.Trim(rh, "[]"), ".")
		if rip := net.ParseIP(rh); rip != nil {
			if ip != nil && rip.Equal(ip) {
				return true
			}
			continue
		}
		if strings.Contains(rh, "*") {
			if globMatch(rh, h) {
				return true
			}
			continue
		}
		rh = strings.TrimPrefix(rh, ".")
		if rh != "" && (h == rh || strings.HasSuffix(h, "."+rh)) {
			return true
		}
	}
	return false
}

// parseCIDR also accepts abbreviated IPv4 networks such as macOS's default
// exception "169.254/16".
func parseCIDR(r string) *net.IPNet {
	addr, bits, ok := strings.Cut(r, "/")
	if !ok {
		return nil
	}
	if _, n, err := net.ParseCIDR(r); err == nil {
		return n
	}
	if strings.Contains(addr, ":") || addr == "" {
		return nil
	}
	for strings.Count(addr, ".") < 3 {
		addr += ".0"
	}
	if _, n, err := net.ParseCIDR(addr + "/" + bits); err == nil {
		return n
	}
	return nil
}

// globMatch matches s against a pattern whose only metacharacter is '*'.
func globMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s = s[i+len(part):]
	}
	return strings.HasSuffix(s, last)
}

// parseWindowsProxy decodes Internet Settings ProxyServer and ProxyOverride:
// "127.0.0.1:7890", "http://127.0.0.1:7890", "socks=127.0.0.1:7891" or
// "http=h:1;https=h:2;socks=h:3", and a ";"-separated override list.
func parseWindowsProxy(server, override string) proxySettings {
	var p proxySettings
	for _, part := range strings.FieldsFunc(server, func(r rune) bool { return r == ';' || r == ' ' || r == '\t' }) {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			// One server for every protocol (WinINet does not apply it to SOCKS).
			if p.HTTP == "" {
				p.HTTP = part
			}
			if p.HTTPS == "" {
				p.HTTPS = part
			}
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "http":
			p.HTTP = value
		case "https":
			p.HTTPS = value
		case "socks":
			p.SOCKS = value
		}
	}
	for _, r := range strings.Split(override, ";") {
		r = strings.TrimSpace(r)
		switch {
		case r == "":
		case strings.EqualFold(r, "<local>"):
			p.BypassLocal = true
		default:
			p.Bypass = append(p.Bypass, r)
		}
	}
	return p
}

// joinProxyHost formats a host and port read from the OS proxy settings.
func joinProxyHost(host string, port int) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if strings.Contains(host, "://") {
		return host
	}
	if port <= 0 || port > 65535 {
		if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
			return "[" + host + "]"
		}
		return host
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
}
