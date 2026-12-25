package server

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

type usageEnv struct {
	*gatewayFixture
	us     *usagestore.Store
	v      *vault.Vault
	tenant string
}

type usageDevice struct {
	dev    store.Device
	client *http.Client
}

type usageEnvOpts struct {
	enabled  *bool
	upstream http.HandlerFunc
}

func newUsageEnv(t *testing.T, opts usageEnvOpts) *usageEnv {
	t.Helper()
	dir := t.TempDir()
	v, err := vault.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "gateway.db")
	st, err := store.Open(dbPath, v)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	us, err := usagestore.Open(filepath.Join(dir, "usage.db"), st.InstallationID(), v.UsageDedupKeyCheck, usagestore.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { us.Close() })
	upstream := opts.upstream
	if upstream == nil {
		upstream = func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected upstream request: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}
	mock := httptest.NewServer(upstream)
	t.Cleanup(mock.Close)
	oa := oauth.NewClient()
	oa.AuthBaseURL, oa.ChatGPTBaseURL = mock.URL, mock.URL
	t.Cleanup(oa.CloseIdleConnections)
	h := hub.New()
	c := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	s := New(st, oa, c, h, Config{AdminKey: "test-admin", UsageStore: us, Vault: v, UsageEnabled: opts.enabled})
	ts := httptest.NewTLSServer(s.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		s.Shutdown()
		h.CloseAll(hub.CloseCodeServerClosing, "shutdown")
		s.Wait()
	})
	tenant, err := st.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "UsageT1", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(s.sessionHash("admin-session"), "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	f := &gatewayFixture{Server: s, agent: ts, dbPath: dbPath}
	e := &usageEnv{gatewayFixture: f, us: us, v: v, tenant: tenant}
	first := e.addDevice(t, tenant, "dev-a")
	f.device, f.client = first.dev, first.client
	return e
}

func (e *usageEnv) addDevice(t *testing.T, tenantID, name string) usageDevice {
	t.Helper()
	dev, _, token, err := e.store.BindDevice(tenantID, name, "", "", "", store.AppInfo{})
	if err != nil {
		t.Fatal(err)
	}
	return usageDevice{dev: dev, client: e.clientFor(token)}
}

func (e *usageEnv) primary() usageDevice { return usageDevice{dev: e.device, client: e.client} }

func (e *usageEnv) shareGrant(t *testing.T, accountID, deviceID string) store.Grant {
	t.Helper()
	g, _, err := e.store.CreateShareGrant(accountID, deviceID, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func agentDo(t *testing.T, e *usageEnv, c *http.Client, method, path string, body []byte, hdr map[string]string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, e.agent.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, buf.Bytes()
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func usageConfig(t *testing.T, e *usageEnv, d usageDevice) usage.UsageConfigResponse {
	t.Helper()
	code, _, body := agentDo(t, e, d.client, http.MethodGet, "/agent/v1/usage/config", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("config: %d %s", code, body)
	}
	var cfg usage.UsageConfigResponse
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func dedupKey(t *testing.T, cfg usage.UsageConfigResponse) []byte {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(cfg.DedupKey)
	if err != nil || len(key) != 32 {
		t.Fatalf("dedup key: %d bytes, %v", len(key), err)
	}
	return key
}

func usageEvent(t *testing.T, key []byte, responseID, grantID string, loggedMs int64) usage.WireUsageEvent {
	t.Helper()
	eid, err := usage.EventIDForResponse(key, responseID)
	if err != nil {
		t.Fatal(err)
	}
	return usage.WireUsageEvent{
		EID: usage.EncodeEID(eid), GrantID: grantID, LoggedMs: loggedMs,
		Semantics: usage.SemanticsV1, Source: usage.SourceResponseRecord, Quality: usage.QualityObservedHigh, Model: "gpt-5",
		Tokens: usage.TokenCounts{Input: 100, CachedInput: 10, Output: 50, ReasoningOutput: 5, ReportedTotal: 150},
	}
}

func postBatch(t *testing.T, e *usageEnv, d usageDevice, req usage.UsageBatchRequest, want int) usage.UsageBatchResponse {
	t.Helper()
	code, _, body := agentDo(t, e, d.client, http.MethodPost, "/agent/v1/usage/batches", mustJSON(t, req), nil)
	if code != want {
		t.Fatalf("batch: want %d got %d %s", want, code, body)
	}
	var resp usage.UsageBatchResponse
	if code == http.StatusOK {
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatal(err)
		}
	}
	return resp
}

// web performs a Control Plane request with the given session token.
func (e *usageEnv) web(t *testing.T, session, method, path string, want int) map[string]any {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	w := httptest.NewRecorder()
	e.Handler().ServeHTTP(w, req)
	var out map[string]any
	if err := json.NewDecoder(w.Result().Body).Decode(&out); err != nil {
		t.Fatalf("%s %s: decode: %v", method, path, err)
	}
	if w.Code != want {
		t.Fatalf("%s %s: want %d got %d (%v)", method, path, want, w.Code, out["error"])
	}
	return out
}

func (e *usageEnv) tenantSession(t *testing.T, tenantID string) string {
	t.Helper()
	sess := "tenant-usage-" + tenantID
	if err := e.store.CreateSession(e.sessionHash(sess), "tenant", tenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	return sess
}

func rawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// pinLastSeen sets a sentinel last_seen_at so any liveness write is detectable.
func pinLastSeen(t *testing.T, db *sql.DB, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := db.Exec(`UPDATE devices SET last_seen_at = 1000 WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
}

func assertLastSeenPinned(t *testing.T, db *sql.DB, ids ...string) {
	t.Helper()
	for _, id := range ids {
		var seen int64
		if err := db.QueryRow(`SELECT last_seen_at FROM devices WHERE id = ?`, id).Scan(&seen); err != nil {
			t.Fatal(err)
		}
		if seen != 1000 {
			t.Fatalf("usage channel touched devices.last_seen_at of %s: %d", id, seen)
		}
	}
}

func totals(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("missing %s in %v", key, m)
	}
	return v
}

func num(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

func rowsOf(t *testing.T, m map[string]any, key string) []map[string]any {
	t.Helper()
	raw, ok := m[key].([]any)
	if !ok {
		t.Fatalf("%s must be a JSON array: %v", key, m[key])
	}
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.(map[string]any))
	}
	return out
}

func rowByKey(rows []map[string]any, key string) map[string]any {
	for _, r := range rows {
		if r["key"] == key {
			return r
		}
	}
	return nil
}

func TestAgentUsageConfigAndBatches(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	a := e.primary()
	b := e.addDevice(t, e.tenant, "dev-b")
	acc := addShareAccount(t, e.store, "usage-acc")
	ga := e.shareGrant(t, acc, a.dev.ID)
	gb := e.shareGrant(t, acc, b.dev.ID)
	db := rawDB(t, e.dbPath)
	pinLastSeen(t, db, a.dev.ID, b.dev.ID)

	cfg := usageConfig(t, e, a)
	key := dedupKey(t, cfg)
	if !cfg.Enabled || cfg.KeyVersion != e.us.KeyVersion() || cfg.AcceptWindowSeconds != usage.AcceptWindowSeconds ||
		cfg.MaxBatchEvents != usage.MaxBatchEvents || cfg.MinIntervalSeconds != 30 {
		t.Fatalf("config: %+v", cfg)
	}
	want, err := e.v.DeriveUsageDedupKey(e.store.InstallationID(), e.tenant, cfg.KeyVersion)
	if err != nil || !bytes.Equal(key, want) {
		t.Fatalf("config key is not the tenant-derived key: %v", err)
	}
	// Every device of the tenant receives the same key.
	if other := dedupKey(t, usageConfig(t, e, b)); !bytes.Equal(other, key) {
		t.Fatal("devices of the same tenant must share the dedup key")
	}

	now := time.Now().UnixMilli()
	ev := usageEvent(t, key, "resp-1", ga.ID, now)
	resp := postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{ev}}, http.StatusOK)
	if len(resp.Accepted) != 1 || resp.Accepted[0] != ev.EID || resp.StaleKey {
		t.Fatalf("accepted: %+v", resp)
	}
	resp = postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{ev}}, http.StatusOK)
	if len(resp.Duplicate) != 1 || len(resp.Accepted) != 0 {
		t.Fatalf("replay must be duplicate: %+v", resp)
	}
	// A stale key version is flagged rather than counted.
	resp = postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion + 1, Events: []usage.WireUsageEvent{usageEvent(t, key, "resp-stale", ga.ID, now)}}, http.StatusOK)
	if !resp.StaleKey || len(resp.Accepted) != 0 {
		t.Fatalf("stale key: %+v", resp)
	}

	// Device A cannot spend device B's grant, even within the same tenant.
	foreign := usageEvent(t, key, "resp-foreign", gb.ID, now)
	resp = postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{foreign}}, http.StatusOK)
	if len(resp.Rejected) != 1 || resp.Rejected[0].Reason != usagestore.RejectUnknownGrant {
		t.Fatalf("foreign grant: %+v", resp)
	}

	body := mustJSON(t, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{usageEvent(t, key, "resp-gz", ga.ID, now)}})
	if code, _, out := agentDo(t, e, a.client, http.MethodPost, "/agent/v1/usage/batches", body, map[string]string{"Content-Encoding": "gzip"}); code != http.StatusUnsupportedMediaType {
		t.Fatalf("gzip: %d %s", code, out)
	}
	huge := append([]byte(`{"keyVersion":1,"events":[]`), bytes.Repeat([]byte(" "), usage.MaxBatchBytes)...)
	huge = append(huge, '}')
	if code, _, out := agentDo(t, e, a.client, http.MethodPost, "/agent/v1/usage/batches", huge, nil); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize: %d %s", code, out)
	}
	tooMany := make([]usage.WireUsageEvent, usage.MaxBatchEvents+1)
	for i := range tooMany {
		tooMany[i] = usageEvent(t, key, fmt.Sprintf("many-%d", i), ga.ID, now)
	}
	postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: tooMany}, http.StatusBadRequest)
	postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion}, http.StatusBadRequest)
	grants := make([]usage.WireUsageEvent, usage.MaxBatchGrants+1)
	for i := range grants {
		grants[i] = usageEvent(t, key, fmt.Sprintf("grant-%d", i), fmt.Sprintf("g-%d", i), now)
	}
	postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: grants}, http.StatusBadRequest)
	if code, _, out := agentDo(t, e, a.client, http.MethodPost, "/agent/v1/usage/batches", []byte(`{"keyVersion":1,"events":[],"tenantId":"x"}`), nil); code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d %s", code, out)
	}
	if code, _, _ := agentDo(t, e, a.client, http.MethodPost, "/agent/v1/usage/batches", body, map[string]string{"Origin": "https://evil.test"}); code != http.StatusForbidden {
		t.Fatalf("browser origin accepted: %d", code)
	}
	// The usage routes are also mounted on the Control Plane handler (Bearer devices).
	req := httptest.NewRequest(http.MethodGet, "/agent/v1/usage/config", nil)
	w := httptest.NewRecorder()
	e.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated config: %d", w.Code)
	}

	sum := e.web(t, "admin-session", http.MethodGet, "/api/usage/summary", http.StatusOK)
	if f := totals(t, sum, "formal"); num(f["eventCount"]) != 1 || num(f["observedTotal"]) != 150 {
		t.Fatalf("summary: %v", sum)
	}
	assertLastSeenPinned(t, db, a.dev.ID, b.dev.ID)
}

func TestAgentUsageCrossDeviceConflict(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	devs := []usageDevice{e.primary(), e.addDevice(t, e.tenant, "dev-b"), e.addDevice(t, e.tenant, "dev-c")}
	acc := addShareAccount(t, e.store, "conflict-acc")
	grantOf := map[string]string{}
	for _, d := range devs {
		grantOf[d.dev.ID] = e.shareGrant(t, acc, d.dev.ID).ID
	}
	cfg := usageConfig(t, e, devs[0])
	key := dedupKey(t, cfg)
	logged := time.Now().UnixMilli()
	// A -> B -> C -> A uploads of the same response (e.g. a synced ~/.codex).
	for i, d := range []usageDevice{devs[0], devs[1], devs[2], devs[0]} {
		ev := usageEvent(t, key, "shared-resp", grantOf[d.dev.ID], logged)
		resp := postBatch(t, e, d, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{ev}}, http.StatusOK)
		if (i == 0) != (len(resp.Accepted) == 1) || (i > 0) != (len(resp.Duplicate) == 1) {
			t.Fatalf("upload %d: %+v", i, resp)
		}
	}
	for _, sess := range []string{"admin-session", e.tenantSession(t, e.tenant)} {
		sum := e.web(t, sess, http.MethodGet, "/api/usage/summary", http.StatusOK)
		if f := totals(t, sum, "formal"); num(f["eventCount"]) != 1 || num(f["observedTotal"]) != 150 || num(sum["conflictEvents"]) != 1 {
			t.Fatalf("%s: tenant total must stay 1x: %v", sess, sum)
		}
		rows := rowsOf(t, e.web(t, sess, http.MethodGet, "/api/usage/breakdown?by=device", http.StatusOK), "rows")
		if len(rows) != 1 {
			t.Fatalf("device rows: %v", rows)
		}
		if r := rows[0]; r["key"] != usage.ConflictDeviceID || r["conflict"] != true || r["deleted"] != false ||
			r["label"] != "跨设备冲突（重复同步）" || num(totals(t, r, "formal")["eventCount"]) != 1 {
			t.Fatalf("conflict row: %v", r)
		}
	}
}

func TestAgentUsageStatusAndRateLimit(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	a := e.primary()
	db := rawDB(t, e.dbPath)
	pinLastSeen(t, db, a.dev.ID)
	status := func(body string) (int, http.Header) {
		code, hdr, _ := agentDo(t, e, a.client, http.MethodPost, "/agent/v1/usage/status", []byte(body), nil)
		return code, hdr
	}
	if code, _ := status(`{"state":"partial","collector_version":"1.2.3","covered_seconds_24h":3600,"gap_not_managed_min":5}`); code != http.StatusOK {
		t.Fatalf("status: %d", code)
	}
	if code, _ := status(`{"state":"sleeping"}`); code != http.StatusBadRequest {
		t.Fatalf("invalid state: %d", code)
	}
	if code, _ := status(`{"state":"active","oversize_lines":-1}`); code != http.StatusBadRequest {
		t.Fatalf("negative counter: %d", code)
	}
	if code, _ := status(`{"state":"active","covered_seconds_24h":86401}`); code != http.StatusBadRequest {
		t.Fatalf("covered seconds overflow: %d", code)
	}
	if code, _ := status(`{"state":"active","pad":"` + strings.Repeat("x", usageStatusMaxBytes) + `"}`); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status: %d", code)
	}

	devices := rowsOf(t, e.web(t, e.tenantSession(t, e.tenant), http.MethodGet, "/api/usage/devices", http.StatusOK), "devices")
	if len(devices) != 1 || devices[0]["deviceId"] != a.dev.ID || devices[0]["collectionState"] != "partial" ||
		devices[0]["collectorVersion"] != "1.2.3" || num(devices[0]["coveredSeconds24h"]) != 3600 || devices[0]["deviceName"] != "dev-a" ||
		devices[0]["tenantName"] != "UsageT1" || devices[0]["deleted"] != false || devices[0]["lastSyncAt"] != "" || devices[0]["updatedAt"] == "" {
		t.Fatalf("devices: %v", devices)
	}

	// 5 requests used so far; the per-device budget is 12 per window.
	for i := 5; i < usageStatusDeviceLimit; i++ {
		if code, _ := status(`{"state":"active"}`); code != http.StatusOK {
			t.Fatalf("request %d: %d", i, code)
		}
	}
	code, hdr := status(`{"state":"active"}`)
	if code != http.StatusTooManyRequests {
		t.Fatalf("rate limit: %d", code)
	}
	if ra, err := strconv.Atoi(hdr.Get("Retry-After")); err != nil || ra <= 0 || ra > int(usageLimitWindow.Seconds()) {
		t.Fatalf("Retry-After: %q", hdr.Get("Retry-After"))
	}
	assertLastSeenPinned(t, db, a.dev.ID)
}

func TestUsageLimiterWindows(t *testing.T) {
	l := newUsageLimiter()
	now := time.Unix(1_000_000, 0)
	l.now = func() time.Time { return now }
	dev1 := usageQuota{key: "d1", max: 2, window: time.Minute}
	dev2 := usageQuota{key: "d2", max: 2, window: time.Minute}
	tenant := usageQuota{key: "t", max: 3, window: time.Minute}
	for i := 0; i < 2; i++ {
		if ok, _ := l.allow(dev1, tenant); !ok {
			t.Fatal("within budget")
		}
	}
	if ok, wait := l.allow(dev1, tenant); ok || wait != time.Minute {
		t.Fatalf("device budget: %v %v", ok, wait)
	}
	if ok, _ := l.allow(dev2, tenant); !ok {
		t.Fatal("other device within tenant budget")
	}
	// The tenant budget is exhausted; a refusal must not consume device budget.
	if ok, _ := l.allow(dev2, tenant); ok {
		t.Fatal("tenant budget exceeded")
	}
	now = now.Add(30 * time.Second)
	if ok, wait := l.allow(dev2, tenant); ok || wait != 30*time.Second {
		t.Fatalf("remaining wait: %v %v", ok, wait)
	}
	now = now.Add(31 * time.Second)
	for i := 0; i < 2; i++ {
		if ok, _ := l.allow(dev2, tenant); !ok {
			t.Fatal("window must reset")
		}
	}
	if len(l.windows) > 3 {
		t.Fatalf("limiter leaked windows: %d", len(l.windows))
	}
}

func TestUsageDisabledByServer(t *testing.T) {
	off := false
	e := newUsageEnv(t, usageEnvOpts{enabled: &off})
	a := e.primary()
	cfg := usageConfig(t, e, a)
	if cfg.Enabled || cfg.DedupKey != "" || cfg.KeyVersion != e.us.KeyVersion() || cfg.MaxBatchEvents != usage.MaxBatchEvents || cfg.MinIntervalSeconds != 30 {
		t.Fatalf("disabled config must hide the key: %+v", cfg)
	}
	code, hdr, _ := agentDo(t, e, a.client, http.MethodPost, "/agent/v1/usage/batches", []byte(`{"keyVersion":1,"events":[]}`), nil)
	if code != http.StatusServiceUnavailable || hdr.Get("Retry-After") != "300" {
		t.Fatalf("disabled batches: %d %q", code, hdr.Get("Retry-After"))
	}
	if code, _, _ := agentDo(t, e, a.client, http.MethodPost, "/agent/v1/usage/status", []byte(`{"state":"paused_by_server"}`), nil); code != http.StatusOK {
		t.Fatalf("status while disabled: %d", code)
	}
	if sum := e.web(t, "admin-session", http.MethodGet, "/api/usage/summary", http.StatusOK); sum["enabled"] != false {
		t.Fatalf("summary enabled: %v", sum)
	}
}

func TestUsageWithoutUsageStore(t *testing.T) {
	f := newGatewayFixture(t, nil)
	e := &usageEnv{gatewayFixture: f}
	d := e.primary()
	code, _, body := agentDo(t, e, d.client, http.MethodGet, "/agent/v1/usage/config", nil, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"enabled":false`) {
		t.Fatalf("config without store: %d %s", code, body)
	}
	var cfg usage.UsageConfigResponse
	if err := json.Unmarshal(body, &cfg); err != nil || cfg.DedupKey != "" {
		t.Fatalf("config: %+v %v", cfg, err)
	}
	for _, p := range []string{"/agent/v1/usage/batches", "/agent/v1/usage/status"} {
		if code, _, _ := agentDo(t, e, d.client, http.MethodPost, p, []byte(`{}`), nil); code != http.StatusServiceUnavailable {
			t.Fatalf("%s without store: %d", p, code)
		}
	}
	sum := e.web(t, "admin-session", http.MethodGet, "/api/usage/summary", http.StatusOK)
	if sum["enabled"] != false || sum["timezone"] != "Asia/Shanghai" || sum["from"] == "" || sum["to"] == "" {
		t.Fatalf("summary: %v", sum)
	}
	if rowsOf(t, e.web(t, "admin-session", http.MethodGet, "/api/usage/series", http.StatusOK), "points") == nil ||
		rowsOf(t, e.web(t, "admin-session", http.MethodGet, "/api/usage/breakdown", http.StatusOK), "rows") == nil ||
		rowsOf(t, e.web(t, "admin-session", http.MethodGet, "/api/usage/devices", http.StatusOK), "devices") == nil ||
		rowsOf(t, e.web(t, "admin-session", http.MethodGet, "/api/admin/accounts/x/quota-history", http.StatusOK), "points") == nil {
		t.Fatal("empty collections must be JSON arrays")
	}
	e.web(t, "admin-session", http.MethodPost, "/api/admin/tenants/t1/usage/erase", http.StatusServiceUnavailable)
	for _, failed := range []bool{false, true} {
		e.usageOn, e.usageFailed = false, failed
		for _, path := range []string{"/api/usage/report", "/api/usage/summary"} {
			if got := e.web(t, "admin-session", http.MethodGet, path, http.StatusOK); got["available"] != !failed {
				t.Fatal(path, failed, got["available"])
			}
		}
	}
}

func TestUsageWebTenantIsolation(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	t2, err := e.store.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "UsageT2", MaxDevices: 2, MaxSharedGrants: 2, MaxLeases: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	a := e.primary()
	other := e.addDevice(t, t2, "dev-other")
	acc := addShareAccount(t, e.store, "iso-acc")
	ga := e.shareGrant(t, acc, a.dev.ID)
	go2 := e.shareGrant(t, acc, other.dev.ID)
	now := time.Now().UnixMilli()
	cfg1, cfg2 := usageConfig(t, e, a), usageConfig(t, e, other)
	k1, k2 := dedupKey(t, cfg1), dedupKey(t, cfg2)
	if bytes.Equal(k1, k2) {
		t.Fatal("tenants must not share dedup keys")
	}
	postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg1.KeyVersion, Events: []usage.WireUsageEvent{usageEvent(t, k1, "t1-a", ga.ID, now)}}, http.StatusOK)
	var evs []usage.WireUsageEvent
	for i := range 3 {
		evs = append(evs, usageEvent(t, k2, fmt.Sprintf("t2-%d", i), go2.ID, now))
	}
	postBatch(t, e, other, usage.UsageBatchRequest{KeyVersion: cfg2.KeyVersion, Events: evs}, http.StatusOK)
	agentDo(t, e, other.client, http.MethodPost, "/agent/v1/usage/status", []byte(`{"state":"active"}`), nil)
	agentDo(t, e, a.client, http.MethodPost, "/agent/v1/usage/status", []byte(`{"state":"active"}`), nil)

	t1 := e.tenantSession(t, e.tenant)
	for _, q := range []string{"", "?tenantId=" + t2} {
		sum := e.web(t, t1, http.MethodGet, "/api/usage/summary"+q, http.StatusOK)
		if num(totals(t, sum, "formal")["eventCount"]) != 1 {
			t.Fatalf("tenant summary %q leaked: %v", q, sum)
		}
		series := rowsOf(t, e.web(t, t1, http.MethodGet, "/api/usage/series?granularity=hour"+strings.Replace(q, "?", "&", 1), http.StatusOK), "points")
		var n int64
		for _, p := range series {
			n += num(totals(t, p, "formal")["eventCount"])
		}
		if n != 1 {
			t.Fatalf("tenant series %q leaked: %v", q, series)
		}
		devs := rowsOf(t, e.web(t, t1, http.MethodGet, "/api/usage/devices"+q, http.StatusOK), "devices")
		if len(devs) != 1 || devs[0]["deviceId"] != a.dev.ID {
			t.Fatalf("tenant devices %q leaked: %v", q, devs)
		}
		rows := rowsOf(t, e.web(t, t1, http.MethodGet, "/api/usage/breakdown?by=device"+strings.Replace(q, "?", "&", 1), http.StatusOK), "rows")
		if len(rows) != 1 || rows[0]["key"] != a.dev.ID {
			t.Fatalf("tenant breakdown %q leaked: %v", q, rows)
		}
	}
	// Filtering on another tenant's device yields nothing rather than its data.
	if sum := e.web(t, t1, http.MethodGet, "/api/usage/summary?deviceId="+other.dev.ID, http.StatusOK); num(totals(t, sum, "formal")["eventCount"]) != 0 {
		t.Fatalf("cross-tenant device filter leaked: %v", sum)
	}
	e.web(t, t1, http.MethodGet, "/api/usage/breakdown?by=tenant", http.StatusForbidden)
	e.web(t, t1, http.MethodGet, "/api/admin/accounts/"+acc+"/quota-history", http.StatusForbidden)
	e.web(t, t1, http.MethodPost, "/api/admin/tenants/"+t2+"/usage/erase", http.StatusForbidden)
	e.web(t, t1, http.MethodGet, "/api/usage/summary?tz=Mars/Base", http.StatusBadRequest)
	e.web(t, t1, http.MethodGet, "/api/usage/summary?from=yesterday", http.StatusBadRequest)
	e.web(t, t1, http.MethodGet, "/api/usage/series?granularity=week", http.StatusBadRequest)
	e.web(t, t1, http.MethodGet, "/api/usage/breakdown?by=email", http.StatusBadRequest)

	// Platform sees everything and may narrow to one tenant.
	if sum := e.web(t, "admin-session", http.MethodGet, "/api/usage/summary", http.StatusOK); num(totals(t, sum, "formal")["eventCount"]) != 4 {
		t.Fatalf("platform summary: %v", sum)
	}
	from := strconv.FormatInt(now-3_600_000, 10)
	to := time.UnixMilli(now + 3_600_000).UTC().Format(time.RFC3339)
	sum := e.web(t, "admin-session", http.MethodGet, "/api/usage/summary?tenantId="+t2+"&from="+from+"&to="+to, http.StatusOK)
	if num(totals(t, sum, "formal")["eventCount"]) != 3 || sum["to"] != to {
		t.Fatalf("platform tenant filter: %v", sum)
	}
	if devs := rowsOf(t, e.web(t, "admin-session", http.MethodGet, "/api/usage/devices?tenantId="+t2, http.StatusOK), "devices"); len(devs) != 1 || devs[0]["tenantName"] != "UsageT2" {
		t.Fatalf("platform devices: %v", devs)
	}
	rows := rowsOf(t, e.web(t, "admin-session", http.MethodGet, "/api/usage/breakdown?by=tenant", http.StatusOK), "rows")
	if len(rows) != 2 || rows[0]["key"] != t2 || rows[0]["label"] != "UsageT2" || rowByKey(rows, e.tenant)["label"] != "UsageT1" {
		t.Fatalf("platform tenant breakdown: %v", rows)
	}
	models := e.web(t, "admin-session", http.MethodGet, "/api/usage/breakdown", http.StatusOK)
	if models["by"] != "model" || len(rowsOf(t, models, "rows")) != 1 || rowsOf(t, models, "rows")[0]["label"] != "gpt-5" {
		t.Fatalf("model breakdown: %v", models)
	}
}

func TestUsageBreakdownDeletedEntitiesAndTenantLabels(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	a := e.primary()
	b := e.addDevice(t, e.tenant, "dev-b")
	keep := addShareAccount(t, e.store, "keep-label")
	gone := addShareAccount(t, e.store, "gone-label")
	gKeep := e.shareGrant(t, keep, a.dev.ID)
	gGone := e.shareGrant(t, gone, b.dev.ID)
	cfg := usageConfig(t, e, a)
	key := dedupKey(t, cfg)
	now := time.Now().UnixMilli()
	postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{usageEvent(t, key, "keep-1", gKeep.ID, now)}}, http.StatusOK)
	postBatch(t, e, b, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{usageEvent(t, key, "gone-1", gGone.ID, now)}}, http.StatusOK)
	agentDo(t, e, b.client, http.MethodPost, "/agent/v1/usage/status", []byte(`{"state":"active"}`), nil)

	// Direct grants do not put an account on the tenant's visible list.
	pool, err := e.store.CreatePool("visible", "", []string{keep}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.store.UpdateTenant(e.tenant, store.TenantInput{Name: "UsageT1", MaxDevices: 5, MaxSharedGrants: 5, Pools: []store.TenantPoolInput{{PoolID: pool}}}, "platform"); err != nil {
		t.Fatal(err)
	}
	keepAcc, err := e.store.GetAccount(keep)
	if err != nil {
		t.Fatal(err)
	}
	t1 := e.tenantSession(t, e.tenant)
	rows := rowsOf(t, e.web(t, t1, http.MethodGet, "/api/usage/breakdown?by=account", http.StatusOK), "rows")
	r := rowByKey(rows, keep)
	if r == nil || r["label"] != store.TenantAccountName(keepAcc.Email) || r["label"] == "keep-label" || r["subLabel"] != "plus" || r["deleted"] != false {
		t.Fatalf("tenant account label must be the tenant-facing name: %v", rows)
	}
	hidden := rowByKey(rows, gone)
	if hidden == nil || hidden["subLabel"] != "" || hidden["deleted"] != true || !strings.HasPrefix(hidden["label"].(string), "已移除账号 #") {
		t.Fatalf("hidden live account leaked: %v", hidden)
	}
	e.web(t, "admin-session", "GET", "/api/usage/report?view=customer", 400)
	e.web(t, "admin-session", "GET", "/api/usage/report?view=customer&tenantId="+e.tenant+"&by=tenant", 403)
	e.web(t, t1, "GET", "/api/usage/report?by=tenant", 403)
	for session, scope := range map[string]string{t1: "&tenantId=other", "admin-session": "&view=customer&tenantId=" + e.tenant} {
		result := e.web(t, session, "GET", "/api/usage/report?by=account&tz=UTC"+scope, 200)
		summary := result["summary"].(map[string]any)
		if result["enabled"] != true || result["timezone"] != "UTC" || num(totals(t, summary, "formal")["eventCount"]) != 2 || len(rowsOf(t, result, "daily")) == 0 {
			t.Fatalf("bad report: %v", result)
		}
		accountRows := rowsOf(t, result, "breakdown")
		if got := rowByKey(accountRows, gone); got == nil || got["label"] != hidden["label"] || got["subLabel"] != "" || rowByKey(accountRows, keep)["label"] != r["label"] {
			t.Fatalf("inconsistent customer projection: %v", accountRows)
		}
	}
	if removedAccountLabel(e.tenant, keep) == hidden["label"] || removedAccountLabel("other", gone) == hidden["label"] {
		t.Fatal("account aliases are not isolated")
	}
	pr := rowByKey(rowsOf(t, e.web(t, "admin-session", http.MethodGet, "/api/usage/breakdown?by=account", http.StatusOK), "rows"), keep)
	if pr == nil || pr["label"] != "keep-label" {
		t.Fatalf("platform account label: %v", pr)
	}

	// Delete the account (after closing its grant) and the device row.
	if _, _, err := e.store.ReleaseGrant(gGone.ID, "", true, "platform"); err != nil {
		t.Fatal(err)
	}
	deletion := "/api/accounts/" + gone + "/deletion"
	preview := e.call(t, deletion, nil, 200)
	e.call(t, deletion, map[string]any{"impactVersion": preview["impactVersion"]}, 200)
	db := rawDB(t, e.dbPath)
	if _, err := db.Exec(`DELETE FROM devices WHERE id = ?`, b.dev.ID); err != nil {
		t.Fatal(err)
	}

	for _, sess := range []string{"admin-session", t1} {
		sum := e.web(t, sess, http.MethodGet, "/api/usage/summary", http.StatusOK)
		if num(totals(t, sum, "formal")["eventCount"]) != 2 {
			t.Fatalf("%s: deleted history must be kept: %v", sess, sum)
		}
		accRows := rowsOf(t, e.web(t, sess, http.MethodGet, "/api/usage/breakdown?by=account", http.StatusOK), "rows")
		dr := rowByKey(accRows, gone)
		wantLabel := removedAccountLabel(e.tenant, gone)
		if sess == "admin-session" {
			wantLabel = "已删除账号 (" + gone[:8] + ")"
		}
		if len(accRows) != 2 || dr == nil || dr["deleted"] != true || dr["label"] != wantLabel || num(totals(t, dr, "formal")["eventCount"]) != 1 {
			t.Fatalf("%s: deleted account row: %v", sess, accRows)
		}
		devRows := rowsOf(t, e.web(t, sess, http.MethodGet, "/api/usage/breakdown?by=device", http.StatusOK), "rows")
		gd := rowByKey(devRows, b.dev.ID)
		if len(devRows) != 2 || gd == nil || gd["deleted"] != true || gd["label"] != "已删除设备 ("+b.dev.ID[:8]+")" {
			t.Fatalf("%s: deleted device row: %v", sess, devRows)
		}
		if live := rowByKey(devRows, a.dev.ID); live == nil || live["label"] != "dev-a" || live["deleted"] != false {
			t.Fatalf("%s: live device row: %v", sess, devRows)
		}
		// Both devices synced a batch, so both have a status row (a first
		// batch records last_sync_at even before any status report).
		devs := rowsOf(t, e.web(t, sess, http.MethodGet, "/api/usage/devices", http.StatusOK), "devices")
		var goneDev, liveDev map[string]any
		for _, d := range devs {
			switch d["deviceId"] {
			case b.dev.ID:
				goneDev = d
			case a.dev.ID:
				liveDev = d
			}
		}
		if len(devs) != 2 || goneDev == nil || goneDev["deleted"] != true || goneDev["deviceName"] != "已删除设备 ("+b.dev.ID[:8]+")" {
			t.Fatalf("%s: deleted device status: %v", sess, devs)
		}
		if liveDev == nil || liveDev["deleted"] != false || liveDev["deviceName"] != "dev-a" || liveDev["lastSyncAt"] == "" {
			t.Fatalf("%s: live device status: %v", sess, devs)
		}
	}
}

func TestQuotaHistoryAndProbeHook(t *testing.T) {
	var usageStatus atomic.Int32
	usageStatus.Store(200)
	e := newUsageEnv(t, usageEnvOpts{upstream: swapUpstream(&usageStatus)})
	acc := addShareAccount(t, e.store, "quota-acc")

	type sample struct {
		id string
		at int64
		q  store.QuotaSnapshot
	}
	var got []sample
	e.coord.OnQuotaSample = func(id string, at int64, q store.QuotaSnapshot) {
		got = append(got, sample{id, at, q})
		panic("observer failure must not affect probing")
	}
	out := e.web(t, "admin-session", http.MethodPost, "/api/accounts/"+acc+"/check-usage", http.StatusOK)
	if len(got) != 1 || got[0].id != acc || got[0].at <= 0 || !got[0].q.HasPrimaryWindow || got[0].q.HasSecondaryWindow || got[0].q.PrimaryUsedPercent != 3 {
		t.Fatalf("quota hook: %+v (%v)", got, out)
	}
	h, err := e.store.GetAccountHealth(acc)
	if err != nil || h.Status != oauth.HealthHealthy {
		t.Fatalf("hook panic changed health: %+v %v", h, err)
	}

	zero, reset, win := 0.0, time.Now().Add(time.Hour).Unix(), int64(18000)
	sampledAt := time.Now().Add(-time.Hour).Unix()
	if err := e.us.RecordQuotaSample(usagestore.QuotaSample{AccountID: acc, SampledAt: sampledAt, PrimaryPercent: &zero, PrimaryWindowSeconds: &win, PrimaryResetAt: &reset}); err != nil {
		t.Fatal(err)
	}
	hist := e.web(t, "admin-session", http.MethodGet, "/api/admin/accounts/"+acc+"/quota-history", http.StatusOK)
	points := rowsOf(t, hist, "points")
	if hist["accountId"] != acc || len(points) != 1 {
		t.Fatalf("history: %v", hist)
	}
	p := points[0]
	for _, k := range []string{"primaryPercent", "secondaryPercent", "secondaryWindowSeconds"} {
		if _, ok := p[k]; !ok {
			t.Fatalf("%s must be present (null when missing): %v", k, p)
		}
	}
	if v, ok := p["primaryPercent"].(float64); !ok || v != 0 {
		t.Fatalf("explicit 0%% must stay 0: %v", p)
	}
	if p["secondaryPercent"] != nil || p["secondaryWindowSeconds"] != nil || p["secondaryResetAt"] != "" {
		t.Fatalf("missing window must be null: %v", p)
	}
	if num(p["primaryWindowSeconds"]) != win || p["primaryResetAt"] != time.Unix(reset, 0).UTC().Format(time.RFC3339) ||
		p["sampledAt"] != time.Unix(sampledAt, 0).UTC().Format(time.RFC3339) || p["hourUtc"] != time.Unix(sampledAt/3600*3600, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("history point: %v", p)
	}
	// The chart's part: one row for as long as readings say the same.
	for i := range int64(3) {
		if err := e.us.RecordQuotaReading(usagestore.QuotaReading{AccountID: acc, At: sampledAt + i*600, Windows: []usagestore.QuotaWindow{{Seconds: win, Remaining: 40, ResetAt: reset}}}); err != nil {
			t.Fatal(err)
		}
	}
	hist = e.web(t, "admin-session", http.MethodGet, "/api/admin/accounts/"+acc+"/quota-history", http.StatusOK)
	series := rowsOf(t, hist, "windows")
	if raw, _ := json.Marshal(series[0]["rows"]); hist["available"] != true || len(series) != 1 || num(series[0]["seconds"]) != win || string(raw) != fmt.Sprintf("[[%d,%d,40,%d]]", sampledAt, sampledAt+1200, reset) {
		t.Fatalf("windows: %v", hist)
	}
	old := time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if pts := rowsOf(t, e.web(t, "admin-session", http.MethodGet, "/api/admin/accounts/"+acc+"/quota-history?to="+old, http.StatusOK), "points"); len(pts) != 0 {
		t.Fatalf("range filter: %v", pts)
	}
}

func TestUsageEraseBlocksReplay(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	a := e.primary()
	acc := addShareAccount(t, e.store, "erase-acc")
	g := e.shareGrant(t, acc, a.dev.ID)
	cfg := usageConfig(t, e, a)
	key := dedupKey(t, cfg)
	batch := usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{
		usageEvent(t, key, "erase-1", g.ID, time.Now().UnixMilli()),
		usageEvent(t, key, "erase-2", g.ID, time.Now().UnixMilli()),
	}}
	if resp := postBatch(t, e, a, batch, http.StatusOK); len(resp.Accepted) != 2 {
		t.Fatalf("ingest: %+v", resp)
	}
	e.web(t, "admin-session", http.MethodPost, "/api/admin/tenants/%20/usage/erase", http.StatusBadRequest)
	e.web(t, "admin-session", http.MethodPost, "/api/admin/tenants/bad%27id/usage/erase", http.StatusBadRequest)
	e.web(t, "admin-session", http.MethodPost, "/api/admin/tenants/"+strings.Repeat("x", 65)+"/usage/erase", http.StatusBadRequest)
	// Unknown tenant with no usage history: 404 and no tombstone created.
	e.web(t, "admin-session", http.MethodPost, "/api/admin/tenants/ten_doesnotexist/usage/erase", http.StatusNotFound)
	if has, err := e.us.HasTenantData("ten_doesnotexist"); err != nil || has {
		t.Fatalf("404 erase left data: %v %v", has, err)
	}
	out := e.web(t, "admin-session", http.MethodPost, "/api/admin/tenants/"+e.tenant+"/usage/erase", http.StatusOK)
	if out["ok"] != true || out["tenantId"] != e.tenant || out["status"] != "pending" {
		t.Fatalf("erase: %v", out)
	}
	cutoff, err := time.Parse(time.RFC3339, fmt.Sprint(out["erasedBefore"]))
	if err != nil || time.Since(cutoff) > time.Minute {
		t.Fatalf("erasedBefore: %v %v", out["erasedBefore"], err)
	}
	// An HTTP retry while pending keeps the original cutoff.
	time.Sleep(1100 * time.Millisecond)
	retry := e.web(t, "admin-session", http.MethodPost, "/api/admin/tenants/"+e.tenant+"/usage/erase", http.StatusOK)
	if retry["erasedBefore"] != out["erasedBefore"] {
		t.Fatalf("retry advanced cutoff: %v -> %v", out["erasedBefore"], retry["erasedBefore"])
	}
	var audits int
	if err := rawDB(t, e.dbPath).QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action = '擦除租户历史用量' AND target_id = ? AND tenant_id = ? AND actor = 'platform_key'`,
		e.tenant, e.tenant).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("durable audit rows=%d err=%v", audits, err)
	}
	// Deletion runs asynchronously (background loop); drive it directly here.
	if n, err := e.us.ProcessTenantErasures(0); err != nil || n != 1 {
		t.Fatalf("process erasure n=%d err=%v", n, err)
	}
	// A deleted tenant that still has usage history can still be erased.
	if has, _ := e.us.HasTenantData(e.tenant); !has {
		t.Fatal("tombstone must count as tenant data")
	}
	if sum := e.web(t, "admin-session", http.MethodGet, "/api/usage/summary?tenantId="+e.tenant, http.StatusOK); num(totals(t, sum, "formal")["eventCount"]) != 0 {
		t.Fatalf("erased tenant still has usage: %v", sum)
	}
	resp := postBatch(t, e, a, batch, http.StatusOK)
	if len(resp.Accepted) != 0 || len(resp.Rejected) != 2 || resp.Rejected[0].Reason != usagestore.RejectTenantErased {
		t.Fatalf("historical replay after erasure: %+v", resp)
	}
	if sum := e.web(t, "admin-session", http.MethodGet, "/api/usage/summary", http.StatusOK); num(totals(t, sum, "formal")["eventCount"]) != 0 {
		t.Fatalf("replay was counted: %v", sum)
	}
}

func TestStateSnapshotUnchangedByUsage(t *testing.T) {
	keysOf := func(m map[string]any) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	e := newUsageEnv(t, usageEnvOpts{})
	a := e.primary()
	acc := addShareAccount(t, e.store, "state-acc")
	g := e.shareGrant(t, acc, a.dev.ID)
	cfg := usageConfig(t, e, a)
	postBatch(t, e, a, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{usageEvent(t, dedupKey(t, cfg), "state-1", g.ID, time.Now().UnixMilli())}}, http.StatusOK)
	withUsage := e.web(t, "admin-session", http.MethodGet, "/api/state", http.StatusOK)

	plain := newGatewayFixture(t, nil)
	without := plain.call(t, "/api/state", nil, http.StatusOK)
	if got, want := keysOf(withUsage), keysOf(without); !slices.Equal(got, want) {
		t.Fatalf("/api/state shape changed:\n got %v\nwant %v", got, want)
	}
	raw, _ := json.Marshal(withUsage)
	for _, needle := range []string{"observedTotal", "usageSeries", "quotaHistory", "dedupKey"} {
		if strings.Contains(string(raw), needle) {
			t.Fatalf("/api/state must not carry usage data (%s)", needle)
		}
	}
}

func TestQuotaHistoryStillReturnsHourlyPointsOnChartFailure(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	if err := e.us.RecordQuotaSample(usagestore.QuotaSample{AccountID: "pool", SampledAt: time.Now().Add(-time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(e.dbPath), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("DROP TABLE quota_history"); err != nil {
		t.Fatal(err)
	}
	hist := e.web(t, "admin-session", http.MethodGet, "/api/admin/accounts/pool/quota-history", http.StatusOK)
	if len(rowsOf(t, hist, "points")) != 1 || hist["chartFailed"] != true || len(rowsOf(t, hist, "windows")) != 0 {
		t.Fatal(hist)
	}
}

func TestQuotaHistoryEndDoesNotOverflow(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	const path = "/api/admin/accounts/pool/quota-history"
	for _, q := range []string{"?from=bad", "?to=-42", "?from=100&to=100", "?from=200&to=100"} {
		e.web(t, "admin-session", http.MethodGet, path+q, http.StatusBadRequest)
	}
	if err := e.us.RecordQuotaReading(usagestore.QuotaReading{AccountID: "pool", At: time.Now().Unix(), Windows: []usagestore.QuotaWindow{{Seconds: 18000, Remaining: 50}}}); err != nil {
		t.Fatal(err)
	}
	hist := e.web(t, "admin-session", http.MethodGet, path+"?from=1&to=9223372036854775807", http.StatusOK)
	if len(rowsOf(t, hist, "windows")) != 1 {
		t.Fatalf("positive end time excluded the current reading: %v", hist)
	}
}
