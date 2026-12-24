package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const fakeProfile = "example@example.test----test-only-@%&<pass>----JBSWY3DPEHPK3PXP"

func exclusiveRequest(t *testing.T, f *gatewayFixture, method, path, cookie string, body any, want int) map[string]any {
	t.Helper()
	buf, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "https://portal.example.test"+path, bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	w := httptest.NewRecorder()
	f.Handler().ServeHTTP(w, req)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s expected %d got %d %v %v", path, want, w.Code, err, out["error"])
	}
	for _, s := range []string{"test-only-", "JBSWY3DPEHPK3PXP", "mock-rotation-", "mock-access-", "enc_profile", "access_token", "refresh_token", "totpSecret"} {
		if strings.Contains(w.Body.String(), s) {
			t.Fatalf("private data in %s", path)
		}
	}
	return out
}
func demoToken(email, plan, workspace string) string {
	data, _ := json.Marshal(map[string]any{"email": email, "exp": time.Now().Add(time.Hour).Unix(), "https://api.openai.com/auth": map[string]string{
		"chatgpt_account_id": workspace, "chatgpt_user_id": "user-demo", "chatgpt_plan_type": plan,
	}})
	return "mock-access-." + base64.RawURLEncoding.EncodeToString(data) + ".test"
}

func TestExclusiveAuthorizationToAssignment(t *testing.T) {
	var probes, auth atomic.Int32
	upstream := func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if bytes.Contains(raw, []byte("test-only-")) || bytes.Contains(raw, []byte("JBSWY3DPEHPK3PXP")) {
			t.Error("profile sent to OAuth upstream")
		}
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			io.WriteString(w, `{"user_code":"DEMO","device_auth_id":"device-id","interval":2}`)
		case "/api/accounts/deviceauth/token":
			io.WriteString(w, `{"authorization_code":"testcode","code_verifier":"verifier"}`)
		case "/oauth/token":
			auth.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("example@example.test", "plus", "ws-1"), "refresh_token": "mock-rotation-1", "expires_in": 3600})
		case "/backend-api/wham/usage":
			if r.Header.Get("chatgpt-account-id") != "ws-1" {
				t.Error("wrong workspace")
			}
			if probes.Add(1) == 1 {
				io.WriteString(w, `{"plan_type":"plus","rate_limit":{"allowed":true,"primary_window":{"limit_window_seconds":18000,"used_percent":0}}}`)
				return
			}
			io.WriteString(w, `{"account_id":"ws-1","plan_type":"plus","rate_limit":{"limit_reached":true,"primary_window":{"limit_window_seconds":604800,"used_percent":0},"secondary_window":{"limit_window_seconds":18000,"used_percent":100,"reset_after_seconds":120}}}`)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(500)
		}
	}
	f := newGatewayFixture(t, upstream)
	const root = "/api/admin/exclusive"
	const session = "admin-session"
	if err := f.store.CreateSession(f.sessionHash("second-admin"), "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateSession(f.sessionHash("other"), "tenant", f.device.TenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"line": fakeProfile, "validDays": 28}
	exclusiveRequest(t, f, "POST", root, "", body, 401)
	exclusiveRequest(t, f, "POST", root, "other", body, 403)
	exclusiveRequest(t, f, "POST", root, session, map[string]any{"line": fakeProfile, "validDays": 1.5}, 400)
	for _, days := range []int{-1, 0, 29} {
		if e := exclusiveRequest(t, f, "POST", root, session, map[string]any{"line": fakeProfile, "validDays": days}, 400)["error"]; !strings.Contains(fmt.Sprint(e), "1 到 28") {
			t.Fatal(days, e)
		}
	}
	exclusiveRequest(t, f, "POST", root, session, map[string]any{"line": fakeProfile, "validDays": 28, "tenantId": "x"}, 400)
	exclusiveRequest(t, f, "POST", root, session, map[string]any{"line": fakeProfile + "\n" + fakeProfile, "validDays": 28}, 400)
	id := exclusiveRequest(t, f, "POST", root, session, body, 201)["id"].(string)
	path := root + "/" + id
	exclusiveRequest(t, f, "POST", root, session, body, 409)
	exclusiveRequest(t, f, "POST", path+"/check", session, nil, 409)
	exclusiveRequest(t, f, "POST", path+"/authorize", "other", nil, 403)
	exclusiveRequest(t, f, "POST", path+"/assign", session, map[string]string{"sampleId": "x", "tenantId": f.device.TenantID}, 400)
	exclusiveRequest(t, f, "POST", path+"/assign", session, map[string]string{"tenantId": f.device.TenantID}, 409)
	start := exclusiveRequest(t, f, "POST", path+"/authorize", session, nil, 200)
	if start["userCode"] != "DEMO" {
		t.Fatal("no code")
	}
	poll := "/api/accounts/login/flows/" + start["flowId"].(string)
	exclusiveRequest(t, f, "GET", poll, "second-admin", nil, 404)
	exclusiveRequest(t, f, "POST", poll+"/cancel", "second-admin", map[string]any{}, 404)
	for until := time.Now().Add(8 * time.Second); ; {
		result := exclusiveRequest(t, f, "GET", poll, session, nil, 200)
		if result["status"] == "completed" {
			break
		}
		if (result["status"] != "pending" && result["status"] != "completing") || time.Now().After(until) {
			t.Fatalf("device flow %v %v", result["status"], result["error"])
		}
		time.Sleep(25 * time.Millisecond)
	}
	card, err := f.store.Exclusive(id)
	if err != nil || card.Status != "ready" || !card.CanAssign || probes.Load() != 1 || card.Generation != 1 {
		t.Fatal("an incomplete reading must not block a saved login", card.Status, err)
	}
	exclusiveRequest(t, f, "POST", path+"/authorize", session, nil, 409)
	checked := exclusiveRequest(t, f, "POST", path+"/check", session, nil, 200)
	if checked["canAssign"] != true || auth.Load() != 1 || probes.Load() != 2 {
		t.Fatal("quota-only retry triggered reauth or failed")
	}
	windows := checked["quota"].([]any)
	if len(windows) != 2 || windows[0].(map[string]any)["remaining"] != float64(0) || windows[0].(map[string]any)["resetAt"] == nil {
		t.Fatal(windows)
	}
	makeExclusiveOwner(t, f)
	payload := map[string]any{"tenantId": f.device.TenantID}
	exclusiveRequest(t, f, "POST", path+"/assign", "other", payload, 403)
	stale := map[string]any{"tenantId": f.device.TenantID, "validDays": 20}
	if e := exclusiveRequest(t, f, "POST", path+"/assign", session, stale, 409); e["code"] != "days_changed" {
		t.Fatal(e)
	}
	exclusiveRequest(t, f, "POST", path+"/assign", session, payload, 200)
	user := exclusiveRequest(t, f, "GET", "/api/state", "other", nil, 200)
	if len(user["accounts"].([]any)) != 0 || len(user["exclusiveAccounts"].([]any)) != 1 {
		t.Fatal("wrong user scope")
	}
	if user["exclusiveAccounts"].([]any)[0].(map[string]any)["sampleId"] != nil {
		t.Fatal("sample leaked")
	}
	exclusiveRequest(t, f, "GET", "/api/state", session, nil, 200)
}

func TestExclusiveRenewalAndIdentityGuard(t *testing.T) {
	var rotations, queries atomic.Int32
	var deny, wrongAccount atomic.Bool
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			n := rotations.Add(1)
			if deny.Load() {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"invalid_grant"}`)
				return
			}
			if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != fmt.Sprintf("mock-rotation-%d", n) {
				t.Error("stale refresh")
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("example@example.test", "pro", "ws-1"), "refresh_token": fmt.Sprintf("mock-rotation-%d", n+1), "expires_in": 3600})
		case "/backend-api/wham/usage":
			queries.Add(1)
			if wrongAccount.Load() {
				io.WriteString(w, `{"plan_type":"pro","account_id":"different"}`)
				return
			}
			io.WriteString(w, `{"plan_type":"pro","account_id":"ws-1","rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":100}}}`)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(500)
		}
	})
	id, err := f.store.CreateExclusive(store.ExclusiveInput{Line: fakeProfile, ValidDays: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Now().Truncate(time.Second)
	f.store.SetClock(func() time.Time { return clock })
	at := demoToken("example@example.test", "pro", "ws-1")
	res := mockExclusiveResult(at, "mock-rotation-1", clock.Add(time.Minute).Unix())
	wrong := mockExclusiveResult(demoToken("other@example.test", "pro", "ws-2"), "other", clock.Add(time.Hour).Unix())
	if err = f.completeExclusive(t.Context(), id, 0, wrong, "platform"); err == nil || queries.Load() != 0 {
		t.Fatal("wrong user was bound")
	}
	free := mockExclusiveResult(demoToken("example@example.test", "free", "ws-1"), "mock-free", clock.Add(time.Hour).Unix())
	if err = f.completeExclusive(t.Context(), id, 0, free, "platform"); err == nil || queries.Load() != 0 {
		t.Fatal("bound unsupported plan")
	}
	if err = f.completeExclusive(t.Context(), id, 0, res, "platform"); err != nil {
		t.Fatal(err)
	}
	a, err := f.store.Exclusive(id)
	if err != nil || a.PlanType != "pro" || !a.CanAssign || len(a.Quota) != 1 || a.Quota[0].Remaining != 0 {
		t.Fatal("pro weekly", a.Status, err)
	}
	clock = clock.Add(45 * time.Second)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, e := f.coord.CheckExclusive(t.Context(), id); e != nil {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	if rotations.Load() != 1 {
		t.Fatal("duplicate refresh", rotations.Load())
	}
	a, err = f.store.Exclusive(id)
	if err != nil || a.Generation != 2 {
		t.Fatal("refresh not committed")
	}
	wrongAccount.Store(true)
	a, err = f.coord.CheckExclusive(t.Context(), id)
	if err != nil || a.CanAssign || a.Status != "needs_relogin" {
		t.Fatal("wrong sample attached", a.Status, err)
	}
	wrongAccount.Store(false)
	res = mockExclusiveResult(at, "mock-rotation-2", clock.Add(time.Minute).Unix())
	if err = f.completeExclusive(t.Context(), id, a.Generation, res, "platform"); err != nil {
		t.Fatal(err)
	}
	deny.Store(true)
	clock = clock.Add(61 * time.Second)
	f.coord.RunTick(t.Context())
	a, err = f.store.Exclusive(id)
	if err != nil || a.Status != "needs_relogin" || rotations.Load() != 2 {
		t.Fatal("revoked authorization not blocked", a.Status, err)
	}
	clock = clock.Add(10 * time.Minute)
	f.coord.RunTick(t.Context())
	if rotations.Load() != 2 {
		t.Fatal("invalid_grant retried")
	}
}

func (f *gatewayFixture) completeExclusive(ctx context.Context, id string, gen int64, res *oauth.AuthResult, actor string) error {
	_, err := f.coord.CompleteExclusive(ctx, id, gen, res, actor, store.NewLoginGuard(f.sessionHash("admin-session"), store.Account{}))
	return err
}

func mockExclusiveResult(at, rt string, expires int64) *oauth.AuthResult {
	info := oauth.ExtractUserInfo("", at)
	return &oauth.AuthResult{UserInfo: info, ATExpiresAt: expires, Bundle: vault.TokenBundle{
		AccessToken: at, RefreshToken: rt, ChatGPTAccountID: info.ChatGPTAccountID,
	}}
}

func TestExclusiveDeviceCancellation(t *testing.T) {
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/accounts/deviceauth/usercode" {
			t.Error("cancelled exchange was executed")
			return
		}
		io.WriteString(w, `{"user_code":"DEMO","device_auth_id":"id","interval":5}`)
	})
	const root = "/api/admin/exclusive"
	const s = "admin-session"
	body := map[string]any{"line": fakeProfile, "validDays": 28}
	f.call(t, root, body, 403) // no HTTPS
	id := exclusiveRequest(t, f, "POST", root, s, body, 201)["id"].(string)
	p := root + "/" + id
	start := exclusiveRequest(t, f, "POST", p+"/authorize", s, nil, 200)
	poll := "/api/accounts/login/flows/" + start["flowId"].(string)
	exclusiveRequest(t, f, "POST", poll+"/cancel", s, map[string]any{}, 200)
	if exclusiveRequest(t, f, "GET", poll, s, nil, 200)["status"] != "cancelled" {
		t.Fatal("cancel failed")
	}
	a, err := f.store.Exclusive(id)
	if err != nil || a.Status != "pending" {
		t.Fatal("cancel dropped profile")
	}
	active := exclusiveRequest(t, f, "POST", p+"/authorize", s, nil, 200)
	confirmFixtureDeletion(t, f, id, s)
	if result := exclusiveRequest(t, f, "GET", "/api/accounts/login/flows/"+active["flowId"].(string), s, nil, 200); result["status"] != "cancelled" {
		t.Fatal("discarded profile still waiting for authorization")
	}
	exclusiveRequest(t, f, "POST", p+"/authorize", s, nil, 404)
}

func TestExclusiveIntakeTransport(t *testing.T) {
	f := newGatewayFixture(t, nil)
	for _, tc := range []struct {
		name, header, value string
		trusted             bool
		want                int
	}{
		{"loopback", "", "", false, 403},
		{"plain", "X-Forwarded-Proto", "http", false, 403},
		{"untrusted", "X-Forwarded-Proto", "https", false, 403},
		{"forwarded", "Forwarded", "proto=http", false, 403},
		{"proxy", "X-Forwarded-For", "192.0.2.90", false, 403},
		{"missing", "", "", true, 403},
		{"insecure", "X-Forwarded-Proto", "http", true, 403},
		{"secure", "X-Forwarded-Proto", "https", true, 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.trustProxy = tc.trusted
			body, _ := json.Marshal(map[string]any{"line": tc.name + fakeProfile, "validDays": 28})
			r := httptest.NewRequest("POST", "http://localhost/api/admin/exclusive", bytes.NewReader(body))
			r.RemoteAddr = "127.0.0.1:42000"
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-session"})
			r.Header.Set("Content-Type", "application/json")
			if tc.header != "" {
				r.Header.Set(tc.header, tc.value)
			}
			w := httptest.NewRecorder()
			f.Handler().ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("got %d, want %d", w.Code, tc.want)
			}
		})
	}
}

func TestExclusiveIntakeBehindTLSProxy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trusted bool
		proto   []string
		want    bool
	}{
		{"direct", false, nil, true},
		{"forwarded_plaintext", false, []string{"http"}, false},
		{"missing_proto", true, nil, false},
		{"unencrypted_first_hop", true, []string{"http"}, false},
		{"ambiguous", true, []string{"https", "http"}, false},
		{"combined", true, []string{"https, http"}, false},
		{"secure_both_hops", true, []string{"https"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{trustProxy: tc.trusted}
			req := httptest.NewRequest("POST", "https://localhost/api/admin/exclusive", nil)
			for _, proto := range tc.proto {
				req.Header.Add("X-Forwarded-Proto", proto)
			}
			if got := s.secureExclusiveIntake(req); got != tc.want {
				t.Fatalf("secure intake = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestExclusiveChallengeInvalidatedDuringStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{{"discard", 404}, {"logout", 403}, {"expire", 409}} {
		t.Run(tc.name, func(t *testing.T) {
			entered, resume := make(chan struct{}), make(chan struct{})
			f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/accounts/deviceauth/usercode" {
					t.Error("invalidated challenge was polled")
					w.WriteHeader(500)
					return
				}
				close(entered)
				<-resume
				io.WriteString(w, `{"user_code":"DEMO","device_auth_id":"local","interval":20}`)
			})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			var elapsed atomic.Int64
			start := time.Now().Add(-24 * time.Hour)
			f.store.SetClock(func() time.Time { return start.Add(time.Duration(elapsed.Load())) })
			const admin = "admin-session"
			const root = "/api/admin/exclusive"
			id := exclusiveRequest(t, f, "POST", root, admin, map[string]any{"line": fakeProfile, "validDays": 28}, 201)["id"].(string)
			path := root + "/" + id
			req := httptest.NewRequest("POST", "https://portal.example.test"+path+"/authorize", nil)
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: admin})
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				w := httptest.NewRecorder()
				f.Handler().ServeHTTP(w, req)
				result <- w
			}()
			select {
			case <-entered:
			case w := <-result:
				t.Fatalf("authorization returned %d before requesting a challenge", w.Code)
			case <-time.After(5 * time.Second):
				t.Fatal("challenge never started")
			}
			switch tc.name {
			case "discard":
				confirmFixtureDeletion(t, f, id, admin)
			case "logout":
				exclusiveRequest(t, f, "POST", "/api/auth/logout", admin, nil, 200)
			case "expire":
				elapsed.Store(int64(24 * time.Hour))
			}
			release()
			w := <-result
			if w.Code != tc.want || strings.Contains(w.Body.String(), "userCode") {
				t.Fatalf("invalid challenge returned %d, want %d and no device code", w.Code, tc.want)
			}
			f.flows.mu.Lock()
			defer f.flows.mu.Unlock()
			for _, flow := range f.flows.byID {
				if flow.waiting() || flow.status == "completing" || flow.cancel != nil || flow.userCode != "" {
					t.Fatal("orphaned device flow or reservation")
				}
			}
		})
	}
}

func TestExclusiveAuthorizationRecoversAfterSessionEnds(t *testing.T) {
	var challenges atomic.Int32
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/accounts/deviceauth/usercode" {
			t.Error("unexpected poll")
			w.WriteHeader(500)
			return
		}
		challenges.Add(1)
		io.WriteString(w, `{"user_code":"DEMO","device_auth_id":"local","interval":20}`)
	})
	const root = "/api/admin/exclusive"
	const admin = "admin-session"
	const next = "next-admin"
	if err := f.store.CreateSession(f.sessionHash(next), "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	id := exclusiveRequest(t, f, "POST", root, admin, map[string]any{"line": fakeProfile, "validDays": 28}, 201)["id"].(string)
	path := root + "/" + id + "/authorize"
	start := exclusiveRequest(t, f, "POST", path, admin, nil, 200)
	conflict := exclusiveRequest(t, f, "POST", path, next, nil, 409)
	if message, _ := conflict["error"].(string); !strings.Contains(message, "分钟后重试") || strings.Contains(message, "DEMO") {
		t.Fatal("missing wait estimate or disclosed another session's challenge")
	}
	if challenges.Load() != 1 {
		t.Error("another active session consumed a challenge")
	}
	if err := f.store.DeleteSession(f.sessionHash(admin)); err != nil {
		t.Fatal(err)
	}
	newStart := exclusiveRequest(t, f, "POST", path, next, nil, 200)
	exclusiveRequest(t, f, "GET", "/api/accounts/login/flows/"+start["flowId"].(string), next, nil, 404)
	exclusiveRequest(t, f, "POST", "/api/auth/logout", next, nil, 200)
	f.flows.mu.Lock()
	defer f.flows.mu.Unlock()
	for _, flow := range []map[string]any{start, newStart} {
		if live := f.flows.byID[flow["flowId"].(string)]; live != nil && live.status != "cancelled" {
			t.Errorf("flow not cancelled: %s", live.status)
		}
	}
}

func TestExclusiveCancelledCheckPreservesSample(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	unblock := make(chan struct{})
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			io.WriteString(w, `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":604800}}}`)
			return
		}
		close(entered)
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	})
	defer close(unblock)
	const root = "/api/admin/exclusive"
	const admin = "admin-session"
	id := exclusiveRequest(t, f, "POST", root, admin, map[string]any{"line": fakeProfile, "validDays": 28}, 201)["id"].(string)
	res := mockExclusiveResult(demoToken("example@example.test", "pro", "ws-1"), "mock-rotation-1", time.Now().Add(time.Hour).Unix())
	if err := f.completeExclusive(t.Context(), id, 0, res, "platform"); err != nil {
		t.Fatal(err)
	}
	before, err := f.store.Exclusive(id)
	if err != nil || !before.CanAssign {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, "POST", "https://portal.example.test"+root+"/"+id+"/check", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: admin})
	done := make(chan int, 1)
	go func() { w := httptest.NewRecorder(); f.Handler().ServeHTTP(w, r); done <- w.Code }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("probe did not start")
	}
	cancel()
	select {
	case code := <-done:
		if code >= 500 {
			t.Fatal("cancel surfaced as a server failure", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("probe did not stop")
	}
	after, err := f.store.Exclusive(id)
	if err != nil || after.SampleID != before.SampleID || after.QuotaError != "" || !after.CanAssign {
		t.Fatal("cancelled read invalidated good sample", err)
	}
}

func TestExclusiveUsageFailureRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, first, expected string
		fresh                 int32
	}{
		{"first usage unauthorized", "401", "needs_relogin", 0},
		{"verification absent", "503", "ready", 0},
		{"unrecognized plan", "free", "needs_relogin", 0},
		{"malformed metadata", "malformed", "ready", 0},
		{"changed plan", "pro", "needs_relogin", 0},
		{"rejected cached access", "later401", "ready", 1},
		{"authorization rejected twice", "twice401", "needs_relogin", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const email = "test@example.test"
			at := demoToken(email, "plus", "workspace")
			var rotations, checks atomic.Int32
			f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/oauth/token":
					rotations.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{"access_token": at, "refresh_token": "fixture-next", "expires_in": 3600})
				case "/backend-api/wham/usage":
					pass := checks.Add(1)
					switch {
					case tc.first == "401" || (tc.first == "later401" && pass == 2) || (tc.first == "twice401" && pass >= 2):
						w.WriteHeader(401)
						return
					case tc.first == "503":
						w.WriteHeader(503)
						return
					case tc.first == "malformed":
						io.WriteString(w, `{"account_id":["broken"],"plan_type":"plus"}`)
						return
					}
					plan := "plus"
					if tc.first == "free" || tc.first == "pro" {
						plan = tc.first
					}
					fmt.Fprintf(w, `{"plan_type":%q,"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":42},"secondary_window":{"limit_window_seconds":604800,"used_percent":76}}}`, plan)
				default:
					t.Error("unexpected local route")
					w.WriteHeader(500)
				}
			})
			id, err := f.store.CreateExclusive(store.ExclusiveInput{Line: "test@example.test----demo-only-pass----JBSWY3DPEHPK3PXP", ValidDays: 1}, "platform")
			if err != nil {
				t.Fatal(err)
			}
			res := mockExclusiveResult(at, "mock-first", time.Now().Add(time.Hour).Unix())
			if err = f.completeExclusive(t.Context(), id, 0, res, "platform"); err != nil {
				t.Fatal(err)
			}
			if tc.fresh > 0 {
				if _, err = f.coord.CheckExclusive(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
			a, err := f.store.Exclusive(id)
			if err != nil || a.Status != tc.expected || rotations.Load() != tc.fresh || a.CanAssign != (tc.expected == "ready") {
				t.Fatalf("status=%s rotations=%d error=%v", a.Status, rotations.Load(), err)
			}
		})
	}
}

func TestExclusiveRotationKeepsLastGoodAssignedQuota(t *testing.T) {
	var checks, renewals atomic.Int32
	token := demoToken("example@example.test", "plus", "ws")
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			renewals.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"access_token": token, "refresh_token": "mock-rotation-2", "expires_in": 3600})
		case "/backend-api/wham/usage":
			if checks.Add(1) > 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000},"secondary_window":{"used_percent":20,"limit_window_seconds":604800}}}`)
		default:
			t.Error("unexpected API")
			w.WriteHeader(500)
		}
	})
	now := time.Now().Truncate(time.Second)
	f.store.SetClock(func() time.Time { return now })
	const root = "/api/admin/exclusive"
	id := exclusiveRequest(t, f, "POST", root, "admin-session", map[string]any{"line": fakeProfile, "validDays": 28}, 201)["id"].(string)
	res := mockExclusiveResult(token, "mock-rotation-1", now.Add(time.Minute).Unix())
	if err := f.completeExclusive(t.Context(), id, 0, res, "platform"); err != nil {
		t.Fatal(err)
	}
	before, err := f.store.Exclusive(id)
	if err != nil {
		t.Fatal(err)
	}
	makeExclusiveOwner(t, f)
	if err = f.store.AssignExclusive(id, f.device.TenantID, "platform"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(50 * time.Second)
	f.coord.RunTick(t.Context())
	after, err := f.store.Exclusive(id)
	if err != nil || renewals.Load() != 1 || checks.Load() != 2 || after.Generation != 2 || after.CanAssign || after.SampleID != "" || after.Status != "assigned" || after.TenantID != f.device.TenantID || after.QuotaError == "" || len(after.Quota) != 2 || after.QuotaUpdatedAt != before.QuotaUpdatedAt {
		t.Fatal("rotation and failed quota check did not preserve history separately from the assignment proof", err)
	}
}

func makeExclusiveOwner(t *testing.T, f *gatewayFixture) {
	t.Helper()
	if err := f.store.UpdateTenant(f.device.TenantID, store.TenantInput{Name: "Gateway", UserKind: store.UserKindExclusive, MaxDevices: 3}, "platform"); err != nil {
		t.Fatal(err)
	}
}

func TestExclusivePreferencesPermissionsAndImmediateSwitch(t *testing.T) {
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/wham/usage" {
			t.Error(r.URL.Path)
			w.WriteHeader(500)
			return
		}
		io.WriteString(w, `{"plan_type":"pro","rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":100}}}`)
	})
	const admin = "admin-session"
	const current = "/api/exclusive/current"
	const auto = "/api/exclusive/auto-switch"
	pool := f.device.TenantID
	owner := exclusiveRequest(t, f, "POST", "/api/tenants", admin, map[string]any{"name": "Alice", "username": "alice", "password": "password-123", "userKind": "exclusive", "exclusiveAutoSwitch": false}, 200)["id"].(string)
	other := exclusiveRequest(t, f, "POST", "/api/tenants", admin, map[string]any{"name": "Bob", "username": "bobby", "password": "password-123", "userKind": "exclusive"}, 200)["id"].(string)
	for user, tenant := range map[string]string{"alice": owner, "bob": other, "pool": pool} {
		if err := f.store.CreateSession(f.sessionHash(user), "tenant", tenant, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	card := func(label string, used float64) string {
		t.Helper()
		email := label + "@example.test"
		id, err := f.store.CreateExclusive(store.ExclusiveInput{Line: strings.Replace(fakeProfile, "example@example.test", email, 1), ValidDays: 3}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: email, ChatGPTAccountID: label, ChatGPTUserID: label, PlanType: "pro", Bundle: vault.TokenBundle{ChatGPTAccountID: label, AccessToken: "access-" + label, RefreshToken: "refresh-" + label}, ATExpiresAt: f.store.Now().Add(time.Hour).Unix(), Actor: "platform", SourceKind: "login"}); err != nil {
			t.Fatal(err)
		}
		a, err := f.store.Exclusive(id)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := f.store.SaveExclusiveQuota(a, "pro", store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 604800, PrimaryUsedPercent: used}, "", false); err != nil || !ok {
			t.Fatal(err)
		}
		if err = f.store.AssignExclusive(id, owner, "platform"); err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b := card("a", 100), card("b", 0)
	device := func(tenant, fp string) string {
		t.Helper()
		d, _, _, err := f.store.BindDevice(tenant, fp, "darwin", "arm64", "h", store.AppInfo{})
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	mac, foreign := device(owner, "mac"), device(other, "foreign")
	for _, tc := range []struct {
		method, path string
		body         map[string]any
	}{
		{"POST", current, map[string]any{"id": a, "deviceId": mac}}, {"PUT", auto, map[string]any{"enabled": true}},
	} {
		exclusiveRequest(t, f, tc.method, tc.path, "", tc.body, 401)
		exclusiveRequest(t, f, tc.method, tc.path, admin, tc.body, 400)
		exclusiveRequest(t, f, tc.method, tc.path, "pool", tc.body, 409)
		tc.body["tenantId"] = pool
		exclusiveRequest(t, f, tc.method, tc.path, admin, tc.body, 409)
		tc.body["tenantId"] = owner
		exclusiveRequest(t, f, tc.method, tc.path, "bob", tc.body, 403)
	}
	exclusiveRequest(t, f, "POST", current, "bob", map[string]any{"id": a, "deviceId": foreign}, 404)
	exclusiveRequest(t, f, "POST", current, "bob", map[string]any{"id": a, "deviceId": mac}, 404)
	exclusiveRequest(t, f, "POST", current, "alice", map[string]any{"id": a, "deviceId": foreign}, 404)
	exclusiveRequest(t, f, "POST", current, "alice", map[string]any{"id": a}, 400)
	exclusiveRequest(t, f, "PUT", auto, "alice", map[string]any{}, 400)
	exclusiveRequest(t, f, "POST", current, admin, map[string]any{"id": a, "deviceId": foreign, "tenantId": other}, 404)
	check := func(id string, enabled bool) {
		t.Helper()
		state := exclusiveRequest(t, f, "GET", "/api/state", "alice", nil, 200)
		user := state["tenants"].([]any)[0].(map[string]any)
		if user["userKind"] != "exclusive" || user["exclusiveAutoSwitch"] != enabled {
			t.Fatal(user)
		}
		for _, x := range state["devices"].([]any) {
			d := x.(map[string]any)
			if d["id"] == mac && d["exclusiveCurrentId"] != id {
				t.Fatal(d)
			}
		}
	}
	// The second card switched it on.
	exclusiveRequest(t, f, "PUT", auto, "alice", map[string]any{"enabled": false}, 200)
	out := exclusiveRequest(t, f, "POST", current, "alice", map[string]any{"id": a, "deviceId": mac}, 200)
	if out["currentId"] != a || out["deviceId"] != mac || out["ok"] != true {
		t.Fatal(out)
	}
	check(a, false)
	out = exclusiveRequest(t, f, "PUT", auto, "alice", map[string]any{"enabled": true}, 200)
	if out["enabled"] != true || out["ok"] != true {
		t.Fatal(out)
	}
	check(b, true)
	exclusiveRequest(t, f, "PUT", auto, admin, map[string]any{"enabled": false, "tenantId": owner}, 200)
	exclusiveRequest(t, f, "POST", current, admin, map[string]any{"id": a, "deviceId": mac, "tenantId": owner}, 200)
	check(a, false)
	exclusiveRequest(t, f, "PATCH", "/api/tenants/"+owner, admin, map[string]any{"name": "Alice", "maxDevices": 3, "exclusiveAutoSwitch": true}, 200)
	check(b, true)
	c := card("c", 0)
	exclusiveRequest(t, f, "POST", "/api/admin/exclusive/"+b+"/check", admin, nil, 200)
	check(c, true)
}
