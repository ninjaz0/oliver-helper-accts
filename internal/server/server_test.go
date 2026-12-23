package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/testutil/lease"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func makeTestJWT(email string, exp int64) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	b, _ := json.Marshal(map[string]any{
		"email": email,
		"exp":   exp,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "cg-acct-1",
			"chatgpt_plan_type":  "plus",
		},
	})
	return h + "." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func TestControlPlaneAndAgentFullLifecycle(t *testing.T) {
	now := time.Now().UTC()
	var rtSeq atomic.Int32
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			n := rtSeq.Add(1)
			json.NewEncoder(w).Encode(map[string]any{
				"access_token":  makeTestJWT("alice@example.com", now.Add(6*time.Hour).Unix()),
				"refresh_token": "rt-rotated-" + string(rune('0'+n)),
				"id_token":      makeTestJWT("alice@example.com", now.Add(6*time.Hour).Unix()),
				"expires_in":    21600,
			})
		case "/backend-api/wham/usage":
			json.NewEncoder(w).Encode(map[string]any{
				"rate_limit": map[string]any{
					"allowed":       true,
					"limit_reached": false,
					"primary_window": map[string]any{
						"used_percent":         18.0,
						"limit_window_seconds": 18000,
						"reset_at":             now.Add(4 * time.Hour).Unix(),
					},
				},
			})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer fakeOAuth.Close()

	key := make([]byte, 32)
	rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "srv.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	oa := oauth.NewClient()
	oa.AuthBaseURL = fakeOAuth.URL
	oa.ChatGPTBaseURL = fakeOAuth.URL
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())

	adminKey := "super-secret-admin-key-1234567890"
	srv := New(st, oa, coord, h, Config{AdminKey: adminKey})

	// Start Control Plane HTTP server
	webTS := httptest.NewServer(srv.Handler())
	defer webTS.Close()

	// Admin client with CookieJar
	jar, _ := cookiejar.New(nil)
	adminHTTP := &http.Client{Jar: jar}
	sendJSON := func(client *http.Client, method, baseURL, path string, payload any) (int, map[string]any) {
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(method, baseURL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "/agent/") {
			req.Header.Set(buildHeader, "700")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	postJSON := func(client *http.Client, baseURL, path string, payload any) (int, map[string]any) {
		return sendJSON(client, http.MethodPost, baseURL, path, payload)
	}

	// 1. Admin login
	code, resp := postJSON(adminHTTP, webTS.URL, "/api/auth/login", map[string]string{"key": adminKey})
	if code != 200 || resp["role"] != "platform" {
		t.Fatalf("admin login failed: code=%d resp=%+v", code, resp)
	}

	// 2. Import account via auth.json with forceRefresh=true
	authJSON := `{"auth_mode":"chatgpt","tokens":{"access_token":"` + makeTestJWT("alice@example.com", now.Add(2*time.Hour).Unix()) + `","refresh_token":"rt-initial","id_token":"` + makeTestJWT("alice@example.com", now.Add(2*time.Hour).Unix()) + `","account_id":"cg-acct-1"}}`
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/accounts/import", map[string]any{
		"label":        "主力账号",
		"forceRefresh": true,
		"payload":      authJSON,
	})
	if code != 200 {
		t.Fatalf("import failed: code=%d resp=%+v", code, resp)
	}
	imported := resp["imported"].([]any)
	accID := imported[0].(map[string]any)["accountId"].(string)

	// Check usage endpoint
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/accounts/"+accID+"/check-usage", map[string]any{})
	if code != 200 {
		t.Fatalf("check-usage failed: code=%d resp=%+v", code, resp)
	}

	// 3. Create tenant
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/tenants", map[string]any{
		"name": "客户A", "username": "customer-a", "password": "customer-a-pass",
		"planName": "Team", "maxDevices": 5, "maxSharedGrants": 5, "maxLeases": 2,
	})
	if code != 200 {
		t.Fatalf("create tenant failed: code=%d resp=%+v", code, resp)
	}
	if _, leaked := resp["key"]; leaked {
		t.Fatalf("create tenant must not return a tenant key: %+v", resp)
	}
	tenantID := resp["id"].(string)

	// 4. Sign a computer in
	code, resp = postJSON(http.DefaultClient, webTS.URL, "/agent/v1/login", map[string]any{
		"username": "customer-a", "password": "customer-a-pass", "name": "Mac-Dev", "os": "darwin", "arch": "arm64", "hostname": "mbp.local",
		"appInfo": map[string]any{"codexCliVersion": "0.166.0", "desktopAppName": "ChatGPT", "desktopAppVersion": "26.1212.42035"},
	})
	if code != 200 || resp["tenantId"] != tenantID {
		t.Fatalf("agent login failed: code=%d resp=%+v", code, resp)
	}
	devID := resp["deviceId"].(string)
	agentHTTP := &http.Client{Transport: bearer{resp["token"].(string), http.DefaultTransport}}

	// 5. Connect its stream
	c := openStream(t, webTS.URL, agentHTTP)

	// 6. Grant Mode A share -> the computer that takes it gets a placeholder RT
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/grants", map[string]any{
		"accountId": accID, "deviceId": devID, "kind": "share", "minutes": 60,
	})
	if code != 200 || resp["pushed"] == true {
		t.Fatalf("grant share failed: code=%d resp=%+v", code, resp)
	}
	shareGrantID := resp["id"].(string)
	pushA := c.host(shareGrantID, 0)
	if pushA["mode"] != "share" || pushA["refreshToken"] != vault.PlaceholderRefreshToken {
		t.Fatal("Mode A push invalid")
	}
	c.send(hub.AgentMessage{Type: "ack", GrantID: shareGrantID, AccountID: accID, DeviceSeq: int64(pushA["deviceSeq"].(float64)), Generation: int64(pushA["generation"].(float64)), OK: true})
	// The release comes in on another connection. An answer that is late then
	// is refused, and the next request would read that.
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if g, err := st.GetActiveGrantForDevice(devID); err != nil || g == nil || time.Now().After(until) {
			t.Fatalf("the computer's answer did not count: %+v %v", g, err)
		} else if g.LastAckGeneration > 0 {
			break
		}
	}

	// Release Mode A -> verify real-time wipe!
	code, _ = postJSON(adminHTTP, webTS.URL, "/api/grants/"+shareGrantID+"/release", map[string]any{})
	if code != 200 {
		t.Fatalf("release share failed: code=%d", code)
	}
	c.read("wipe")

	// Mode A accounts never accept leases; switch the now-idle account to Mode B first.
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/grants", map[string]any{
		"accountId": accID, "deviceId": devID, "kind": "lease", "minutes": 60,
	})
	if code != http.StatusConflict {
		t.Fatalf("expected lease on Mode A account rejected, got code=%d resp=%+v", code, resp)
	}
	code, resp = sendJSON(adminHTTP, http.MethodPatch, webTS.URL, "/api/accounts/"+accID, map[string]any{
		"label": "主力账号", "dispatchMode": "lease", "maxShared": 1,
	})
	if code != 200 {
		t.Fatalf("switch account to Mode B failed: code=%d resp=%+v", code, resp)
	}

	// 7. Renting delivers the AT with a placeholder RT, and releasing frees the account at once.
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/grants", map[string]any{
		"accountId": accID, "deviceId": devID, "kind": "lease", "minutes": 60,
	})
	if code != 200 {
		t.Fatalf("rental failed: code=%d resp=%+v", code, resp)
	}
	rental := resp["id"].(string)
	if push := c.host(rental, 0); push["mode"] != "share" || push["refreshToken"] != vault.PlaceholderRefreshToken {
		t.Fatal("rental push invalid")
	}
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/grants/"+rental+"/release", map[string]any{})
	if code != 200 || resp["status"] != "revoked" {
		t.Fatalf("release rental failed: code=%d resp=%+v", code, resp)
	}
	if wipe := c.read("wipe"); wipe["grantId"] != rental {
		t.Fatal("wrong wipe")
	}
	if acc, err := st.GetAccount(accID); err != nil || acc.Mode != store.ModeIdle {
		t.Fatalf("account not free: %+v %v", acc, err)
	}

	// 8. A lease of an older server still rotates on its device and returns in two phases.
	g := lease.Issue(t, st, coord, accID, devID, 60)
	acc, _, _ := st.GetAccountTokens(accID)
	pushB := c.host(g.ID, acc.Generation)
	if pushB["mode"] != "lease" || pushB["refreshToken"] == vault.PlaceholderRefreshToken || pushB["refreshToken"] == nil {
		t.Fatal("Mode B push invalid")
	}

	// Simulate Codex rotating RT on leased machine -> Agent uploads gen+1
	upload := hub.AgentMessage{
		Type: "rt_upload", GrantID: g.ID, AccountID: accID, Generation: acc.Generation + 1,
		AccessToken: makeTestJWT("alice@example.com", now.Add(8*time.Hour).Unix()), RefreshToken: "rt-device-rotated-1", ChatGPTAccountID: "cg-acct-1",
	}
	if ack := c.request(upload, "upload_ack"); ack["ok"] != true || ack["generation"] != float64(upload.Generation) || ack["grantId"] != g.ID {
		t.Fatalf("expected upload_ack: %v", ack)
	}

	// Admin initiates graceful lease return -> device receives lease_return -> hands in the latest RT
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/grants/"+g.ID+"/release", map[string]any{"force": false})
	if code != 200 || resp["status"] != "returning" {
		t.Fatalf("graceful release lease failed: code=%d resp=%+v", code, resp)
	}
	c.read("lease_return")
	upload.Generation, upload.RefreshToken = upload.Generation+1, "rt-final-return"
	if code, resp = postJSON(agentHTTP, webTS.URL, "/agent/v1/lease/return/upload", upload); code != 200 {
		t.Fatal(code, resp)
	}
	if code, resp = postJSON(agentHTTP, webTS.URL, "/agent/v1/lease/return/confirm", hub.AgentMessage{GrantID: g.ID, AccountID: accID, Generation: upload.Generation, Wiped: true}); code != 200 {
		t.Fatal(code, resp)
	}
	acc, tok, err := st.GetAccountTokens(accID)
	if err != nil || acc.Mode != store.ModeIdle || acc.RefreshOwner != store.RefreshOwnerServer || tok.RefreshToken != "rt-final-return" {
		t.Fatalf("lease return did not restore server ownership: mode=%s owner=%s %v", acc.Mode, acc.RefreshOwner, err)
	}
}

// bearer signs the requests of a computer.
type bearer struct {
	token string
	http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if r.Header.Get("Authorization") == "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.RoundTripper.RoundTrip(r)
}

type gatewayFixture struct {
	*Server
	agent  *httptest.Server
	client *http.Client
	device store.Device
	dbPath string
}

func newGatewayFixture(t *testing.T, upstream http.HandlerFunc) *gatewayFixture {
	t.Helper()
	stKey, _ := vault.New(make([]byte, 32))
	dbPath := filepath.Join(t.TempDir(), "gateway.db")
	st, err := store.Open(dbPath, stKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if upstream == nil {
		upstream = func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected OAuth request: %s", r.URL.Path)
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
	s := New(st, oa, c, h, Config{AdminKey: "test-admin"})
	ts := httptest.NewTLSServer(s.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		s.Shutdown()
		h.CloseAll(hub.CloseCodeServerClosing, "shutdown")
		s.Wait()
	})
	tenant, err := st.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "Gateway", MaxDevices: 3, MaxSharedGrants: 2, MaxLeases: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev, _, token, err := st.BindDevice(tenant, "test", "", "", "", store.AppInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(s.sessionHash("admin-session"), "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	f := &gatewayFixture{Server: s, agent: ts, device: dev, dbPath: dbPath}
	f.client = f.clientFor(token)
	return f
}

func (f *gatewayFixture) clientFor(token string) *http.Client {
	return &http.Client{Transport: bearer{token, f.agent.Client().Transport}}
}

func (f *gatewayFixture) call(t *testing.T, path string, in any, status int) map[string]any {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	method := http.MethodPost
	if in == nil {
		method = http.MethodGet
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	var resp *http.Response
	if strings.HasPrefix(path, "/agent/") {
		req, err = http.NewRequestWithContext(t.Context(), method, f.agent.URL+path, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err = f.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-session"})
		w := httptest.NewRecorder()
		f.Handler().ServeHTTP(w, req)
		resp = w.Result()
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status {
		t.Fatalf("%s: want %d, got %d, error=%v", path, status, resp.StatusCode, out["error"])
	}
	return out
}

func (f *gatewayFixture) lease(t *testing.T) (store.Grant, store.Account) {
	t.Helper()
	b := vault.TokenBundle{AccessToken: makeTestJWT("test@example.test", time.Now().Add(time.Hour).Unix()), RefreshToken: "initial", ChatGPTAccountID: "cg-acct-1"}
	id, _, _, err := f.store.UpsertAccount(store.AccountUpsertInput{Bundle: b, DispatchMode: store.GrantLease})
	if err != nil {
		t.Fatal(err)
	}
	b.RefreshToken = "lease"
	g, a, err := f.store.CreateLeaseGrant(id, f.device.ID, "", 10, 1, b, 0, "platform")
	if err != nil {
		t.Fatal(err)
	}
	return g, a
}

func TestReauthSameRTNeverRevoked(t *testing.T) {
	var revokes atomic.Int32
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/revoke" || r.FormValue("token") != "same" {
			t.Error("wrong revoke target")
		}
		revokes.Add(1)
		w.WriteHeader(204)
	})
	req := map[string]any{"payload": `{"access_token":"at","refresh_token":"same","account_id":"acct"}`, "maxShared": 9}
	resp := f.call(t, "/api/accounts/import", req, 200)
	id := resp["imported"].([]any)[0].(map[string]any)["accountId"].(string)
	req["reauthAccountId"], req["maxShared"] = id, 5
	f.call(t, "/api/accounts/import", req, 200)
	f.revokeWG.Wait()
	if revokes.Load() != 0 {
		t.Fatal("same RT was revoked")
	}
	if a, _ := f.store.GetAccount(id); a.MaxShared != 5 {
		t.Fatal("maxShared=5 ignored")
	}
	req["payload"] = `{"access_token":"updated","refresh_token":"changed","account_id":"acct"}`
	f.call(t, "/api/accounts/import", req, 200)
	f.revokeWG.Wait()
	if revokes.Load() != 1 {
		t.Fatal("previous RT not revoked")
	}
}

// The label and proxy in an imported file describe a new account. They must
// not replace what an existing one has by now, unless the operator says so.
func TestReauthKeepsLabelAndProxyOfTheAccount(t *testing.T) {
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	const path = "/api/accounts/import"
	file := `{"access_token":"at","refresh_token":"rt","account_id":"acct","label":"from file","proxy_url":"http://file.test:1"}`
	id := f.call(t, path, map[string]any{"payload": file}, 200)["imported"].([]any)[0].(map[string]any)["accountId"].(string)
	want := func(step, label, proxy string) {
		t.Helper()
		if a, err := f.store.GetAccount(id); err != nil || a.Label != label || a.ProxyURL != proxy {
			t.Fatalf("%s: label=%q proxy=%q err=%v", step, a.Label, a.ProxyURL, err)
		}
	}
	want("new account", "from file", "http://file.test:1")
	if err := f.store.UpdateAccountMeta(id, "colleague", "http://colleague.test:2", 5, nil, "platform"); err != nil {
		t.Fatal(err)
	}
	f.call(t, path, map[string]any{"payload": file, "reauthAccountId": id}, 200)
	want("nothing entered", "colleague", "http://colleague.test:2")
	f.call(t, path, map[string]any{"payload": file, "reauthAccountId": id, "label": "operator", "proxyUrl": "http://operator.test:3"}, 200)
	want("both entered", "operator", "http://operator.test:3")
	if err := f.store.UpdateAccountMeta(id, "colleague", "", 5, nil, "platform"); err != nil {
		t.Fatal(err)
	}
	f.call(t, path, map[string]any{"payload": file, "reauthAccountId": id}, 200)
	want("no proxy", "colleague", "")
	f.revokeWG.Wait()
}

func TestImportBatchAndInvalidGrant(t *testing.T) {
	var calls atomic.Int32
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		rt := r.FormValue("refresh_token")
		if rt == "bad" {
			http.Error(w, "access_token=never-display", 503)
			return
		}
		fmt.Fprintf(w, `{"access_token":"access","refresh_token":"%s-rotated"}`, rt)
	})
	path := "/api/accounts/import"
	f.call(t, path, map[string]any{"payload": `{"refresh_token":"x"}`, "proxyUrl": "ftp://bad", "forceRefresh": true}, 400)
	resp := f.call(t, path, map[string]any{"payload": `{"accounts":[{"refresh_token":"a"},{"refresh_token":"bad"},{"unknown":true},{"refresh_token":"b"},{"refresh_token":"a"}]}`, "forceRefresh": true}, 200)
	imported := resp["imported"].([]any)
	if resp["ok"] != false || len(imported) != 2 || len(resp["failed"].([]any)) != 3 || calls.Load() != 3 || strings.Contains(fmt.Sprint(resp), "never-display") {
		t.Fatalf("bad batch result: %v calls=%d", resp, calls.Load())
	}
	for idx, rt := range []string{"a-rotated", "b-rotated"} {
		id := imported[idx].(map[string]any)["accountId"].(string)
		_, b, err := f.store.GetAccountTokens(id)
		if err != nil || b.RefreshToken != rt {
			t.Fatal("batch lost a rotated token")
		}
		f.call(t, "/api/grants", map[string]any{"accountId": id, "deviceId": f.device.ID, "kind": "unknown", "minutes": 5}, 400)
	}
	f.call(t, path, map[string]any{"payload": `{"refresh_token":"a-rotated"}`, "forceRefresh": true}, 409)
	if calls.Load() != 3 {
		t.Fatal("invalid grant or duplicate forced import called OAuth")
	}
}

func TestAgentTwoPhaseHTTPAndGrantBinding(t *testing.T) {
	f := newGatewayFixture(t, nil)
	g, a := f.lease(t)
	if err := f.store.RecordGrantAck(g.ID, g.DeviceID, a.Generation); err != nil {
		t.Fatal(err)
	}
	path := "/agent/v1/lease/return"
	req := map[string]any{"grantId": g.ID, "accountId": a.ID, "generation": a.Generation + 1}
	f.call(t, path+"/upload", map[string]any{}, 400)
	req["wiped"] = true
	f.call(t, path+"/confirm", req, 409)
	req["accessToken"], req["refreshToken"] = makeTestJWT("test@example.test", time.Now().Add(time.Hour).Unix()), "latest"
	if resp := f.call(t, path+"/upload", req, 200); resp["generation"] != float64(a.Generation+1) {
		t.Fatal("wrong generation")
	}
	delete(req, "accessToken")
	delete(req, "refreshToken")
	req["wiped"] = false
	f.call(t, path+"/confirm", req, 409)
	if acc, b, err := f.store.GetAccountTokens(a.ID); err != nil || acc.RefreshOwner != a.RefreshOwner || b.RefreshToken != "latest" {
		t.Fatalf("unsafe return: %v", err)
	}
	req["wiped"] = true
	f.call(t, path+"/confirm", req, 200)
	cur, _ := f.store.GetAccount(a.ID)
	if cur.RefreshOwner != store.RefreshOwnerServer {
		t.Fatal("ownership not returned")
	}
	// Reuse the returned account for Mode A: switch dispatch mode now that no grant is open.
	if err := f.store.UpdateAccountMetaWithMode(a.ID, cur.Label, cur.ProxyURL, store.GrantShare, 5, nil, "platform"); err != nil {
		t.Fatal(err)
	}
	share, _, err := f.store.CreateShareGrant(a.ID, g.DeviceID, "", 5, "platform")
	if err != nil {
		t.Fatal(err)
	}
	req["grantId"], req["accountId"] = share.ID, "different"
	f.call(t, path+"/confirm", req, 409)
	req["accountId"] = a.ID
	f.call(t, path+"/confirm", req, 200)
	if active, err := f.store.GetActiveGrantForDevice(g.DeviceID); active != nil || err != nil {
		t.Fatalf("share not released: %v", err)
	}
}

func TestWSUploadRepliesAndReliableRevocation(t *testing.T) {
	f := newGatewayFixture(t, nil)
	g, a := f.lease(t)
	c := dialV2(t, f)
	c.host(g.ID, a.Generation)
	msg := hub.AgentMessage{Type: "rt_upload", GrantID: "stale", AccountID: a.ID, Generation: a.Generation + 1, AccessToken: makeTestJWT("test@example.test", time.Now().Add(time.Hour).Unix()), RefreshToken: "final"}
	c.request(msg, "error")
	msg.GrantID, msg.AccountID = g.ID, "stale"
	if ack := c.request(msg, "upload_ack"); ack["ok"] != false || ack["error"] == "" || ack["generation"] != float64(msg.Generation) {
		t.Fatalf("missing negative ACK: %v", ack)
	}
	msg.AccountID = a.ID
	if ack := c.request(msg, "upload_ack"); ack["ok"] != true || ack["accountId"] != a.ID {
		t.Fatalf("upload_ack: %v", ack)
	}
	f.call(t, "/api/devices/"+g.DeviceID+"/revoke", map[string]any{}, 200)
	c.read("revoked")
	if _, _, err := c.conn.Read(c.ctx); websocket.CloseStatus(err) != hub.CloseCodeDeviceRevoked {
		t.Fatalf("revoked close: %v", err)
	}
}

func TestStreamReplacementAndShutdown(t *testing.T) {
	f := newGatewayFixture(t, nil)
	first, next := dialV2(t, f), dialV2(t, f)
	if _, _, err := first.conn.Read(first.ctx); websocket.CloseStatus(err) != hub.CloseCodeReplaced {
		t.Fatalf("replaced close: %v", err)
	}
	f.Shutdown()
	f.hub.CloseAll(hub.CloseCodeServerClosing, "shutdown")
	if _, _, err := next.conn.Read(next.ctx); websocket.CloseStatus(err) != hub.CloseCodeServerClosing {
		t.Fatalf("shutdown close: %v", err)
	}
	f.Wait()
}

func TestSecureCookieAndTrustedProxy(t *testing.T) {
	f := newGatewayFixture(t, nil)
	for _, test := range []struct{ tls, trust, secure bool }{{false, false, false}, {true, false, true}, {false, true, true}} {
		f.trustProxy = test.trust
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"key":"test-admin"}`))
		req.Header.Set("X-Forwarded-Proto", "https")
		if test.tls {
			req.TLS = &tls.ConnectionState{}
		}
		w := httptest.NewRecorder()
		f.Handler().ServeHTTP(w, req)
		if w.Code != 200 || w.Result().Cookies()[0].Secure != test.secure || (w.Header().Get("Strict-Transport-Security") != "") != test.secure {
			t.Fatalf("bad secure headers: %+v", test)
		}
	}
}

func TestTransientAgentLookupIsNotRevocation(t *testing.T) {
	f := newGatewayFixture(t, nil)
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.call(t, "/agent/v1/state", nil, 500)
	if _, err := f.store.LookupActiveDeviceByTokenHash(f.device.TokenHash); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unexpected lookup error %v", err)
	}
}

func TestForcedImportCannotConsumeLeasedRT(t *testing.T) {
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/revoke" || r.FormValue("token") != "lease" {
			t.Error("attempted to consume a leased token")
		}
		w.WriteHeader(204)
	})
	g, a := f.lease(t)
	for _, force := range []bool{false, true} {
		f.call(t, "/api/accounts/import", map[string]any{
			"reauthAccountId": a.ID, "forceRefresh": force,
			"payload": `{"access_token":"at","account_id":"cg-acct-1","refresh_token":"lease"}`,
		}, 409)
	}
	if active, err := f.store.GetActiveGrantForDevice(g.DeviceID); err != nil || active == nil || active.ID != g.ID {
		t.Fatal("active lease was revoked")
	}
	queue := make(chan hub.ServerMessage, 1)
	f.hub.Activate(g.DeviceID, f.hub.Register(g.DeviceID, queue, nil, func() {}), hub.ServerMessage{Type: "activated", GrantID: g.ID, DeviceSeq: g.DeviceSeq})
	<-queue
	f.call(t, "/api/accounts/import", map[string]any{
		"reauthAccountId": a.ID, "payload": `{"access_token":"at","account_id":"cg-acct-1","refresh_token":"new-login"}`,
	}, 200)
	select {
	case msg := <-queue:
		if msg.Type != "wipe" || msg.GrantID != g.ID || msg.AccountID != a.ID {
			t.Fatal("unscoped wipe")
		}
	default:
		t.Fatal("missing wipe")
	}
}

// A computer asks here only to let go of its account.
func TestAgentPauseEndpoint(t *testing.T) {
	const path = "/agent/v1/grants/switch"
	f := newGatewayFixture(t, nil)
	g, _, err := f.store.CreateShareGrant(addShareAccount(t, f.store, "a"), f.device.ID, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
	dialV2(t, f).host(g.ID, 0)
	f.call(t, path, map[string]any{"grantId": g.ID}, 403)
	f.call(t, path, map[string]any{}, 400)
	f.call(t, path, map[string]any{"grantIDWrong": g.ID}, 400)
	if !f.hub.IsOnline(f.device.ID) {
		t.Fatal("paused by a mistake")
	}
	if out := f.call(t, path, map[string]any{"grantId": ""}, 200); out["activeGrantId"] != "" || f.hub.IsOnline(f.device.ID) {
		t.Fatal(out)
	}
	if grants, _ := f.call(t, "/agent/v1/state", nil, 200)["grants"].([]any); len(grants) != 1 {
		t.Fatalf("expected the grant to stay open, got %v", grants)
	}
}

func TestBearerPasswordLoginStreamAndLogoutOnMainHandler(t *testing.T) {
	f := newGatewayFixture(t, nil)
	_, err := f.store.CreateTenant(store.TenantInput{
		Name: "NevasTeam", Username: "alice", Password: "password-12345",
		MaxDevices: 2, MaxSharedGrants: 3, MaxLeases: 1,
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}

	mainTS := httptest.NewServer(f.Handler())
	defer mainTS.Close()

	// 1. POST /agent/v1/login on primary HTTPS handler returns a Bearer device token.
	res, err := postClientLogin(mainTS.URL, strings.NewReader(`{"username":"alice","password":"password-12345","name":"Alice-Mac"}`))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("agent login failed: err=%v status=%v", err, res)
	}
	var loginOut struct {
		DeviceID   string `json:"deviceId"`
		TenantName string `json:"tenantName"`
		Token      string `json:"token"`
	}
	_ = json.NewDecoder(res.Body).Decode(&loginOut)
	res.Body.Close()
	if loginOut.DeviceID == "" || loginOut.Token == "" || loginOut.TenantName != "NevasTeam" {
		t.Fatalf("unexpected login response: %+v", loginOut)
	}

	// 2. Bearer auth works on GET /agent/v1/state and WebSocket GET /agent/v2/stream.
	req, _ := http.NewRequest(http.MethodGet, mainTS.URL+"/agent/v1/state", nil)
	req.Header.Set("Authorization", "Bearer "+loginOut.Token)
	stRes, err := http.DefaultClient.Do(req)
	if err != nil || stRes.StatusCode != 200 {
		t.Fatalf("bearer state failed: err=%v status=%v", err, stRes)
	}
	stRes.Body.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, mainTS.URL+"/agent/v2/stream", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + loginOut.Token}, buildHeader: {"700"}},
	})
	if err != nil {
		t.Fatalf("bearer ws dial failed: %v", err)
	}
	defer conn.CloseNow()
	var welcome hub.ServerMessage
	if err := wsjson.Read(ctx, conn, &welcome); err != nil || welcome.Type != "welcome" || welcome.DeviceID != loginOut.DeviceID {
		t.Fatalf("unexpected welcome: %+v err=%v", welcome, err)
	}

	// 3. POST /agent/v1/logout revokes the device token and closes the stream.
	loReq, _ := http.NewRequest(http.MethodPost, mainTS.URL+"/agent/v1/logout", nil)
	loReq.Header.Set("Authorization", "Bearer "+loginOut.Token)
	loRes, err := http.DefaultClient.Do(loReq)
	if err != nil || loRes.StatusCode != 200 {
		t.Fatalf("bearer logout failed: err=%v status=%v", err, loRes)
	}
	loRes.Body.Close()
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != hub.CloseCodeDeviceRevoked {
		t.Fatalf("expected 4001 close after logout, got %v", err)
	}
}

func TestDispatchModeImportAndBatchUsageRefresh(t *testing.T) {
	var usageHits atomic.Int64
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backend-api/wham/usage" {
			usageHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":42,"limit_window_seconds":18000},"secondary_window":{"used_percent":17,"limit_window_seconds":604800}}}`))
			return
		}
		http.NotFound(w, r)
	})
	mainTS := httptest.NewServer(f.Handler())
	defer mainTS.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	loginRes, err := client.Post(mainTS.URL+"/api/auth/login", "application/json", strings.NewReader(`{"key":"test-admin"}`))
	if err != nil || loginRes.StatusCode != 200 {
		t.Fatalf("admin login failed: %v %v", err, loginRes)
	}
	loginRes.Body.Close()

	// Import a Mode B account via API with dispatchMode=lease.
	impBody := `{"label":"LeaseAcc","dispatchMode":"lease","forceRefresh":false,"payload":"{\"auth_mode\":\"chatgpt\",\"tokens\":{\"access_token\":\"at-lease\",\"refresh_token\":\"rt-lease-1\",\"account_id\":\"cg-lease\"}}"}`
	impRes, err := client.Post(mainTS.URL+"/api/accounts/import", "application/json", strings.NewReader(impBody))
	if err != nil || impRes.StatusCode != 200 {
		t.Fatalf("import failed: %v %v", err, impRes)
	}
	impRes.Body.Close()

	// Force a batch usage refresh (returns deterministically even if async post-import probe is also racing).
	batchRes, err := client.Post(mainTS.URL+"/api/accounts/check-usage", "application/json", strings.NewReader(`{"force":true}`))
	if err != nil || batchRes.StatusCode != 200 {
		t.Fatalf("batch check-usage failed: %v %v", err, batchRes)
	}
	var batchOut struct {
		OK      bool `json:"ok"`
		Checked int  `json:"checked"`
	}
	_ = json.NewDecoder(batchRes.Body).Decode(&batchOut)
	batchRes.Body.Close()
	if !batchOut.OK {
		t.Fatalf("expected ok batch usage refresh, got %+v", batchOut)
	}

	// Wait briefly if the background post-import probe owns the singleflight slot, then verify quota landed.
	var snap store.DashboardSnapshot
	deadline := time.Now().Add(2 * time.Second)
	for {
		stRes, err := client.Get(mainTS.URL + "/api/state")
		if err != nil || stRes.StatusCode != 200 {
			t.Fatalf("get state failed: %v %v", err, stRes)
		}
		snap = store.DashboardSnapshot{}
		_ = json.NewDecoder(stRes.Body).Decode(&snap)
		stRes.Body.Close()
		if len(snap.Accounts) == 1 && snap.Accounts[0].Quota != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for quota snapshot: %+v", snap.Accounts)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if snap.Accounts[0].DispatchMode != store.GrantLease {
		t.Fatalf("expected dispatchMode=lease in snapshot, got %+v", snap.Accounts[0])
	}
	if snap.Accounts[0].Quota.PrimaryUsedPercent != 42 || snap.Accounts[0].Quota.SecondaryUsedPercent != 17 {
		t.Fatalf("expected refreshed quota 42/17, got %+v", snap.Accounts[0].Quota)
	}

	// Non-forced batch check immediately after must skip due to 30s minAge cooldown.
	before := usageHits.Load()
	batchRes2, err := client.Post(mainTS.URL+"/api/accounts/check-usage", "application/json", strings.NewReader(`{"force":false}`))
	if err != nil || batchRes2.StatusCode != 200 {
		t.Fatalf("second batch check-usage failed: %v %v", err, batchRes2)
	}
	batchRes2.Body.Close()
	if after := usageHits.Load(); after != before {
		t.Fatalf("expected 30s cooldown to skip immediate re-check, hits went %d -> %d", before, after)
	}
}

func TestTenantLoginIsUsernamePasswordOnly(t *testing.T) {
	f := newGatewayFixture(t, nil)
	mainTS := httptest.NewServer(f.Handler())
	defer mainTS.Close()

	send := func(client *http.Client, method, path string, payload any) (int, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(method, mainTS.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	newClient := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar}
	}

	admin := newClient()
	if code, resp := send(admin, http.MethodPost, "/api/auth/login", map[string]string{"key": "test-admin"}); code != 200 || resp["role"] != "platform" {
		t.Fatalf("admin key login failed: code=%d resp=%+v", code, resp)
	}

	// Username and password are both mandatory when creating a tenant.
	for _, body := range []map[string]any{
		{"name": "NoUser", "password": "password-123456"},
		{"name": "NoPass", "username": "nopass"},
		{"name": "Neither"},
	} {
		if code, resp := send(admin, http.MethodPost, "/api/tenants", body); code != http.StatusBadRequest {
			t.Fatalf("create tenant %v expected 400, got %d %+v", body, code, resp)
		}
	}
	code, resp := send(admin, http.MethodPost, "/api/tenants", map[string]any{
		"name": "PwTenant", "username": "pw-user", "password": "first-pass-1", "maxDevices": 2,
	})
	if code != 200 {
		t.Fatalf("create tenant failed: %d %+v", code, resp)
	}
	if _, leaked := resp["key"]; leaked {
		t.Fatalf("create tenant must not return a key: %+v", resp)
	}
	tenantID, _ := resp["id"].(string)
	if tenantID == "" {
		t.Fatalf("create tenant must return id: %+v", resp)
	}

	// The rotate-key endpoint is gone.
	if code, _ := send(admin, http.MethodPost, "/api/tenants/"+tenantID+"/rotate-key", map[string]any{}); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		t.Fatalf("rotate-key must be unavailable, got %d", code)
	}

	const legacyKey = "accts_t_legacy-tenant-key"
	for _, key := range []string{legacyKey, store.HashSHA256(legacyKey)} {
		if code, resp := send(newClient(), http.MethodPost, "/api/auth/login", map[string]string{"key": key}); code != http.StatusUnauthorized {
			t.Fatalf("tenant key %q must not log in, got %d %+v", key, code, resp)
		}
	}

	// Username + password logs in as the tenant.
	tenant := newClient()
	code, resp = send(tenant, http.MethodPost, "/api/auth/login", map[string]string{"username": "pw-user", "password": "first-pass-1"})
	if code != 200 || resp["role"] != "tenant" || resp["tenantId"] != tenantID {
		t.Fatalf("tenant login failed: %d %+v", code, resp)
	}
	if code, _ := send(tenant, http.MethodGet, "/api/state", nil); code != 200 {
		t.Fatalf("tenant session should work, got %d", code)
	}

	// Changing the password revokes the old browser session and the old password.
	if code, resp := send(admin, http.MethodPatch, "/api/tenants/"+tenantID, map[string]any{
		"name": "PwTenant", "password": "second-pass-2", "status": "active", "maxDevices": 2,
	}); code != 200 {
		t.Fatalf("password change failed: %d %+v", code, resp)
	}
	if code, _ := send(tenant, http.MethodGet, "/api/state", nil); code != http.StatusUnauthorized {
		t.Fatalf("old tenant session must be revoked after password change, got %d", code)
	}
	if code, _ := send(newClient(), http.MethodPost, "/api/auth/login", map[string]string{"username": "pw-user", "password": "first-pass-1"}); code != http.StatusUnauthorized {
		t.Fatalf("old password must be rejected, got %d", code)
	}
	if code, resp := send(newClient(), http.MethodPost, "/api/auth/login", map[string]string{"username": "pw-user", "password": "second-pass-2"}); code != 200 || resp["role"] != "tenant" {
		t.Fatalf("new password login failed: %d %+v", code, resp)
	}
}

func TestTenantPoolExpiryHTTPLifecycle(t *testing.T) {
	f := newGatewayFixture(t, nil)
	tenantID := f.device.TenantID
	if err := f.store.CreateSession(f.sessionHash("tenant-session"), "tenant", tenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	do := func(cookie, method, path string, in any, status int) map[string]any {
		t.Helper()
		var body []byte
		if in != nil {
			body, _ = json.Marshal(in)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
		w := httptest.NewRecorder()
		f.Handler().ServeHTTP(w, req)
		var out map[string]any
		_ = json.NewDecoder(w.Body).Decode(&out)
		if w.Code != status {
			t.Fatalf("%s %s: want %d, got %d %+v", method, path, status, w.Code, out)
		}
		return out
	}
	const admin, tenant = "admin-session", "tenant-session"
	first := func(m map[string]any, key string) map[string]any {
		t.Helper()
		list, _ := m[key].([]any)
		if len(list) == 0 {
			t.Fatalf("%s is empty: %+v", key, m[key])
		}
		return list[0].(map[string]any)
	}

	pooled, _, _, err := f.store.UpsertAccount(store.AccountUpsertInput{
		Label: "Pooled", ChatGPTAccountID: "cg-pooled", ChatGPTUserID: "u-pooled", ATExpiresAt: time.Now().Add(time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: "at-pooled", RefreshToken: "rt-pooled", ChatGPTAccountID: "cg-pooled"},
	})
	if err != nil {
		t.Fatal(err)
	}
	outside, _, _, err := f.store.UpsertAccount(store.AccountUpsertInput{
		Label: "Outside", ChatGPTAccountID: "cg-outside", ChatGPTUserID: "u-outside",
		Bundle: vault.TokenBundle{AccessToken: "at-outside", RefreshToken: "rt-outside", ChatGPTAccountID: "cg-outside"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Without any pool the tenant still has a working portal session.
	st := do(tenant, http.MethodGet, "/api/state", nil, 200)
	if pools := first(st, "tenants")["pools"].([]any); len(pools) != 0 || len(st["accounts"].([]any)) != 0 {
		t.Fatalf("tenant without pools: %+v", st)
	}
	poolID := do(admin, http.MethodPost, "/api/pools", map[string]any{"name": "Plus", "accountIds": []string{pooled}}, 200)["id"].(string)
	until := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	patchPools := func(pools []map[string]any) {
		t.Helper()
		do(admin, http.MethodPatch, "/api/tenants/"+tenantID, map[string]any{
			"name": "Gateway", "status": "active", "maxDevices": 3, "pools": pools,
		}, 200)
	}
	do(admin, http.MethodPatch, "/api/tenants/"+tenantID, map[string]any{"name": "Gateway", "maxDevices": 3, "poolIds": []string{poolID}}, 400)
	patchPools([]map[string]any{{"poolId": poolID, "expiresAt": until.Format(time.RFC3339)}})

	st = do(tenant, http.MethodGet, "/api/state", nil, 200)
	acc := first(st, "accounts")
	if acc["atExpiresAt"] != "" || acc["availableUntil"] != until.Format(time.RFC3339) {
		t.Fatalf("tenant view must hide the AT clock and show pool availability: %+v", acc)
	}
	tp := first(first(st, "tenants"), "pools")
	if tp["poolName"] != "Plus" || tp["expired"] != false || tp["expiresAt"] != until.Format(time.RFC3339) || first(st, "tenants")["expiresAt"] != nil {
		t.Fatalf("tenant pool binding: %+v", tp)
	}
	// Accounts sort by creation second, so look this one up by id.
	platform := do(admin, http.MethodGet, "/api/state", nil, 200)["accounts"].([]any)
	i := slices.IndexFunc(platform, func(a any) bool { return a.(map[string]any)["id"] == pooled })
	if i < 0 || platform[i].(map[string]any)["atExpiresAt"] == "" {
		t.Fatalf("platform view keeps the AT clock: %+v", platform)
	}

	c := dialV2(t, f)
	g := do(tenant, http.MethodPost, "/api/grants", map[string]any{
		"accountId": pooled, "deviceId": f.device.ID, "kind": "share", "followPoolExpiry": true,
	}, 200)
	if g["endsAt"] != until.Format(time.RFC3339) || g["followPoolExpiry"] != true {
		t.Fatalf("follow grant response: %+v", g)
	}
	grantID := g["id"].(string)
	if push := c.host(grantID, 0); push["endsAt"] != until.Format(time.RFC3339) {
		t.Fatalf("initial push ends %v", push["endsAt"])
	}
	// A platform cross-pool grant cannot follow a pool; a custom duration works.
	do(admin, http.MethodPost, "/api/grants", map[string]any{"accountId": outside, "deviceId": f.device.ID, "kind": "share", "followPoolExpiry": true}, 400)
	do(tenant, http.MethodPost, "/api/grants", map[string]any{"accountId": outside, "deviceId": f.device.ID, "kind": "share", "minutes": 30}, 403)

	// The device hears of the renewal at once, and gets the new end time.
	renewed := until.Add(30 * 24 * time.Hour)
	patchPools([]map[string]any{{"poolId": poolID, "expiresAt": renewed.Format(time.RFC3339)}})
	c.read("grants_updated")
	if push := c.host(grantID, 0); push["endsAt"] != renewed.Format(time.RFC3339) {
		t.Fatalf("renewal push ends %v", push["endsAt"])
	}
	grant := first(do(tenant, http.MethodGet, "/api/state", nil, 200), "grants")
	if grant["endsAt"] != renewed.Format(time.RFC3339) || grant["followPoolExpiry"] != true || grant["viaPool"] != true {
		t.Fatalf("renewed grant snapshot: %+v", grant)
	}

	// Unbinding the pool reclaims the grant at once, but the tenant keeps its session.
	preview := do(admin, http.MethodGet, "/api/tenants/"+tenantID+"/pools/"+poolID+"/unbind-preview", nil, 200)
	do(admin, http.MethodPatch, "/api/tenants/"+tenantID, map[string]any{
		"name": "Gateway", "status": "active", "maxDevices": 3, "pools": []any{},
		"unbindDigests": map[string]any{poolID: preview["impactDigest"]},
	}, 200)
	if wipe := c.read("wipe"); wipe["grantId"] != grantID {
		t.Fatalf("reclaim wipe: %v", wipe)
	}
	st = do(tenant, http.MethodGet, "/api/state", nil, 200)
	if len(st["grants"].([]any)) != 0 || len(st["accounts"].([]any)) != 0 || len(st["devices"].([]any)) != 1 {
		t.Fatalf("after unbinding: grants=%v accounts=%v devices=%v", st["grants"], st["accounts"], st["devices"])
	}
	do(tenant, http.MethodPost, "/api/grants", map[string]any{"accountId": pooled, "deviceId": f.device.ID, "kind": "share", "followPoolExpiry": true}, 403)
}

func TestAgentStateProfileAndRealtimeTenantUpdate(t *testing.T) {
	f := newGatewayFixture(t, nil)
	tenantID, err := f.store.CreateTenant(store.TenantInput{
		Name: "zstu", Username: "oliver", Password: "password-12345",
		MaxDevices: 3, MaxSharedGrants: 3, MaxLeases: 1,
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}

	mainTS := httptest.NewServer(f.Handler())
	defer mainTS.Close()

	// Password device login returns canonical profile fields.
	res, err := postClientLogin(mainTS.URL, strings.NewReader(`{"username":"Oliver","password":"password-12345","name":"Oliver-MBP"}`))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("agent login failed: err=%v status=%v", err, res)
	}
	var loginOut struct {
		DeviceID   string `json:"deviceId"`
		TenantName string `json:"tenantName"`
		Username   string `json:"username"`
		Name       string `json:"name"`
		Token      string `json:"token"`
	}
	_ = json.NewDecoder(res.Body).Decode(&loginOut)
	res.Body.Close()
	if loginOut.DeviceID == "" || loginOut.Token == "" || loginOut.TenantName != "zstu" || loginOut.Username != "oliver" || loginOut.Name != "Oliver-MBP" {
		t.Fatalf("unexpected login response: %+v", loginOut)
	}

	getState := func() map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, mainTS.URL+"/agent/v1/state", nil)
		req.Header.Set("Authorization", "Bearer "+loginOut.Token)
		r, err := http.DefaultClient.Do(req)
		if err != nil || r.StatusCode != 200 {
			t.Fatalf("GET /agent/v1/state failed: err=%v status=%v", err, r)
		}
		defer r.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	st := getState()
	if st["tenantName"] != "zstu" || st["username"] != "oliver" || st["name"] != "Oliver-MBP" || st["deviceId"] != loginOut.DeviceID {
		t.Fatalf("initial /agent/v1/state profile mismatch: %+v", st)
	}

	g, _, err := f.store.CreateShareGrant(addShareAccount(t, f.store, "a"), loginOut.DeviceID, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
	c := openStream(t, mainTS.URL, &http.Client{Transport: bearer{loginOut.Token, http.DefaultTransport}})
	c.host(g.ID, 0)

	// Admin updates tenant name & username on a pool_free tenant -> hosting device gets grants_updated immediately.
	patchBody := `{"name":"Oliver","username":"oliver2","status":"active","maxDevices":3}`
	req := httptest.NewRequest(http.MethodPatch, "/api/tenants/"+tenantID, strings.NewReader(patchBody))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-session"})
	w := httptest.NewRecorder()
	f.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("PATCH /api/tenants/%s failed: %d %s", tenantID, w.Code, w.Body.String())
	}

	c.read("grants_updated")

	st = getState()
	if st["tenantName"] != "Oliver" || st["username"] != "oliver2" || st["name"] != "Oliver-MBP" {
		t.Fatalf("updated /agent/v1/state profile mismatch: %+v", st)
	}
}

func postClientLogin(server string, body *strings.Reader) (*http.Response, error) {
	req, err := http.NewRequest("POST", server+"/agent/v1/login", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(buildHeader, "700")
	return http.DefaultClient.Do(req)
}
