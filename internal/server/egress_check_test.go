package server

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egress"
)

// entryProxy is a TLS reverse proxy in front of the server, set up the way the
// deployment needs it. change breaks that.
func (e *egressEnv) entryProxy(change func(*httputil.ProxyRequest)) *httptest.Server {
	e.t.Helper()
	backend := httptest.NewServer(e.Handler())
	e.t.Cleanup(backend.Close)
	target, _ := url.Parse(backend.URL)
	proxy := httptest.NewUnstartedServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Host = r.In.Host
		host, _, _ := net.SplitHostPort(r.In.RemoteAddr)
		r.Out.Header.Set(exitHeader, host)
		if change != nil {
			change(r)
		}
	}})
	// Handshake failures are intentional. The peer may log asynchronously,
	// even after the check has returned.
	proxy.Config.ErrorLog = log.New(io.Discard, "", 0)
	proxy.StartTLS()
	e.t.Cleanup(proxy.Close)
	return proxy
}

// Acceptance 09.
func TestEntrySelfCheckFindsMistakes(t *testing.T) {
	e := newEgressEnv(t)
	check := func(fam egress.Family, origin string, trust *httptest.Server) (string, string) {
		t.Helper()
		e.reopen(func(c *EgressConfig) { c.Entries = map[egress.Family]string{fam: origin} })
		if trust != nil {
			e.Server.egress.checkTLS = &tls.Config{RootCAs: trust.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
		}
		e.checkEgressEntries(t.Context())
		if n := len(e.Server.egress.health.checks); n != 0 {
			t.Fatalf("%d checks left behind", n)
		}
		state, reason, checked := e.Server.egress.health.state(fam)
		if !checked.Equal(e.now()) {
			t.Fatalf("checked at %v", checked)
		}
		return state, reason
	}
	good := e.entryProxy(nil)
	if state, reason := check(egress.V4, good.URL, good); state != "ok" {
		t.Fatalf("a correct entry: %s %s", state, reason)
	}
	for want, change := range map[string]func(*httputil.ProxyRequest){
		"没有覆盖客户端自带": func(r *httputil.ProxyRequest) { r.Out.Header.Set(exitHeader, r.In.Header.Get(exitHeader)) },
		"无效或不唯一":    func(r *httputil.ProxyRequest) { r.Out.Header.Add(exitHeader, r.In.Header.Get(exitHeader)) },
		"没有写入来源地址":  func(r *httputil.ProxyRequest) { r.Out.Header.Del(exitHeader) },
		"没有保留入口域名":  func(r *httputil.ProxyRequest) { r.Out.Host = "" },
		"另一地址族":     func(r *httputil.ProxyRequest) { r.Out.Header.Set(exitHeader, exitA6) },
		"没有把观测请求转发": func(r *httputil.ProxyRequest) { r.Out.URL.Path = "/" },
	} {
		broken := e.entryProxy(change)
		if state, reason := check(egress.V4, broken.URL, broken); state != "problem" || !strings.Contains(reason, want) {
			t.Errorf("%s: %s %s", want, state, reason)
		}
	}
	elsewhere := httptest.NewTLSServer(http.RedirectHandler(good.URL+egress.CheckPath, http.StatusFound))
	defer elsewhere.Close()
	if state, reason := check(egress.V4, elsewhere.URL, elsewhere); state != "problem" || !strings.Contains(reason, "没有把观测请求转发") {
		t.Errorf("redirect: %s %s", state, reason)
	}

	// This server may be unable to reach its own public address, or not know
	// the CA that agents trust. Reports that arrive prove the entry works.
	closed := httptest.NewTLSServer(nil)
	closed.Close()
	for want, origin := range map[string]string{"服务器无法连接此入口": closed.URL, "入口证书无效": good.URL} {
		e.at(0)
		if state, reason := check(egress.V4, origin, nil); state != "problem" || reason != want {
			t.Errorf("%s: %s %s", want, state, reason)
		}
		e.Server.egress.health.arrived(egress.V4)
		if state, _, _ := e.Server.egress.health.state(egress.V4); state != "ok" {
			t.Errorf("%s: reports arrive, yet the entry is %q", want, state)
		}
		e.at(egressFresh.Seconds())
		if state, _, _ := e.Server.egress.health.state(egress.V4); state != "problem" {
			t.Errorf("%s: reports stopped, yet the entry is %q", want, state)
		}
	}

	// Nor is it worth an entry on the error list, until they stop.
	e.at(0)
	e.reopen(func(c *EgressConfig) { c.Entries = map[egress.Family]string{egress.V4: closed.URL} })
	reported := func() string {
		var out strings.Builder
		previous := log.Writer()
		log.SetOutput(&out)
		e.checkEgressEntries(t.Context())
		log.SetOutput(previous)
		return out.String()
	}
	e.Server.egress.health.arrived(egress.V4)
	if out := reported(); !strings.Contains(out, "最近一分钟收到有效样本") || strings.Contains(out, "自检通过") || strings.Contains(out, "入口异常") || strings.Contains(out, closed.URL) || strings.Contains(out, "nonce=") {
		t.Errorf("first check unavailable, samples arrive: %q", out)
	}
	if out := reported(); out != "" {
		t.Errorf("unavailable check logged twice: %s", out)
	}
	e.at(egressFresh.Seconds())
	if out := reported(); !strings.Contains(out, "服务器无法连接此入口") || !strings.Contains(out, "TCP 连接失败") || strings.Contains(out, "nonce=") || strings.Contains(out, closed.URL) {
		t.Errorf("reports stopped: %q", out)
	}
	if out := reported(); out != "" {
		t.Errorf("same failure logged twice: %q", out)
	}
	e.Server.egress.health.arrived(egress.V4)
	if out := reported(); !strings.Contains(out, "最近一分钟收到有效样本") || strings.Contains(out, "自检通过") {
		t.Errorf("reports arrive again: %q", out)
	}

	// Confirm the first successful check once, without the URL or nonce.
	e.reopen(func(c *EgressConfig) { c.Entries = map[egress.Family]string{egress.V4: good.URL} })
	e.Server.egress.checkTLS = &tls.Config{RootCAs: good.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	if out := reported(); !strings.Contains(out, "IPv4 观测入口自检通过") || strings.Contains(out, good.URL) || strings.Contains(out, "nonce=") {
		t.Errorf("first successful check: %q", out)
	}
	if out := reported(); out != "" {
		t.Errorf("repeated check: %q", out)
	}
	tlsConfig := e.Server.egress.checkTLS
	e.Server.egress.checkTLS = nil
	if out := reported(); !strings.Contains(out, "入口证书无效") || strings.Contains(out, good.URL) || strings.Contains(out, "nonce=") {
		t.Errorf("bad certificate: %q", out)
	}
	e.Server.egress.checkTLS = tlsConfig
	if out := reported(); !strings.Contains(out, "观测入口恢复正常") {
		t.Errorf("successful retry: %q", out)
	}

	// The IPv6 entry is reached over IPv6 only.
	if l, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		six := httptest.NewUnstartedServer(good.Config.Handler)
		six.Listener.Close()
		six.Listener = l
		six.StartTLS()
		defer six.Close()
		if state, reason := check(egress.V6, "https://"+l.Addr().String(), six); state != "ok" {
			t.Errorf("IPv6 entry: %s %s", state, reason)
		}
		if state, reason := check(egress.V4, "https://"+l.Addr().String(), six); state != "problem" || reason != "服务器无法连接此入口" {
			t.Errorf("IPv4 entry on an IPv6 address: %s %s", state, reason)
		}
	}
}

func TestEntryCheckDiagnosticOmitsPrivateData(t *testing.T) {
	const problem = "服务器无法连接此入口"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&net.DNSError{Name: "sensitive.invalid"}, "（域名解析失败）"},
		{context.DeadlineExceeded, "（请求超时）"},
		{tls.RecordHeaderError{Msg: "sensitive handshake"}, "（TLS 握手失败）"},
		{&net.OpError{Op: "dial", Err: errors.New("sensitive peer")}, "（TCP 连接失败）"},
		{errors.New("sensitive error"), ""},
	} {
		err := &url.Error{Op: "Get", URL: "https://sensitive.invalid/?nonce=private", Err: tc.err}
		if got := egressCheckDiagnostic(problem, err); got != problem+tc.want {
			t.Errorf("%T gave %q", tc.err, got)
		}
	}
}

func TestEntrySelfCheckReadsPublishedRecords(t *testing.T) {
	e := newEgressEnv(t)
	records := map[string]string{}
	missing := &net.DNSError{IsNotFound: true}
	lookup := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		switch v := records[network+" "+host]; v {
		case "":
			return nil, missing
		case "down":
			return nil, errors.New("resolver is down")
		default:
			return []netip.Addr{netip.MustParseAddr(v)}, nil
		}
	}
	check := func(fam egress.Family) (string, bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		s := e.Server.egress
		s.lookup = lookup
		for _, entry := range s.entries {
			if entry.family == fam {
				problem, unreachable, _ := s.checkEgressEntry(ctx, entry)
				return problem, unreachable
			}
		}
		t.Fatal("no entry")
		return "", false
	}
	for _, tc := range []struct {
		fam         egress.Family
		records     map[string]string
		want        string
		unreachable bool
	}{
		{egress.V4, nil, "入口域名没有 A 记录", false},
		{egress.V6, map[string]string{"ip4 v6.accts.test": exitA4}, "入口域名没有 AAAA 记录", false},
		{egress.V6, map[string]string{"ip6 v6.accts.test": exitA6, "ip4 v6.accts.test": exitA4}, "入口域名同时发布了另一地址族的记录", false},
		{egress.V4, map[string]string{"ip4 v4.accts.test": "down"}, "入口域名解析失败", true},
		{egress.V4, map[string]string{"ip4 v4.accts.test": exitA4}, "服务器无法连接此入口", true},
	} {
		records = tc.records
		if got, unreachable := check(tc.fam); got != tc.want || unreachable != tc.unreachable {
			t.Errorf("%s with %v: %q %v", tc.fam, tc.records, got, unreachable)
		}
	}
	// One name for both families is allowed.
	e.reopen(func(c *EgressConfig) {
		c.Entries = map[egress.Family]string{egress.V4: "https://accts.test", egress.V6: "https://accts.test"}
	})
	records = map[string]string{"ip4 accts.test": exitA4, "ip6 accts.test": exitA6}
	if got, _ := check(egress.V4); got != "服务器无法连接此入口" {
		t.Errorf("shared name: %q", got)
	}
}

// An outsider learns nothing from the path of the self-check.
func TestEntrySelfCheckAnswersOnlyThisServer(t *testing.T) {
	e := newEgressEnv(t)
	h := &e.Server.egress.health
	nonce, err := h.begin(e.Server.egress.entries[0])
	if err != nil {
		t.Fatal(err)
	}
	get := func(nonce string) int {
		req := httptest.NewRequest(http.MethodGet, egress.CheckPath+"?nonce="+nonce, nil)
		req.Host = "v4.accts.test"
		req.RemoteAddr = "127.0.0.1:1"
		req.Header.Set(exitHeader, exitA4)
		w := httptest.NewRecorder()
		e.Handler().ServeHTTP(w, req)
		return w.Code
	}
	for _, unknown := range []string{"", "x", strings.ToUpper(nonce)} {
		if code := get(unknown); code != 404 {
			t.Fatalf("nonce %q: %d", unknown, code)
		}
	}
	if code := get(nonce); code != 204 {
		t.Fatalf("own check: %d", code)
	}
	if code := get(nonce); code != 404 {
		t.Fatalf("used twice: %d", code)
	}
	if c := h.finish(nonce); !c.reached || c.problem != "" {
		t.Fatalf("%+v", c)
	}
	e.Server.egress = nil
	if code := get(nonce); code != 404 {
		t.Fatalf("without observation: %d", code)
	}
}
