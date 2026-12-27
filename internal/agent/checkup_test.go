package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckupReadOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", t.TempDir())
	states := []string{"clean", "cleanup"}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := int(calls.Add(1)) - 1
		if index >= len(states) || r.Header.Get("X-ACCTS-Local-State") != states[index] || r.URL.RequestURI() != "/agent/v1/state" || r.Method != "GET" || !strings.Contains(r.Header.Get("X-ACCTS-Features"), "ip-pause") || r.Header.Get("Authorization") != "Bearer dummy" {
			t.Error("unexpected request")
		}
		io.WriteString(w, `{"deviceId":"d","tenantId":"t","serverTime":"2026-12-25T12:00:00Z","grants":[],"userKind":"exclusive","username":"PRIVATE","exclusiveQuotaWanted":["a"],"exclusiveAccounts":[{"id":"a","email":"PRIVATE","quotaError":"PRIVATE","quota":[{"seconds":18000}]}],"ipPause":{"text":"PRIVATE","rule":"score"},"openaiStatus":{"text":"PRIVATE","source":"official","level":"outage","scope":"codex","components":["desktop"]}}`)
	}))
	defer srv.Close()
	cfg := UIConfig{ServerURL: srv.URL, InsecureLocal: true, DeviceID: "d", TenantID: "t", BindingID: "binding"}
	raw, _ := json.Marshal(cfg)
	files := map[string][]byte{"ui-config.json": raw, "device-token": []byte("dummy")}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	result := InspectCheckup(t.Context(), dir, cfg)
	data, _ := json.Marshal(result)
	if result.Result != "ok" || result.Incident == nil || result.Incident.Level != "outage" || !result.Cards[0].QuotaFailed || result.Cards[0].Quota[0].Remaining != nil || bytes.Contains(data, []byte("PRIVATE")) {
		t.Fatalf("unsafe or incomplete projection %s", data)
	}
	// The live helper knows about a transition that is not in the saved snapshot.
	c := inspectionCore(dir, nil)
	c.HostMode = "background"
	c.desk.phase = "waiting_cleanup"
	got, err := c.dispatch(t.Context(), "checkup_state", raw)
	if err != nil || got.(CheckupState).Result != "ok" || c.desk.phase != "waiting_cleanup" || len(c.cloudGrants) != 0 || c.connectionState != "disconnected" {
		t.Fatal("applied response or failed live checkup", got, err)
	}
	c.invalidLife = true
	if c.checkupState(t.Context(), cfg).Result != "unknown" {
		t.Fatal("sent empty local state")
	}
	cfg.BindingID = "other"
	if InspectCheckup(t.Context(), dir, cfg).Result != "unknown" || calls.Load() != 2 {
		t.Fatal("read after binding changed, or extra request")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != len(files) {
		t.Fatal(entries, err)
	}
	for name, want := range files {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(got, want) {
			t.Fatal("changed", name)
		}
	}
}

func TestCheckupStateErrors(t *testing.T) {
	for _, tt := range []struct {
		status     int
		body, want string
	}{
		{401, `{"error":"设备未登录或已被吊销"}`, "revoked"}, {401, "gateway", "rejected"}, {403, `{"error":"设备未登录或已被吊销"}`, "rejected"},
		{503, "", "unavailable"}, {302, "", "rejected"}, {200, "{}", "unknown"}, {200, `{"grants":[],"tenantId":"t","deviceId":"wrong","serverTime":"2026-12-25T12:00:00Z"}`, "unknown"},
		{200, `{"tenantId":"t","deviceId":"d","serverTime":"2026-12-25T12:00:00Z"}`, "unknown"},
		{200, `{"grants":[],"tenantId":"t","deviceId":"d","serverTime":"2026-12-25T12:00:00Z","openaiStatus":"broken"}`, "ok"},
	} {
		t.Run(tt.want, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/agent/v1/state" {
					t.Error("followed redirect")
				}
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			hc, _ := NewBearerClient("dummy", "")
			defer hc.CloseIdleConnections()
			got := checkupCloud(t.Context(), hc, UIConfig{ServerURL: srv.URL, DeviceID: "d", TenantID: "t"}, "clean")
			if got.Result != tt.want {
				t.Fatal(got.Result)
			}
		})
	}
}

func TestCheckupTLSOnly(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	req, _ := http.NewRequestWithContext(t.Context(), "HEAD", srv.URL, nil)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{}).DialContext
	if got := checkupTLS(req, tr, nil, false); got != "ok" {
		t.Error(got)
	}
	if got := checkupTLS(req, newTransport(nil), nil, false); got != "failed" {
		t.Errorf("untrusted certificate: %s", got)
	}
	srv.Close()
	if requests.Load() != 0 {
		t.Fatal("sent HTTP to site")
	}
}

func TestCheckupProxyAndCancel(t *testing.T) {
	req, _ := http.NewRequestWithContext(t.Context(), "HEAD", "https://chatgpt.com/", nil)
	for _, tt := range []struct {
		proxy string
		off   bool
		want  string
	}{
		{"http://127.0.0.1:8888", false, "proxyRefused"}, {"http://proxy.invalid:8888", false, "failed"}, {"", true, "proxyOff"}, {"", false, "failed"},
	} {
		var proxy *url.URL
		if tt.proxy != "" {
			proxy, _ = url.Parse(tt.proxy)
		}
		tr := newTransport(nil)
		tr.Proxy = http.ProxyURL(proxy)
		tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, checkupRefused }
		if got := checkupTLS(req, tr, proxy, tt.off); got != tt.want {
			t.Errorf("%s want %s", got, tt.want)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tr := newTransport(nil)
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if got := checkupTLS(req.WithContext(ctx), tr, nil, true); got != "timeout" {
		t.Error(got)
	}
}

func TestCheckupReportPreview(t *testing.T) {
	t.Setenv("OLIVER_ACCTS_REPORT_URL", "")
	c, _ := newTestCore(t)
	var calls atomic.Int32
	var expected []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if !bytes.Equal(raw, expected) || bytes.Contains(raw, []byte("PRIVATE")) {
			t.Error("report differs from preview")
		}
		io.WriteString(w, `{"id":"R-7K3F9Q"}`)
	}))
	defer srv.Close()
	c.cfg.ServerURL, c.cfg.InsecureLocal, c.cfg.Username = srv.URL, true, "PRIVATE"
	p := ReportParams{Checkup: true, Kind: "manual", Category: "other", Title: "一键体检 · 没找到原因", Description: "网络连接 · 已连接", ShellLogs: "PRIVATE"}
	if _, err := c.reports.Call(t.Context(), "submit_report", p); err == nil {
		t.Fatal("allowed unreviewed report")
	}
	preview, err := c.reports.Call(t.Context(), "preview_report", p)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(preview)
	var fields map[string]any
	json.Unmarshal(data, &fields)
	if fields["destination"] != srv.URL || fields["anonymous"] == nil || fields["logs"] != nil || fields["diagnostics"] != nil || calls.Load() != 0 {
		t.Fatal("wrong local preview")
	}
	p.PreviewID = fields["clientReportId"].(string)
	expected, _ = json.Marshal(c.reports.preview.Request)
	for _, key := range []string{"destination", "anonymous"} {
		delete(fields, key)
	}
	displayed, _ := json.Marshal(fields)
	var body map[string]any
	json.Unmarshal(expected, &body)
	canonical, _ := json.Marshal(body)
	if !bytes.Equal(displayed, canonical) {
		t.Fatal("incomplete preview")
	}
	c.cfg.BindingID = "different-login"
	if _, err = c.reports.Call(t.Context(), "submit_report", p); err == nil {
		t.Fatal("reused preview after login changed")
	}
	c.cfg.BindingID = ""
	bad := p
	bad.IncludeLogs = true
	if _, err = c.reports.Call(t.Context(), "submit_report", bad); err == nil {
		t.Fatal("allowed attachment")
	}
	bad = p
	bad.Description = "changed"
	if _, err = c.reports.Call(t.Context(), "submit_report", bad); err == nil {
		t.Fatal("allowed changed preview")
	}
	if _, err = c.reports.Call(t.Context(), "submit_report", p); err != nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
}

func TestCheckupClosedLocalProxy(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := url.Parse("http://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "HEAD", "https://example.invalid/", nil)
	tr := newTransport(nil)
	tr.Proxy = http.ProxyURL(proxy)
	if got := checkupTLS(req, tr, proxy, false); got != "proxyRefused" {
		t.Fatal(got)
	}
}

func TestCheckupPACAndProxyOffTimeout(t *testing.T) {
	req, _ := http.NewRequestWithContext(t.Context(), "HEAD", "https://example.invalid/", nil)
	for _, env := range []proxyEnv{{}, {noProxy: "example.invalid"}} {
		if got := checkupSite(req, nil, env, func() proxySettings { return proxySettings{PAC: true} }); got != "unknown" {
			t.Fatal(got)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	tr := newTransport(nil)
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
	if got := checkupTLS(req.WithContext(ctx), tr, nil, true); got != "proxyOff" {
		t.Fatal(got)
	}
}
