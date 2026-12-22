package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const (
	adminLogin = "admin-session"
	poolLogin  = "/api/accounts/login"
	flowPath   = poolLogin + "/flows/"
)

func draftLogin(t *testing.T, f *gatewayFixture) string {
	t.Helper()
	id, err := f.store.CreateExclusive(store.ExclusiveInput{Line: fakeProfile, ValidDays: 2}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	return "/api/admin/exclusive/" + id
}

func loginCallback(t *testing.T, flow map[string]any) map[string]any {
	t.Helper()
	u, err := url.Parse(flow["authorizeUrl"].(string))
	if err != nil || u.Query().Get("state") == "" || u.Query().Get("code_challenge_method") != "S256" ||
		u.Query().Get("redirect_uri") != oauth.DefaultRedirectURI || u.Query().Get("code_verifier") != "" {
		t.Fatal("invalid PKCE challenge")
	}
	return map[string]any{"flowId": flow["flowId"], "callbackUrl": oauth.DefaultRedirectURI + "?code=mock-code&state=" + u.Query().Get("state")}
}

func loginStatus(t *testing.T, f *gatewayFixture, id any, want string) map[string]any {
	t.Helper()
	until := time.Now().Add(6 * time.Second)
	for {
		out := exclusiveRequest(t, f, "GET", flowPath+id.(string), adminLogin, nil, 200)
		for _, field := range []string{"userCode", "verificationUrl", "authorizeUrl", "codeVerifier", "callbackUrl", "state", "email", "requestId", "session"} {
			if _, ok := out[field]; ok {
				t.Fatal("sensitive progress field", field)
			}
		}
		if out["status"] == want {
			return out
		}
		if time.Now().After(until) || (out["status"] != "completing" && out["status"] != "pending") {
			t.Fatalf("flow wanted %s, got %v (%v)", want, out["status"], out["error"])
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// A blocked exchange lets the test order logout, cancellation and replacement
// without relying on the relative speed of the provider and the HTTP handlers.
func blockedLogin(t *testing.T) (func(), func(), func()) {
	t.Helper()
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	return func() { close(entered); <-resume }, func() {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(4 * time.Second):
			t.Fatal("local provider was not called")
		}
	}, release
}

func startLoginRequest(f *gatewayFixture, path string, body any) <-chan int {
	out := make(chan int, 1)
	go func() {
		data, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "https://portal.example.test"+path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: adminLogin})
		rec := httptest.NewRecorder()
		f.Handler().ServeHTTP(rec, req)
		out <- rec.Code
	}()
	return out
}

func TestLoginExclusiveLinkIsolationAndCommitBeforeLogout(t *testing.T) {
	block, entered, release := blockedLogin(t)
	defer release()
	var exchanges atomic.Int32
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			exchanges.Add(1)
			if r.FormValue("code") != "mock-code" || r.FormValue("redirect_uri") != oauth.DefaultRedirectURI || r.FormValue("code_verifier") == "" {
				t.Error("wrong exchange")
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("example@example.test", "plus", "ws"), "refresh_token": "mock-rotation-1", "expires_in": 3600})
		case "/backend-api/wham/usage":
			block()
			w.WriteHeader(503)
		default:
			t.Error("unexpected provider call")
		}
	})
	if err := f.store.CreateSession(f.sessionHash("other-admin"), "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	root := draftLogin(t, f)
	id := strings.TrimPrefix(root, "/api/admin/exclusive/")
	before, _ := f.store.Exclusive(id)
	path := root + "/pkce"
	f.call(t, path+"/start", map[string]any{}, 403)
	exclusiveRequest(t, f, "POST", path+"/start", adminLogin, map[string]string{"proxyUrl": "invalid"}, 400)
	exclusiveRequest(t, f, "POST", root+"/authorize", adminLogin, map[string]string{"method": "pkce"}, 400)
	opts := map[string]any{"requestId": "same-request"}
	link := exclusiveRequest(t, f, "POST", path+"/start", adminLogin, opts, 200)
	cb := loginCallback(t, link)
	flowID := link["flowId"].(string)
	again := exclusiveRequest(t, f, "POST", path+"/start", adminLogin, opts, 200)
	if again["flowId"] != flowID || again["authorizeUrl"] != nil {
		t.Fatal("challenge replayed")
	}
	exclusiveRequest(t, f, "POST", root+"/authorize", adminLogin, opts, 409)
	exclusiveRequest(t, f, "GET", poolLogin+"/device/"+flowID, adminLogin, nil, 404)
	exclusiveRequest(t, f, "POST", poolLogin+"/device/"+flowID+"/cancel", adminLogin, nil, 404)
	exclusiveRequest(t, f, "POST", flowPath+"lookup", "other-admin", opts, 404)
	exclusiveRequest(t, f, "POST", path+"/complete", "other-admin", cb, 404)
	exclusiveRequest(t, f, "POST", poolLogin+"/pkce/complete", adminLogin, cb, 404)
	exclusiveRequest(t, f, "POST", "/api/admin/exclusive/other/pkce/complete", adminLogin, cb, 404)
	f.call(t, path+"/complete", cb, 403)
	for _, input := range []string{"bare", strings.Repeat("t", 17000), oauth.DefaultRedirectURI + "?code=1&state=wrong"} {
		exclusiveRequest(t, f, "POST", path+"/complete", adminLogin, map[string]any{"flowId": flowID, "callbackUrl": input}, 400)
	}
	if exchanges.Load() != 0 {
		t.Fatal("invalid callback exchanged")
	}
	loginStatus(t, f, flowID, "pending")
	exclusiveRequest(t, f, "POST", path+"/complete", adminLogin, cb, 202)
	entered()
	exclusiveRequest(t, f, "POST", path+"/complete", adminLogin, cb, 202)
	out := exclusiveRequest(t, f, "POST", flowPath+flowID+"/cancel", adminLogin, map[string]any{}, 409)
	if out["status"] != "completing" || out["ok"] != false {
		t.Fatal("processing reported as cancelled")
	}
	exclusiveRequest(t, f, "POST", "/api/auth/logout", adminLogin, nil, 200)
	release()
	f.flows.wg.Wait()
	card, err := f.store.Exclusive(id)
	if err != nil || card.Generation != 1 || card.EndsAt != before.EndsAt || card.AccountID != "ws" || card.Status != "ready" || !card.CanAssign || exchanges.Load() != 1 {
		t.Fatalf("saved card lost or incorrectly verified: %v %v", card.Status, err)
	}
	f.flows.mu.Lock()
	defer f.flows.mu.Unlock()
	flow := f.flows.byID[flowID]
	if flow.status != "completed" || flow.state != "" || flow.work.verifier != "" || flow.accountID != id {
		t.Fatal("invalid saved flow")
	}
}

func TestLoginUnknownFirstPlanAndExclusiveReauth(t *testing.T) {
	var plan, workspace atomic.Value
	plan.Store("")
	workspace.Store("first")
	var probes atomic.Int32
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("example@example.test", plan.Load().(string), workspace.Load().(string)), "refresh_token": "mock-rotation-2", "expires_in": 3600})
		case "/backend-api/wham/usage":
			if probes.Add(1) == 1 {
				w.WriteHeader(401)
				return
			}
			io.WriteString(w, `{"account_id":"first","plan_type":"plus","rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":0},"secondary_window":{"limit_window_seconds":604800,"used_percent":5}}}`)
		default:
			t.Error("unexpected provider call")
		}
	})
	root := draftLogin(t, f)
	authorize := func(want string) store.ExclusiveCard {
		t.Helper()
		flow := exclusiveRequest(t, f, "POST", root+"/pkce/start", adminLogin, map[string]any{}, 200)
		exclusiveRequest(t, f, "POST", root+"/pkce/complete", adminLogin, loginCallback(t, flow), 202)
		loginStatus(t, f, flow["flowId"], want)
		card, err := f.store.Exclusive(strings.TrimPrefix(root, "/api/admin/exclusive/"))
		if err != nil {
			t.Fatal(err)
		}
		return card
	}
	first := authorize("failed")
	if first.Generation != 0 || first.AccountID != "" || probes.Load() != 0 {
		t.Fatal("unknown plan bound")
	}
	plan.Store("plus")
	if a := authorize("completed"); a.Status != "needs_relogin" || a.Generation != 1 {
		t.Fatal("expected saved login and failed probe", a.Status)
	}
	workspace.Store("different")
	if a := authorize("failed"); a.AccountID != "first" || a.Generation != 1 || probes.Load() != 1 {
		t.Fatal("changed identity accepted")
	}
	workspace.Store("first")
	if a := authorize("completed"); !a.CanAssign || a.Generation != 2 || a.EndsAt != first.EndsAt {
		t.Fatal("re-auth failed", a.Status)
	}
}

func TestLoginPoolLinkOldContractAndReauthLock(t *testing.T) {
	var exchanges atomic.Int32
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			t.Error("unexpected provider call")
			return
		}
		exchanges.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("pool@example.test", "free", "pool-workspace"), "refresh_token": "mock-rotation-pool", "expires_in": 3600})
	})
	if err := f.store.CreateSession(f.sessionHash("next"), "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	const pkce = poolLogin + "/pkce"
	opts := map[string]any{"label": "test", "dispatchMode": "lease"}
	link := exclusiveRequest(t, f, "POST", pkce+"/start", adminLogin, opts, 200)
	other := exclusiveRequest(t, f, "POST", pkce+"/start", adminLogin, opts, 200)
	wrong := loginCallback(t, other)
	wrong["flowId"] = link["flowId"]
	exclusiveRequest(t, f, "POST", pkce+"/complete", adminLogin, wrong, 400)
	cb := loginCallback(t, link)
	exclusiveRequest(t, f, "POST", pkce+"/complete", "next", cb, 404)
	exclusiveRequest(t, f, "POST", flowPath+link["flowId"].(string)+"/cancel", "next", map[string]any{}, 404)
	out := exclusiveRequest(t, f, "POST", pkce+"/complete", adminLogin, cb, 200)
	if out["ok"] != true || out["email"] != "pool@example.test" {
		t.Fatal("old response changed")
	}
	id := out["accountId"].(string)
	loginStatus(t, f, link["flowId"], "completed")
	exclusiveRequest(t, f, "POST", pkce+"/complete", adminLogin, cb, 409)
	a, err := f.store.GetAccount(id)
	if err != nil || a.DispatchMode != "lease" || a.Label != "test" {
		t.Fatal("pool options lost", err)
	}
	opts["reauthAccountId"] = id
	reauth := exclusiveRequest(t, f, "POST", pkce+"/start", adminLogin, opts, 200)
	for _, owner := range []string{adminLogin, "next"} {
		conflict := exclusiveRequest(t, f, "POST", poolLogin+"/device/start", owner, opts, 409)
		if (conflict["flow"] != nil) != (owner == adminLogin) {
			t.Fatal("wrong conflict visibility")
		}
	}
	exclusiveRequest(t, f, "POST", "/api/accounts/import", adminLogin, map[string]any{"payload": `{"refresh_token":"test-rt"}`, "forceRefresh": true, "reauthAccountId": id}, 409)
	if err := f.store.UpdateAccountMetaWithMode(id, "test", "", "share", 5, nil, "platform"); err != nil {
		t.Fatal(err)
	}
	exclusiveRequest(t, f, "POST", pkce+"/complete", adminLogin, loginCallback(t, reauth), 409)
	if exchanges.Load() != 1 {
		t.Fatal("consumed stale login or import")
	}
	reauth = exclusiveRequest(t, f, "POST", pkce+"/start", adminLogin, opts, 200)
	exclusiveRequest(t, f, "POST", pkce+"/complete", adminLogin, loginCallback(t, reauth), 200)
	if updated, _ := f.store.GetAccount(id); updated.Generation != a.Generation+1 || exchanges.Load() != 2 {
		t.Fatal("re-login did not rotate once")
	}
	exclusiveRequest(t, f, "POST", "/api/auth/logout", adminLogin, nil, 200)
	if _, err := f.store.GetAccount(id); err != nil {
		t.Fatal(err)
	}
}

func TestLoginLogoutDuringExchange(t *testing.T) {
	for _, kind := range []string{"pool", "exclusive", "import"} {
		t.Run(kind, func(t *testing.T) {
			block, entered, release := blockedLogin(t)
			defer release()
			f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/oauth/token" {
					t.Error("unexpected provider call")
					return
				}
				block()
				json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("example@example.test", "plus", "ws"), "refresh_token": "mock-rotation-1", "expires_in": 3600})
			})
			var done <-chan int
			var id string
			if kind == "import" {
				done = startLoginRequest(f, "/api/accounts/import", map[string]any{"payload": `{"refresh_token":"test-rt"}`, "forceRefresh": true})
			} else {
				root := poolLogin
				if kind == "exclusive" {
					root = draftLogin(t, f)
					id = strings.TrimPrefix(root, "/api/admin/exclusive/")
				}
				flow := exclusiveRequest(t, f, "POST", root+"/pkce/start", adminLogin, map[string]any{}, 200)
				done = startLoginRequest(f, root+"/pkce/complete", loginCallback(t, flow))
			}
			entered()
			exclusiveRequest(t, f, "POST", "/api/auth/logout", adminLogin, nil, 200)
			release()
			if status := <-done; (kind == "exclusive" && status != 202) || (kind != "exclusive" && status != 403) {
				t.Fatal(status)
			}
			f.flows.wg.Wait()
			snap, err := f.store.BuildSnapshot("platform", "", "", f.hub.IsOnline)
			if err != nil || len(snap.Accounts) != 0 {
				t.Fatal("unexpected pool write", err)
			}
			if id != "" {
				card, err := f.store.Exclusive(id)
				if err != nil || card.Generation != 0 {
					t.Fatal("unexpected exclusive write", err)
				}
			}
		})
	}
}

func TestLoginReplacementAndRequestRecovery(t *testing.T) {
	block, entered, release := blockedLogin(t)
	defer release()
	var challenges atomic.Int32
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/accounts/deviceauth/usercode" {
			t.Error("unexpected provider call")
			return
		}
		switch challenges.Add(1) {
		case 1:
			http.Error(w, "provider-detail", 503)
			return
		case 2:
			block()
		}
		io.WriteString(w, `{"user_code":"DEMO","device_auth_id":"id","interval":30}`)
	})
	root := draftLogin(t, f)
	first := exclusiveRequest(t, f, "POST", root+"/pkce/start", adminLogin, map[string]any{}, 200)
	opts := map[string]any{"replaceFlowId": first["flowId"]}
	exclusiveRequest(t, f, "POST", root+"/authorize", adminLogin, opts, 502)
	loginStatus(t, f, first["flowId"], "pending")
	opts["requestId"] = "recover-me"
	done := startLoginRequest(f, root+"/authorize", opts)
	entered()
	probe := exclusiveRequest(t, f, "POST", flowPath+"lookup", adminLogin, map[string]string{"requestId": "recover-me"}, 200)
	if probe["status"] != "starting" || probe["userCode"] != nil {
		t.Fatal("bad request recovery")
	}
	exclusiveRequest(t, f, "POST", root+"/authorize", adminLogin, opts, 200)
	exclusiveRequest(t, f, "POST", root+"/authorize", adminLogin, map[string]any{"replaceFlowId": first["flowId"]}, 409)
	exclusiveRequest(t, f, "POST", flowPath+first["flowId"].(string)+"/cancel", adminLogin, map[string]any{}, 200)
	release()
	if status := <-done; status != 409 {
		t.Fatal("published stale replacement", status)
	}
	if challenges.Load() != 2 {
		t.Fatal("duplicate challenge")
	}
	device := exclusiveRequest(t, f, "POST", root+"/authorize", adminLogin, nil, 200)
	link := exclusiveRequest(t, f, "POST", root+"/pkce/start", adminLogin, map[string]any{"replaceFlowId": device["flowId"]}, 200)
	if out := loginStatus(t, f, device["flowId"], "cancelled"); out["reason"] != "replaced" {
		t.Fatal("missing replacement reason")
	}
	exclusiveRequest(t, f, "POST", flowPath+device["flowId"].(string)+"/cancel", adminLogin, map[string]any{}, 200)
	loginStatus(t, f, link["flowId"], "pending")
}

// A replacement that is refused ends the previous login only if the account
// changed. With other settings, say from a second tab, that one goes on.
func TestRefusedReplacementKeepsAUsableLogin(t *testing.T) {
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("pool@example.test", "plus", "pool-ws"), "refresh_token": store.NewID("rt"), "expires_in": 3600})
		case "/oauth/revoke":
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	})
	flow := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/start", adminLogin, map[string]any{}, 200)
	id := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/complete", adminLogin, loginCallback(t, flow), 200)["accountId"].(string)
	start := func(label string, replace any, status int) map[string]any {
		t.Helper()
		body := map[string]any{"reauthAccountId": id, "label": label}
		if replace != nil {
			body["replaceFlowId"] = replace
		}
		return exclusiveRequest(t, f, "POST", poolLogin+"/pkce/start", adminLogin, body, status)
	}
	first := start("tab A", nil, 200)
	if out := start("", first["flowId"], 409); out["reason"] != "flow_changed" {
		t.Fatal(out)
	}
	loginStatus(t, f, first["flowId"], "pending")
	exclusiveRequest(t, f, "POST", poolLogin+"/pkce/complete", adminLogin, loginCallback(t, first), 200)

	second := start("tab A", nil, 200)
	if err := f.store.UpdateAccountMeta(id, "colleague", "", 5, nil, "platform"); err != nil {
		t.Fatal(err)
	}
	if out := start("tab A", second["flowId"], 409); out["reason"] != "target_changed" {
		t.Fatal(out)
	}
	if out := loginStatus(t, f, second["flowId"], "failed"); out["reason"] != "target_changed" {
		t.Fatal(out)
	}
	start("tab A", nil, 200) // nothing is left in the way
	f.revokeWG.Wait()
}

// While a replacement waits for the provider, the previous login may complete
// or the account may change. The page must end up with what really happened.
func TestFailedReplacementReportsThePreviousLogin(t *testing.T) {
	for _, tc := range []struct {
		name             string
		complete, change bool
		provider         int
		status           int
		reason, previous string
	}{
		{"completed meanwhile", true, false, 200, 409, "flow_changed", "completed"},
		{"completed, provider down", true, false, 503, 409, "flow_changed", "completed"},
		{"changed", false, true, 200, 409, "target_changed", "failed"},
		{"changed, provider down", false, true, 503, 409, "target_changed", "failed"},
		{"provider down", false, false, 503, 502, "start_failed", "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block, entered, release := blockedLogin(t)
			defer release()
			f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/oauth/token":
					json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("pool@example.test", "plus", "pool-ws"), "refresh_token": store.NewID("rt"), "expires_in": 3600})
				case "/api/accounts/deviceauth/usercode":
					block()
					if tc.provider != 200 {
						w.WriteHeader(tc.provider)
						return
					}
					io.WriteString(w, `{"user_code":"DEMO","device_auth_id":"id","interval":30}`)
				case "/oauth/revoke":
				default:
					t.Error("unexpected request", r.URL.Path)
				}
			})
			flow := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/start", adminLogin, map[string]any{}, 200)
			id := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/complete", adminLogin, loginCallback(t, flow), 200)["accountId"].(string)
			body := map[string]any{"reauthAccountId": id}
			first := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/start", adminLogin, body, 200)
			body["replaceFlowId"], body["requestId"] = first["flowId"], "second"
			done := startLoginRequest(f, poolLogin+"/device/start", body)
			entered()
			if tc.complete {
				exclusiveRequest(t, f, "POST", poolLogin+"/pkce/complete", adminLogin, loginCallback(t, first), 200)
			}
			if tc.change {
				if err := f.store.UpdateAccountMeta(id, "colleague", "", 5, nil, "platform"); err != nil {
					t.Fatal(err)
				}
			}
			release()
			if status := <-done; status != tc.status {
				t.Fatal("answered", status)
			}
			// The same if the answer was lost.
			if out := exclusiveRequest(t, f, "POST", flowPath+"lookup", adminLogin, map[string]string{"requestId": "second"}, 200); out["status"] != "failed" || out["reason"] != tc.reason {
				t.Fatal(out)
			}
			loginStatus(t, f, first["flowId"], tc.previous)
			f.revokeWG.Wait()
		})
	}
	// The provider fails first and the account changed before that request.
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("pool@example.test", "plus", "pool-ws"), "refresh_token": store.NewID("rt"), "expires_in": 3600})
			return
		}
		w.WriteHeader(503)
	})
	flow := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/start", adminLogin, map[string]any{}, 200)
	id := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/complete", adminLogin, loginCallback(t, flow), 200)["accountId"].(string)
	first := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/start", adminLogin, map[string]any{"reauthAccountId": id}, 200)
	if err := f.store.UpdateAccountMeta(id, "same", "http://127.0.0.1:1", 5, nil, "platform"); err != nil {
		t.Fatal(err)
	}
	if out := exclusiveRequest(t, f, "POST", poolLogin+"/device/start", adminLogin, map[string]any{"reauthAccountId": id, "replaceFlowId": first["flowId"]}, 502); out["reason"] != "start_failed" {
		t.Fatal(out)
	}
	if out := loginStatus(t, f, first["flowId"], "failed"); out["reason"] != "target_changed" {
		t.Fatal(out)
	}
}

func TestAccountProxyRevision(t *testing.T) {
	f := newGatewayFixture(t, nil)
	id, _, _, err := f.store.UpsertAccount(store.AccountUpsertInput{Email: "a@example.test", Bundle: vault.TokenBundle{AccessToken: "at"}})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, proxy := range []string{"", "http://user:old@proxy.test:8080", "http://user:new@proxy.test:8080", "http://other.test:8080"} {
		if err := f.store.UpdateAccountMeta(id, "a", proxy, 5, nil, "platform"); err != nil {
			t.Fatal(err)
		}
		a := exclusiveRequest(t, f, "GET", "/api/state", adminLogin, nil, 200)["accounts"].([]any)[0].(map[string]any)
		rev, _ := a["proxyRev"].(string)
		if seen[rev] || (rev == "") != (proxy == "") || strings.Contains(fmt.Sprint(a), "old") || strings.Contains(fmt.Sprint(a), ":new") {
			t.Fatal(proxy, a)
		}
		seen[rev] = true
	}
}

func TestLoginExpiryAtDeadline(t *testing.T) {
	f := newGatewayFixture(t, nil)
	now := time.Now().UTC().Truncate(time.Second)
	var seconds atomic.Int64
	f.store.SetClock(func() time.Time { return now.Add(time.Duration(seconds.Load()) * time.Second) })
	f.oauth.Now = f.store.Now
	root := draftLogin(t, f)
	for _, test := range []struct {
		root    string
		minutes int64
	}{{root, 15}, {poolLogin, 30}} {
		t.Run(fmt.Sprint(test.minutes), func(t *testing.T) {
			start := seconds.Load()
			flow := exclusiveRequest(t, f, "POST", test.root+"/pkce/start", adminLogin, map[string]any{}, 200)
			seconds.Store(start + test.minutes*60 - 1)
			loginStatus(t, f, flow["flowId"], "pending")
			seconds.Add(1)
			loginStatus(t, f, flow["flowId"], "expired")
			exclusiveRequest(t, f, "POST", test.root+"/pkce/complete", adminLogin, loginCallback(t, flow), 409)
		})
	}
	// A card in stock does not age, so it can be authorized long after its
	// service term would have passed.
	seconds.Store(9 * 86400)
	if err := f.store.CreateSession(f.sessionHash(adminLogin), "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	flow := exclusiveRequest(t, f, "POST", root+"/pkce/start", adminLogin, map[string]any{}, 200)
	if flow["expiresAt"] != now.Add(9*24*time.Hour+15*time.Minute).Format(time.RFC3339) {
		t.Fatal("stock card bounded the login", flow["expiresAt"])
	}
	seconds.Add(15 * 60)
	loginStatus(t, f, flow["flowId"], "expired")
}

func TestLoginPoolDeviceAndConcurrentImport(t *testing.T) {
	block, entered, release := blockedLogin(t)
	defer release()
	var polls, exchanges atomic.Int32
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			io.WriteString(w, `{"user_code":"DEMO","device_auth_id":"local","interval":2}`)
		case "/api/accounts/deviceauth/token":
			polls.Add(1)
			io.WriteString(w, `{"authorization_code":"from-device","code_verifier":"device-verifier"}`)
		case "/oauth/token":
			exchanges.Add(1)
			if r.FormValue("grant_type") == "refresh_token" {
				block()
			} else if r.FormValue("code") != "from-device" || r.FormValue("code_verifier") != "device-verifier" || !strings.HasSuffix(r.FormValue("redirect_uri"), oauth.DeviceRedirectPath) {
				t.Error("wrong device exchange")
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("pool@example.test", "plus", "pool-ws"), "refresh_token": "mock-rotation-9", "expires_in": 3600})
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	})
	if err := f.store.CreateSession(f.sessionHash("other-admin"), "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	device := exclusiveRequest(t, f, "POST", poolLogin+"/device/start", adminLogin, map[string]any{"requestId": "device"}, 200)
	id := device["flowId"].(string)
	exclusiveRequest(t, f, "GET", poolLogin+"/device/"+id, "other-admin", nil, 404)
	exclusiveRequest(t, f, "POST", poolLogin+"/device/"+id+"/cancel", "other-admin", nil, 404)
	for range 3 {
		loginStatus(t, f, id, "pending")
	}
	out := loginStatus(t, f, id, "completed")
	if polls.Load() != 1 || exchanges.Load() != 1 {
		t.Fatal("provider polled per browser read")
	}
	account := out["accountId"].(string)
	body := map[string]any{"payload": `{"refresh_token":"fresh"}`, "forceRefresh": true, "reauthAccountId": account}
	done := startLoginRequest(f, "/api/accounts/import", body)
	entered()
	exclusiveRequest(t, f, "POST", poolLogin+"/pkce/start", adminLogin, map[string]any{"reauthAccountId": account}, 409)
	exclusiveRequest(t, f, "POST", poolLogin+"/device/start", "other-admin", map[string]any{"reauthAccountId": account}, 409)
	exclusiveRequest(t, f, "POST", "/api/accounts/import", adminLogin, body, 409)
	release()
	if status := <-done; status != 200 || exchanges.Load() != 2 {
		t.Fatal("multiple or failed rotations", status)
	}
	flow := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/start", adminLogin, map[string]any{"reauthAccountId": account}, 200)
	exclusiveRequest(t, f, "DELETE", "/api/accounts/"+account, adminLogin, nil, 200)
	loginStatus(t, f, flow["flowId"], "cancelled")
	exclusiveRequest(t, f, "POST", poolLogin+"/pkce/complete", adminLogin, loginCallback(t, flow), 409)
}

func TestLoginShutdownWaitsForClaimedLink(t *testing.T) {
	block, entered, release := blockedLogin(t)
	defer release()
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			block()
			json.NewEncoder(w).Encode(map[string]any{"access_token": demoToken("example@example.test", "plus", "ws"), "refresh_token": "mock-rotation-4", "expires_in": 3600})
			return
		}
		w.WriteHeader(503)
	})
	root := draftLogin(t, f)
	pending := exclusiveRequest(t, f, "POST", poolLogin+"/pkce/start", adminLogin, map[string]any{}, 200)
	flow := exclusiveRequest(t, f, "POST", root+"/pkce/start", adminLogin, map[string]any{}, 200)
	exclusiveRequest(t, f, "POST", root+"/pkce/complete", adminLogin, loginCallback(t, flow), 202)
	entered()
	f.Shutdown()
	done := make(chan struct{})
	go func() { f.flows.wg.Wait(); close(done) }()
	select {
	case <-done:
		t.Fatal("did not drain claimed work")
	case <-time.After(25 * time.Millisecond):
	}
	release()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("drain blocked")
	}
	f.flows.mu.Lock()
	defer f.flows.mu.Unlock()
	if f.flows.byID[flow["flowId"].(string)].status != "completed" || f.flows.byID[pending["flowId"].(string)].status != "cancelled" {
		t.Fatal("wrong shutdown transitions")
	}
}
