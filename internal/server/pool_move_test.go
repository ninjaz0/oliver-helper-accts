package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// moveFixture is a card whose service ended yesterday, and a made-up OpenAI.
type moveFixture struct {
	*gatewayFixture
	t        *testing.T
	card     string
	pool     string
	mu       sync.Mutex
	token    string // of the sign-in
	usage    string // the answer about the plan, a number is a failure
	asked    int
	revoked  []string
	atAnswer func() // runs while OpenAI answers about the plan
}

const plusUsage = `{"account_id":"ws-1","plan_type":"plus","rate_limit":{"allowed":true,"primary_window":{"limit_window_seconds":18000,"used_percent":7},"secondary_window":{"limit_window_seconds":604800,"used_percent":3}}}`

func newMoveFixture(t *testing.T) *moveFixture {
	m := &moveFixture{t: t, token: demoToken("example@example.test", "plus", "ws-1"), usage: plusUsage}
	m.gatewayFixture = newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			io.WriteString(w, `{"user_code":"DEMO","device_auth_id":"device-id","interval":2}`)
		case "/api/accounts/deviceauth/token":
			io.WriteString(w, `{"authorization_code":"testcode","code_verifier":"verifier"}`)
		case "/oauth/token":
			json.NewEncoder(w).Encode(map[string]any{"access_token": m.token, "refresh_token": "mock-rotation-new", "expires_in": 3600})
		case "/backend-api/wham/usage":
			m.asked++
			if m.atAnswer != nil {
				m.atAnswer()
			}
			switch m.usage {
			case "503":
				w.WriteHeader(503)
			case "deactivated":
				w.WriteHeader(401)
				io.WriteString(w, `{"error":{"code":"account_deactivated","message":"deactivated"}}`)
			default:
				io.WriteString(w, m.usage)
			}
		case "/oauth/revoke":
			m.revoked = append(m.revoked, r.FormValue("token"))
		default:
			t.Error("unexpected provider call", r.URL.Path)
		}
	})
	st := m.store
	makeExclusiveOwner(t, m.gatewayFixture)
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	st.SetClock(func() time.Time { return time.Now().Add(-8 * 24 * time.Hour) })
	id, err := st.CreateExclusive(store.ExclusiveInput{Line: fakeProfile, ValidDays: 7}, "platform")
	ok(err)
	ok(st.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: "example@example.test", ChatGPTAccountID: "ws-1", ChatGPTUserID: "user-demo", PlanType: "plus", ATExpiresAt: time.Now().Add(time.Hour).Unix(), SourceKind: "login",
		Bundle: vault.TokenBundle{AccessToken: "mock-access-old", RefreshToken: "mock-rotation-old", ChatGPTAccountID: "ws-1"}}))
	ok(st.AssignExclusive(id, m.device.TenantID, "platform"))
	st.SetClock(time.Now)
	m.card = id
	m.pool, err = st.CreatePool("main", "", nil, "platform")
	ok(err)
	return m
}

func (m *moveFixture) path() string { return "/api/admin/exclusive/" + m.card }

func (m *moveFixture) begin(method string) map[string]any {
	m.t.Helper()
	return exclusiveRequest(m.t, m.gatewayFixture, "POST", m.path()+"/pool/start", adminLogin, map[string]any{"method": method, "poolId": m.pool, "dispatchMode": "share"}, 200)
}

func (m *moveFixture) finish(flow map[string]any, want string) map[string]any {
	m.t.Helper()
	if flow["method"] == "pkce" {
		exclusiveRequest(m.t, m.gatewayFixture, "POST", m.path()+"/pkce/complete", adminLogin, loginCallback(m.t, flow), 202)
	}
	return loginStatus(m.t, m.gatewayFixture, flow["flowId"], want)
}

// revocations runs the worker until the queues are empty.
func (m *moveFixture) revocations() []string {
	m.t.Helper()
	for {
		revoke := func(ctx context.Context, token string) error { return m.oauth.Revoke(ctx, token, "") }
		one, err := m.store.ProcessRevocation(m.t.Context(), func(ctx context.Context, token, _ string) error { return revoke(ctx, token) })
		if err != nil {
			m.t.Fatal(err)
		}
		two, err := m.store.ProcessLoginRevocation(m.t.Context(), revoke)
		if err != nil {
			m.t.Fatal(err)
		}
		if !one && !two {
			m.mu.Lock()
			defer m.mu.Unlock()
			slices.Sort(m.revoked)
			return m.revoked
		}
	}
}

func (m *moveFixture) state() (cards, accounts []any) {
	m.t.Helper()
	s := exclusiveRequest(m.t, m.gatewayFixture, "GET", "/api/state", adminLogin, nil, 200)
	cards, _ = s["exclusiveAccounts"].([]any)
	accounts, _ = s["accounts"].([]any)
	return cards, accounts
}

func TestMoveToPoolOverHTTP(t *testing.T) {
	for _, method := range []string{"pkce", "device"} {
		t.Run(method, func(t *testing.T) {
			m := newMoveFixture(t)
			cards, _ := m.state()
			if c := cards[0].(map[string]any); c["status"] != "expired" || c["canMove"] != true {
				t.Fatal(c)
			}
			flow := m.begin(method)
			out := m.finish(flow, "completed")
			cards, accounts := m.state()
			if len(cards) != 0 || len(accounts) != 1 {
				t.Fatal("not moved", len(cards), len(accounts))
			}
			a := accounts[0].(map[string]any)
			if a["id"] != out["accountId"] || a["email"] != "example@example.test" || a["planType"] != "plus" || a["poolIds"].([]any)[0] != m.pool || a["quota"] == nil || a["activeGrants"] != 0.0 {
				t.Fatal(a)
			}
			r := exclusiveRequest(t, m.gatewayFixture, "GET", "/api/account-deletions", adminLogin, nil, 200)["records"].([]any)[0].(map[string]any)
			if to := r["movedTo"].(map[string]any); r["id"] != m.card || to["accountId"] != a["id"] || to["poolName"] != "main" || r["serviceStartedAt"] == "" {
				t.Fatal(r)
			}
			if got := m.revocations(); !slices.Equal(got, []string{"mock-rotation-old"}) {
				t.Fatal("revoked", got)
			}
			// It is gone from the exclusive side, for every kind of request.
			start := map[string]any{"method": "pkce", "poolId": m.pool, "dispatchMode": "share"}
			exclusiveRequest(t, m.gatewayFixture, "POST", m.path()+"/pool/start", adminLogin, start, 404)
			exclusiveRequest(t, m.gatewayFixture, "POST", "/api/admin/exclusive", adminLogin, map[string]any{"line": fakeProfile}, 409)
			if method == "pkce" {
				// An answer that got lost is asked for again, not sent again.
				exclusiveRequest(t, m.gatewayFixture, "POST", m.path()+"/pkce/complete", adminLogin, loginCallback(t, flow), 202)
			}
			if _, accounts = m.state(); len(accounts) != 1 {
				t.Fatal("moved twice")
			}
		})
	}
}

func TestMoveRefusalsSayWhy(t *testing.T) {
	for name, c := range map[string]struct {
		token, usage, why string
		asked             int
		change            func(*moveFixture) // while OpenAI answers
	}{
		"free":                 {usage: strings.Replace(plusUsage, `"plus"`, `"free"`, 1), why: "这个账号现在是免费版。", asked: 1},
		"free says the login":  {token: demoToken("example@example.test", "free", "ws-1"), why: "这个账号现在是免费版。", asked: 1},
		"team":                 {usage: strings.Replace(plusUsage, `"plus"`, `"team"`, 1), why: "这个账号现在是 Team 套餐。", asked: 1},
		"unheard of":           {usage: strings.Replace(plusUsage, `"plus"`, `"<b>new</b>"`, 1), why: "这个账号现在不是 Plus 或 Pro。", asked: 1},
		"no plan anywhere":     {token: demoToken("example@example.test", "", "ws-1"), usage: strings.Replace(plusUsage, `"plan_type":"plus",`, "", 1), why: "暂时读不到套餐，请稍后再试", asked: 1},
		"unreadable":           {usage: "503", why: "暂时读不到套餐，请稍后再试", asked: 3},
		"deactivated":          {usage: "deactivated", why: "OpenAI 已停用这个账号", asked: 1},
		"another account":      {token: demoToken("other@example.test", "plus", "ws-1"), why: "登录的不是这个账号，请核对邮箱和工作区"},
		"another workspace":    {token: demoToken("example@example.test", "plus", "ws-2"), why: "登录的不是这个账号，请核对邮箱和工作区"},
		"answer about another": {usage: strings.Replace(plusUsage, "ws-1", "ws-2", 1), why: "登录的不是这个账号，请核对邮箱和工作区", asked: 1},
		"pool deleted meanwhile": {why: "这个号池已经不在了，请另选一个", asked: 1, change: func(m *moveFixture) {
			if err := m.store.DeletePool(m.pool, "platform"); err != nil {
				m.t.Error(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMoveFixture(t)
			flow := m.begin("pkce")
			if c.token != "" {
				m.token = c.token
			}
			if c.usage != "" {
				m.usage = c.usage
			}
			if c.change != nil {
				m.atAnswer = func() { c.change(m) }
			}
			before, err := m.store.Exclusive(m.card)
			if err != nil {
				t.Fatal(err)
			}
			out := m.finish(flow, "failed")
			if out["reason"] != "not_moved" || out["error"] != c.why || m.asked != c.asked {
				t.Fatal(out["reason"], out["error"], m.asked)
			}
			after, err := m.store.Exclusive(m.card)
			cards, accounts := m.state()
			if err != nil || before.EndsAt != after.EndsAt || before.TenantID != after.TenantID || len(cards) != 1 || len(accounts) != 0 {
				t.Fatal("the card changed", err)
			}
			// The login was for nothing, so it does not stay. The old one is not
			// this function's business.
			if got := m.revocations(); !slices.Equal(got, []string{"mock-rotation-new"}) {
				t.Fatal("revoked", got)
			}
			snap := exclusiveRequest(t, m.gatewayFixture, "GET", "/api/state", adminLogin, nil, 200)
			if raw, _ := json.Marshal(snap); !strings.Contains(string(raw), "example@example.test："+strings.SplitN(c.why, "<", 2)[0]) {
				t.Fatal("not in the log")
			}
			// It can be tried again.
			if c.change == nil {
				m.mu.Lock()
				m.token, m.usage = demoToken("example@example.test", "plus", "ws-1"), plusUsage
				m.mu.Unlock()
				m.finish(m.begin("pkce"), "completed")
			}
		})
	}
}

func TestMoveStartChecksFirst(t *testing.T) {
	m := newMoveFixture(t)
	f := m.gatewayFixture
	p := m.path() + "/pool/start"
	good := map[string]any{"method": "pkce", "poolId": m.pool, "dispatchMode": "share"}
	with := func(k string, v any) map[string]any {
		out := map[string]any{"method": "pkce", "poolId": m.pool, "dispatchMode": "share"}
		if out[k] = v; v == nil {
			delete(out, k)
		}
		return out
	}
	if err := f.store.CreateSession(f.sessionHash("tenant"), "tenant", f.device.TenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateSession(f.sessionHash("second-admin"), "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	f.call(t, p, good, 403) // no HTTPS
	exclusiveRequest(t, f, "POST", p, "", good, 401)
	exclusiveRequest(t, f, "POST", p, "tenant", good, 403)
	for _, bad := range []map[string]any{with("method", "import"), with("method", nil), with("poolId", nil), with("dispatchMode", "both"), with("dispatchMode", nil), with("maxShared", 3), with("password", "x")} {
		exclusiveRequest(t, f, "POST", p, adminLogin, bad, 400)
	}
	// What cannot work is said before anybody signs in.
	if out := exclusiveRequest(t, f, "POST", p, adminLogin, with("poolId", "pool_gone"), 409); out["error"] != "这个号池已经不在了，请另选一个" {
		t.Fatal(out)
	}
	// Clicked twice, in one window and by somebody else.
	first := exclusiveRequest(t, f, "POST", p, adminLogin, good, 200)
	if out := exclusiveRequest(t, f, "POST", p, adminLogin, good, 409); out["reason"] != "flow_busy" || out["flow"].(map[string]any)["flowId"] != first["flowId"] {
		t.Fatal(out)
	}
	if out := exclusiveRequest(t, f, "POST", p, "second-admin", good, 409); !strings.Contains(out["error"].(string), "另一会话正在授权") || out["flow"] != nil {
		t.Fatal(out)
	}
	exclusiveRequest(t, f, "POST", m.path()+"/pkce/start", "second-admin", map[string]any{}, 409)
	// The choice can be changed by starting over.
	again := with("method", "device")
	again["replaceFlowId"] = first["flowId"]
	second := exclusiveRequest(t, f, "POST", p, adminLogin, again, 200)
	if loginStatus(t, f, first["flowId"], "cancelled")["reason"] != "replaced" || second["userCode"] != "DEMO" {
		t.Fatal(second)
	}
	exclusiveRequest(t, f, "POST", flowPath+second["flowId"].(string)+"/cancel", adminLogin, map[string]any{}, 200)
	if cards, accounts := m.state(); len(cards) != 1 || len(accounts) != 0 {
		t.Fatal("a cancelled move did something")
	}

	// A card in use cannot be moved, whatever the page shows.
	id, err := f.store.CreateExclusive(store.ExclusiveInput{Email: "live@example.test", Password: "test-only-pw", TOTPSecret: "JBSWY3DPEHPK3PXP", Plan: "plus"}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	exclusiveRequest(t, f, "POST", "/api/admin/exclusive/"+id+"/pool/start", adminLogin, good, 409)
}

// The state can change while somebody signs in, and the server can go away.
func TestMoveWhileThingsChange(t *testing.T) {
	t.Run("signed out", func(t *testing.T) {
		m := newMoveFixture(t)
		flow := m.begin("pkce")
		m.atAnswer = func() {
			if err := m.endBrowserSession(m.sessionHash(adminLogin)); err != nil {
				t.Error(err)
			}
		}
		exclusiveRequest(t, m.gatewayFixture, "POST", m.path()+"/pkce/complete", adminLogin, loginCallback(t, flow), 202)
		m.flows.wg.Wait()
		if _, err := m.store.Exclusive(m.card); err != nil {
			t.Fatal("moved for somebody who had signed out", err)
		}
		if got := m.revocations(); !slices.Equal(got, []string{"mock-rotation-new"}) {
			t.Fatal("revoked", got)
		}
	})
	t.Run("deleted", func(t *testing.T) {
		m := newMoveFixture(t)
		flow := m.begin("pkce")
		confirmFixtureDeletion(t, m.gatewayFixture, m.card, adminLogin)
		if out := loginStatus(t, m.gatewayFixture, flow["flowId"], "cancelled"); out["reason"] != "target_changed" {
			t.Fatal(out)
		}
	})
	t.Run("restarted", func(t *testing.T) {
		m := newMoveFixture(t)
		flow := m.begin("pkce")
		s := New(m.store, m.oauth, m.coord, m.hub, Config{AdminKey: "test-admin"}) // knows of no flow
		t.Cleanup(func() { s.Shutdown(); s.Wait() })
		next := *m.gatewayFixture
		next.Server = s
		exclusiveRequest(t, &next, "GET", flowPath+flow["flowId"].(string), adminLogin, nil, 404)
		m.gatewayFixture = &next
		m.finish(m.begin("pkce"), "completed")
	})
}
