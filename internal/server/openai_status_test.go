package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	status "github.com/ninjaz0/oliver-helper-accts/internal/openaistatus"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const statusPath = "/api/admin/openai-status"

type statusTransport func(*http.Request) (*http.Response, error)

func (f statusTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOpenAIStatusScopeOverridesAndCompatibility(t *testing.T) {
	f := newGatewayFixture(t, nil)
	tenant := f.device.TenantID
	admin := func(body any, want int) map[string]any { return f.call(t, statusPath, body, want) }
	if v := admin(nil, 200); v["audience"] != "off" || v["revision"] != float64(0) {
		t.Fatal(v)
	}
	f.asTenant(t, tenant, "GET", statusPath, nil, 403)
	controlRequest(t, f, "tenant-"+tenant, "POST", statusPath, map[string]any{"revision": 0, "action": "audience", "audience": "all"}, 403)
	read := func() map[string]any { return controlRequest(t, f, "tenant-"+tenant, "GET", "/api/state", nil, 200) }
	now := time.Now().UTC()
	m := f.incidents
	m.result = status.Result{Checked: now, Until: now.Add(time.Minute), Incidents: []status.Incident{
		{ID: "first", Level: "outage", Source: "official", Scope: "codex", Components: []string{"web"}, Updated: now, Text: "网页版故障", Compact: "网页版故障", Expires: now.Add(time.Minute)},
		{ID: "other", Level: "degraded", Source: "official", Scope: "chatgpt_login", Updated: now, Text: "登录变慢", Compact: "登录变慢", Expires: now.Add(time.Minute)}}}
	if read()["banners"] != nil {
		t.Fatal("default on")
	}
	admin(map[string]any{"action": "audience", "revision": 0, "audience": "insiders"}, 200)
	if read()["banners"] != nil || f.call(t, "/agent/v1/state", nil, 200)["openaiStatus"] != nil {
		t.Fatal("wrong audience")
	}
	yes := true
	if err := f.store.UpdateTenant(tenant, store.TenantInput{Name: "Gateway", MaxDevices: 3, MaxSharedGrants: 2, MaxLeases: 1, Insider: &yes}, "platform"); err != nil {
		t.Fatal(err)
	}
	for _, v := range []map[string]any{read(), f.call(t, "/agent/v1/state", nil, 200)} {
		rows := v["banners"].([]any)
		b := rows[0].(map[string]any)
		check := v["openaiStatus"].(map[string]any)
		if len(rows) != 1 || b["id"] != "first" || b["id"] != check["id"] || b["action"] != "openai_status" || b["dismissible"] != false || b["text"] != check["text"] || b["expiresAt"] != check["expiresAt"] {
			t.Fatal(rows, check)
		}
		if v["deviceId"] != nil {
			var old agent.RemoteDeviceState
			if err := json.Unmarshal(mustJSON(t, v), &old); err != nil || old.ServerTime == "" {
				t.Fatal(err)
			}
		}
	}
	admin(map[string]any{"action": "hide", "revision": 0, "id": "first"}, 409)
	admin(map[string]any{"action": "hide", "revision": 1, "id": "unknown"}, 409)
	admin(map[string]any{"action": "hide", "revision": 1, "id": "first"}, 200)
	if read()["openaiStatus"].(map[string]any)["id"] != "other" {
		t.Fatal("unrelated incident suppressed")
	}
	admin(map[string]any{"action": "audience", "revision": 2, "audience": "all"}, 200)
	publish := map[string]any{"action": "publish", "revision": 3, "level": "degraded", "scope": "codex", "minutes": 60}
	for _, msg := range []string{"", "a\nb", strings.Repeat("字", 41)} {
		publish["text"] = msg
		admin(publish, 400)
	}
	publish["text"] = "部分请求变慢"
	got := admin(publish, 200)["manual"].(map[string]any)
	if v := read()["openaiStatus"].(map[string]any); v["source"] != "manual" || v["text"] != "管理员提醒，部分请求变慢" {
		t.Fatal(v)
	}
	if v, _ := m.visible(now.Add(61 * time.Minute)); v != nil {
		t.Fatal("expired", v)
	}
	admin(map[string]any{"action": "end", "revision": 4, "id": got["id"]}, 200)
	if read()["openaiStatus"].(map[string]any)["id"] != "other" {
		t.Fatal("automatic status lost")
	}
	admin(map[string]any{"action": "hide", "revision": 5, "id": "other"}, 200)
	if read()["openaiStatus"] != nil {
		t.Fatal("hidden incident leaked")
	}
	admin(map[string]any{"action": "restore", "revision": 6, "id": "first"}, 200)
	if read()["openaiStatus"].(map[string]any)["id"] != "first" {
		t.Fatal("not restored")
	}
	admin(map[string]any{"action": "audience", "revision": 7, "audience": "off"}, 200)
	if read()["banners"] != nil || m.result.Incidents != nil {
		t.Fatal("not disabled")
	}
}

func TestOpenAIStatusPollCacheBackoff(t *testing.T) {
	f := newGatewayFixture(t, nil)
	m := f.incidents
	now := time.Now().UTC()
	f.store.SetClock(func() time.Time { return now })
	calls := 0
	m.client.Transport = statusTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	poll := func() time.Duration { return f.pollStatus(t.Context()) }
	poll()
	if calls != 0 {
		t.Fatal("disabled feed contacted")
	}
	m.settings.Audience = "all"
	m.result = status.Result{Incidents: []status.Incident{{ID: "old", Expires: now.Add(3 * time.Minute)}}}
	if v, _ := m.visible(now.Add(3 * time.Minute)); v != nil {
		t.Fatal("old cache")
	}
	for i, want := range []time.Duration{1, 2, 4, 8, 15, 15} {
		d := poll()
		if d != want*time.Minute || calls != i+1 || m.problem == "" || f.bannersFor(f.device.TenantID).OpenAIStatus != nil {
			t.Fatal(i, d, calls, m.problem)
		}
		now = now.Add(d - time.Second)
		if poll() != time.Second || calls != i+1 {
			t.Fatal("early retry")
		}
		now = now.Add(time.Second)
	}
	m.client.Transport = statusTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"1800"}}, Body: http.NoBody}, nil
	})
	if poll() != 30*time.Minute {
		t.Fatal("Retry-After ignored")
	}
	f.errors.Close()
	rows, err := f.store.ServerErrors(store.ReportFilter{Component: "openai_status", Limit: 10})
	if err != nil || len(rows) != 1 || rows[0].Count != 1 {
		t.Fatal(err, rows)
	}
}

func TestOpenAIStatusWorkerNonBlocking(t *testing.T) {
	f := newGatewayFixture(t, nil)
	m := f.incidents
	var calls atomic.Int32
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	m.client.Transport = statusTransport(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return nil, r.Context().Err()
	})
	f.call(t, statusPath, map[string]any{"action": "audience", "revision": 0, "audience": "all"}, 200)
	go func() { defer close(done); f.RunOpenAIStatus(t.Context()) }()
	<-started
	f.call(t, "/agent/v1/state", nil, 200)
	f.call(t, statusPath, map[string]any{"action": "audience", "revision": 1, "audience": "off"}, 200)
	close(release)
	t.Cleanup(func() {
		<-done
		if calls.Load() != 1 {
			t.Fatal("extra polls")
		}
	})
}

// Exercise the actual wire format from both public resources through both
// existing snapshots, with a synthetic server clock and no network.
func TestOpenAIStatusRefreshAndRecovery(t *testing.T) {
	f := newGatewayFixture(t, nil)
	var delta atomic.Int64
	start := time.Now().UTC().Truncate(time.Second)
	f.store.SetClock(func() time.Time { return start.Add(time.Duration(delta.Load())) })
	f.call(t, statusPath, map[string]any{"action": "audience", "audience": "all", "revision": 0}, 200)
	const summary = `{"page":{"id":"01JMDK9XYNY6RXSED6SDWW50WY"},"status":{"indicator":"major"},"components":[
 {"id":"01JMXBNJXG1S2D9V65P1ZZTD94","name":"Login","status":"operational"},
 {"id":"01KMKFAMWKQ81YWSE1Z18R6VHR","name":"Codex in ChatGPT Desktop","status":"operational"},
 {"id":"01JVCV8YSWZFRSM1G5CVP253SK","name":"Codex on Web","status":"major_outage"},
 {"id":"01KMP3KP5MGE23B80K1EK4S8PV","name":"Codex API","status":"operational"},
 {"id":"01KMKFAMWKNQ84Z1766MV08ZDE","name":"CLI","status":"operational"},
 {"id":"01KMP3KP5M8X0EBTVW6KN327EE","name":"VS Code extension","status":"operational"}]}`
	const events = `{"page":{"id":"01JMDK9XYNY6RXSED6SDWW50WY"},"incidents":[{"name":"Codex Web is unavailable","status":"investigating","id":"demo123","updated_at":"TIME","incident_updates":[{"status":"investigating","body":"Investigating","created_at":"TIME"}]}]}`
	calls := 0
	mode := "active"
	f.incidents.client.Transport = statusTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		body := summary
		if mode == "healthy" {
			body = strings.Replace(body, "major_outage", "operational", 1)
		}
		if strings.HasSuffix(r.URL.Path, "incidents.json") {
			body = strings.ReplaceAll(events, "TIME", start.Format(time.RFC3339))
			if mode == "broken" {
				body = "{}"
			}
			if mode == "resolved" {
				body = strings.ReplaceAll(body, "investigating", "resolved")
			}
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "Date": {f.store.Now().Format(http.TimeFormat)}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if d := f.pollStatus(t.Context()); d != time.Minute || calls != 2 {
		t.Fatal(d, calls)
	}
	for i := 0; i < 3; i++ {
		resp := f.call(t, "/agent/v1/state", nil, 200)
		if resp["openaiStatus"] == nil {
			t.Fatal("missing incident")
		}
	}
	web := f.asTenant(t, f.device.TenantID, "GET", "/api/state", nil, 200)
	if web["openaiStatus"].(map[string]any)["level"] != "outage" || calls != 2 {
		t.Fatal("unexpected state fetch", calls)
	}
	delta.Store(int64(59 * time.Second))
	if f.pollStatus(t.Context()) != time.Second || calls != 2 {
		t.Fatal("polling too often")
	}
	mode = "broken"
	delta.Store(int64(time.Minute))
	f.pollStatus(t.Context())
	if calls != 4 || f.bannersFor(f.device.TenantID).OpenAIStatus != nil || f.incidents.problem == "" {
		t.Fatal("failed open")
	}
	mode = "active"
	delta.Store(int64(2 * time.Minute))
	f.pollStatus(t.Context())
	if calls != 6 || f.bannersFor(f.device.TenantID).OpenAIStatus == nil || f.incidents.problem != "" {
		t.Fatal("valid data did not recover")
	}
	f.call(t, statusPath, map[string]any{"action": "hide", "revision": 1, "id": "demo123"}, 200)
	mode = "healthy"
	delta.Store(int64(3 * time.Minute))
	f.pollStatus(t.Context())
	if calls != 7 || f.bannersFor(f.device.TenantID).OpenAIStatus != nil || f.incidents.problem != "" {
		t.Fatal("recovery not applied")
	}
	for i, next := range []string{"active", "resolved", "active"} {
		mode = next
		delta.Store(int64(time.Duration(4+i) * time.Minute))
		f.pollStatus(t.Context())
		cfg, err := f.store.StatusSettings()
		if err != nil || (len(cfg.Hidden) > 0) != (i == 0) || (f.bannersFor(f.device.TenantID).OpenAIStatus != nil) != (i == 2) {
			t.Fatal("only explicit resolution should retire a hide", i, cfg, err)
		}
	}
}

func TestOpenAIStatusManualEditAndVerification(t *testing.T) {
	f := newAuthFixture(t)
	b := f.at(t, "198.51.100.9")
	b.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	b.do("POST", statusPath, map[string]any{"action": "audience", "audience": "all", "revision": 0}, 200)
	publish := map[string]any{"action": "publish", "revision": 1, "scope": "codex", "level": "degraded", "text": "部分请求变慢", "minutes": 60}
	f.now = f.now.Add(11 * time.Minute)
	verify := func() {
		t.Helper()
		if out := b.do("POST", statusPath, publish, 403); out["code"] != "verify_required" {
			t.Fatal(out)
		}
		if err := f.store.VerifySession(f.sessionHash(b.cookie)); err != nil {
			t.Fatal(err)
		}
	}
	verify()
	first := b.do("POST", statusPath, publish, 200)["manual"].(map[string]any)
	f.now = f.now.Add(11 * time.Minute)
	publish["id"], publish["revision"], publish["text"] = first["id"], 2, "部分请求失败"
	delete(publish, "minutes")
	verify()
	second := b.do("POST", statusPath, publish, 200)["manual"].(map[string]any)
	if second["expiresAt"] != first["expiresAt"] || second["text"] != publish["text"] {
		t.Fatal(first, second)
	}
	publish["id"], publish["revision"], publish["minutes"] = second["id"], 3, 30
	third := b.do("POST", statusPath, publish, 200)["manual"].(map[string]any)
	if third["expiresAt"] != f.now.UTC().Add(30*time.Minute).Format(time.RFC3339) {
		t.Fatal(third)
	}
	f.now = f.now.Add(11 * time.Minute)
	b.do("POST", statusPath, map[string]any{"action": "end", "revision": 4, "id": third["id"]}, 200)
	publish["revision"], publish["id"] = 5, third["id"]
	b.do("POST", statusPath, publish, 403)
	if err := f.store.VerifySession(f.sessionHash(b.cookie)); err != nil {
		t.Fatal(err)
	}
	b.do("POST", statusPath, publish, 409)
}

func TestOpenAIStatusRestartDuringBackoff(t *testing.T) {
	f := newGatewayFixture(t, nil)
	m := f.incidents
	calls := 0
	audience := func(rev int, value string) {
		t.Helper()
		f.call(t, statusPath, map[string]any{"action": "audience", "audience": value, "revision": rev}, 200)
	}
	m.client.Transport = statusTransport(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 2 {
			audience(3, "off")
			audience(4, "all")
		}
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"999999"}}, Body: http.NoBody}, nil
	})
	audience(0, "all")
	if d := f.pollStatus(t.Context()); d != 24*time.Hour {
		t.Error(d)
	}
	audience(1, "off")
	audience(2, "all")
	f.pollStatus(t.Context())
	if calls != 2 || !m.next.IsZero() || m.failures != 0 {
		t.Fatal(calls, m.next, m.failures)
	}
	f.pollStatus(t.Context())
	if calls != 3 || m.failures != 1 {
		t.Fatal(calls, m.failures)
	}
}
