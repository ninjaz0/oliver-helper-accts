package agent

import (
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func proxyReq(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func proxyString(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.String()
}

func TestResolveProxyOrder(t *testing.T) {
	sys := proxySettings{HTTP: "10.0.0.1:8080", HTTPS: "10.0.0.2:8443", SOCKS: "10.0.0.3:1080",
		Bypass: []string{"*.corp.example", "169.254/16", "intranet"}, BypassLocal: true}
	system := func() proxySettings { return sys }
	noEnv := func(*http.Request) (*url.URL, error) { return nil, nil }
	envProxy := func(*http.Request) (*url.URL, error) { return url.Parse("http://env-proxy:3128") }
	for _, tc := range []struct {
		name, target string
		fromEnv      func(*http.Request) (*url.URL, error)
		env          proxyEnv
		sys          func() proxySettings
		want         string
	}{
		// Loopback always connects directly, even with every proxy configured.
		{"localhost", "https://localhost:8443/x", envProxy, proxyEnv{all: "socks5://a:1"}, system, ""},
		{"ipv4 loopback", "http://127.0.0.1:1234/agent/v1/login", envProxy, proxyEnv{all: "socks5://a:1"}, system, ""},
		{"ipv6 loopback", "https://[::1]:8443/", envProxy, proxyEnv{}, system, ""},
		{"mdns", "https://printer.local/", envProxy, proxyEnv{}, system, ""},
		{"loopback range", "http://127.8.9.10/", envProxy, proxyEnv{}, system, ""},
		// Environment wins over the OS.
		{"env", "https://accts.nevas.dev/agent/v1/login", envProxy, proxyEnv{}, system, "http://env-proxy:3128"},
		{"all_proxy", "https://accts.nevas.dev/", noEnv, proxyEnv{all: "socks5://127.0.0.1:7891"}, system, "socks5://127.0.0.1:7891"},
		{"all_proxy no scheme", "https://accts.nevas.dev/", noEnv, proxyEnv{all: "127.0.0.1:7890"}, system, "http://127.0.0.1:7890"},
		{"no_proxy beats all_proxy and os", "https://api.nevas.dev/", noEnv, proxyEnv{all: "socks5://a:1", noProxy: "localhost,.nevas.dev"}, system, ""},
		// OS proxy selection by target scheme.
		{"https uses https proxy", "https://accts.nevas.dev/", noEnv, proxyEnv{}, system, "http://10.0.0.2:8443"},
		{"wss uses https proxy", "wss://accts.nevas.dev/agent/v2/stream", noEnv, proxyEnv{}, system, "http://10.0.0.2:8443"},
		{"http uses http proxy", "http://accts.nevas.dev/", noEnv, proxyEnv{}, system, "http://10.0.0.1:8080"},
		{"https falls back to http", "https://accts.nevas.dev/", noEnv, proxyEnv{}, func() proxySettings { return proxySettings{HTTP: "h:1", SOCKS: "s:2"} }, "http://h:1"},
		{"https falls back to socks", "https://accts.nevas.dev/", noEnv, proxyEnv{}, func() proxySettings { return proxySettings{SOCKS: "s:2"} }, "socks5://s:2"},
		{"http falls back to socks", "http://accts.nevas.dev/", noEnv, proxyEnv{}, func() proxySettings { return proxySettings{HTTPS: "x:1", SOCKS: "s:2"} }, "socks5://s:2"},
		{"explicit https proxy scheme", "https://accts.nevas.dev/", noEnv, proxyEnv{}, func() proxySettings { return proxySettings{HTTPS: "https://p:443"} }, "https://p:443"},
		{"bad os value is ignored", "https://accts.nevas.dev/", noEnv, proxyEnv{}, func() proxySettings { return proxySettings{HTTPS: "ftp://p:21"} }, ""},
		// OS bypass rules.
		{"wildcard bypass", "https://git.corp.example/", noEnv, proxyEnv{}, system, ""},
		{"cidr bypass", "http://169.254.1.2/", noEnv, proxyEnv{}, system, ""},
		{"domain bypass", "https://wiki.intranet/", noEnv, proxyEnv{}, system, ""},
		{"simple hostname bypass", "https://nas/", noEnv, proxyEnv{}, system, ""},
		{"no os proxy", "https://accts.nevas.dev/", noEnv, proxyEnv{}, func() proxySettings { return proxySettings{} }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveProxy(proxyReq(t, tc.target), tc.fromEnv, tc.env, tc.sys)
			if err != nil {
				t.Fatal(err)
			}
			if proxyString(got) != tc.want {
				t.Fatalf("proxy = %q, want %q", proxyString(got), tc.want)
			}
		})
	}
	bad := errors.New("invalid proxy address")
	if _, err := resolveProxy(proxyReq(t, "https://accts.nevas.dev/"), func(*http.Request) (*url.URL, error) { return nil, bad }, proxyEnv{}, system); err != bad {
		t.Fatalf("environment error lost: %v", err)
	}
}

// macOS ExceptionsList defaults and common user entries.
func TestMatchBypassMacExceptions(t *testing.T) {
	rules := []string{"*.local", "169.254/16", "127.0.0.1", "localhost", "10.0.0.0/8", "*.example.com", ".corp.dev", "api.test", "192.168.*", "build:8080", "fe80::/10"}
	for host, want := range map[string]bool{
		"a.example.com":       true,
		"a.b.example.com":     true,
		"example.com":         false,
		"x.corp.dev":          true,
		"corp.dev":            true,
		"api.test":            true,
		"v2.api.test":         true,
		"otherapi.test":       false,
		"10.20.30.40":         true,
		"11.0.0.1":            false,
		"169.254.10.10":       true,
		"192.168.1.20":        true,
		"192.169.1.20":        false,
		"fe80::1":             true,
		"accts.nevas.dev":     false,
		"ACCTS.NEVAS.DEV.":    false,
		"Build":               false, // port must match
		"printer.local":       true,
		"accts.nevas.dev.com": false,
	} {
		if got := matchBypass(host, "443", rules, false); got != want {
			t.Errorf("matchBypass(%q) = %v, want %v", host, got, want)
		}
	}
	if !matchBypass("build", "8080", rules, false) {
		t.Error("host:port rule ignored")
	}
	if !matchBypass("anything.example", "443", []string{"*"}, false) {
		t.Error("* must bypass everything")
	}
	if matchBypass("nas", "443", nil, false) || !matchBypass("nas", "443", nil, true) || matchBypass("nas.lan", "443", nil, true) {
		t.Error("ExcludeSimpleHostnames mismatch")
	}
}

func TestParseWindowsProxy(t *testing.T) {
	for _, tc := range []struct {
		server, override string
		want             proxySettings
	}{
		{"127.0.0.1:7890", "", proxySettings{HTTP: "127.0.0.1:7890", HTTPS: "127.0.0.1:7890"}},
		{"http://127.0.0.1:7890", "", proxySettings{HTTP: "http://127.0.0.1:7890", HTTPS: "http://127.0.0.1:7890"}},
		{"socks=127.0.0.1:7891", "", proxySettings{SOCKS: "127.0.0.1:7891"}},
		{"http=10.0.0.1:80;https=10.0.0.2:443;ftp=10.0.0.9:21;socks=10.0.0.3:1080", "", proxySettings{HTTP: "10.0.0.1:80", HTTPS: "10.0.0.2:443", SOCKS: "10.0.0.3:1080"}},
		{"HTTPS=10.0.0.2:443; HTTP=10.0.0.1:80", "", proxySettings{HTTP: "10.0.0.1:80", HTTPS: "10.0.0.2:443"}},
		{"127.0.0.1:7890", "localhost;127.*;10.*;172.16.*;192.168.*;*.lan;<local>", proxySettings{HTTP: "127.0.0.1:7890", HTTPS: "127.0.0.1:7890",
			Bypass: []string{"localhost", "127.*", "10.*", "172.16.*", "192.168.*", "*.lan"}, BypassLocal: true}},
		{"", "", proxySettings{}},
	} {
		got := parseWindowsProxy(tc.server, tc.override)
		if got.HTTP != tc.want.HTTP || got.HTTPS != tc.want.HTTPS || got.SOCKS != tc.want.SOCKS || got.BypassLocal != tc.want.BypassLocal || len(got.Bypass) != len(tc.want.Bypass) {
			t.Errorf("parseWindowsProxy(%q, %q) = %+v, want %+v", tc.server, tc.override, got, tc.want)
			continue
		}
		for i := range got.Bypass {
			if got.Bypass[i] != tc.want.Bypass[i] {
				t.Errorf("bypass[%d] = %q, want %q", i, got.Bypass[i], tc.want.Bypass[i])
			}
		}
	}
	// End to end: a Windows clash-style setting with overrides.
	sys := parseWindowsProxy("127.0.0.1:7890", "*.lan;<local>")
	system := func() proxySettings { return sys }
	for target, want := range map[string]string{
		"https://accts.nevas.dev/": "http://127.0.0.1:7890",
		"https://nas.lan/":         "",
		"https://nas/":             "",
	} {
		got, _ := resolveProxy(proxyReq(t, target), nil, proxyEnv{}, system)
		if proxyString(got) != want {
			t.Errorf("%s: %q, want %q", target, proxyString(got), want)
		}
	}
	socksOnly := parseWindowsProxy("socks=127.0.0.1:7891", "")
	if got := pickSystemProxy("https", socksOnly); proxyString(got) != "socks5://127.0.0.1:7891" {
		t.Errorf("socks-only = %q", proxyString(got))
	}
}

func TestJoinProxyHost(t *testing.T) {
	for _, tc := range []struct {
		host string
		port int
		want string
	}{
		{"127.0.0.1", 7890, "127.0.0.1:7890"},
		{"proxy.lan", 0, "proxy.lan"},
		{"::1", 7890, "[::1]:7890"},
		{"fe80::1", 0, "[fe80::1]"},
		{"", 8080, ""},
		{"http://p", 80, "http://p"},
	} {
		if got := joinProxyHost(tc.host, tc.port); got != tc.want {
			t.Errorf("joinProxyHost(%q, %d) = %q, want %q", tc.host, tc.port, got, tc.want)
		}
	}
}

// A system or environment proxy must never intercept local test servers.
func TestClientsBypassProxyForLoopback(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:1")
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(204)
	}))
	defer ts.Close()
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	hc, err := NewBearerClient("tok", caPath)
	if err != nil {
		t.Fatal(err)
	}
	defer hc.CloseIdleConnections()
	res, err := hc.Get(ts.URL)
	if err != nil {
		t.Fatalf("loopback request went through a proxy: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != 204 {
		t.Fatalf("status %d", res.StatusCode)
	}
	tr := hc.Transport.(*bearerRoundTripper).base.(*http.Transport)
	if tr.Proxy == nil || tr.DialContext == nil {
		t.Fatal("transport without proxy support or dial timeout")
	}
}
