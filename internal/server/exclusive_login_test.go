package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type loginFixture struct {
	*gatewayFixture
	t      *testing.T
	usage  atomic.Pointer[string]                    // what OpenAI answers about the quota
	answer atomic.Pointer[func(http.ResponseWriter)] // instead of that
	reads  atomic.Int32
	mail   atomic.Pointer[string] // the mailbox
	inbox  string                 // its link
	reply  string
	header string
}

func newLoginFixture(t *testing.T) *loginFixture {
	f := &loginFixture{t: t, header: "something, client-login"}
	f.gatewayFixture = newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			f.reads.Add(1)
			if answer := f.answer.Load(); answer != nil {
				(*answer)(w)
				return
			}
			io.WriteString(w, *f.usage.Load())
		case "/oauth/token":
			if r.FormValue("refresh_token") != "device-rt-2" {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"invalid_grant"}`)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": f.token("plus", 10*24*time.Hour), "refresh_token": "server-rt-3", "expires_in": 864000})
		case "/oauth/revoke":
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(500)
		}
	})
	f.setUsage("plus", 10)
	box := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, *f.mail.Load()) }))
	t.Cleanup(box.Close)
	f.inbox, f.Server.inbox = box.URL+"/private-inbox-key", box.Client()
	f.setMail("", "")
	makeExclusiveOwner(t, f.gatewayFixture)
	return f
}

func (f *loginFixture) setUsage(plan string, used int) {
	s := fmt.Sprintf(`{"plan_type":%q,"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":%d},"secondary_window":{"limit_window_seconds":604800,"used_percent":5}}}`, plan, used)
	f.usage.Store(&s)
}

func (f *loginFixture) setMail(code, at string) {
	s := fmt.Sprintf(`{"data":{"address":"one@example.test","subject":"Your ChatGPT code","sent_at":%q,"code":%q}}`, at, code)
	f.mail.Store(&s)
}

// token is an access token for the card, as OpenAI would issue it.
func (f *loginFixture) token(plan string, valid time.Duration) string {
	claims, _ := json.Marshal(map[string]any{"email": "one@example.test", "exp": f.store.Now().Add(valid).Unix(), "https://api.openai.com/auth": map[string]string{
		"chatgpt_account_id": "ws-one", "chatgpt_user_id": "user-one", "chatgpt_plan_type": plan}})
	return "device-at." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
}

func (f *loginFixture) agentCall(path string, body any, want int) map[string]any {
	f.t.Helper()
	out := f.agentCallRaw(path, body, want)
	if strings.Contains(f.reply, "JBSWY3DPEHPK3PXP") {
		f.t.Fatalf("%s shows what must stay on the server", path)
	}
	return out
}

// agentCallRaw is for the one answer that may have the key of the two-step codes.
func (f *loginFixture) agentCallRaw(path string, body any, want int) map[string]any {
	f.t.Helper()
	method, buf := http.MethodGet, []byte(nil)
	if body != nil {
		method = http.MethodPost
		buf, _ = json.Marshal(body)
	}
	r, _ := http.NewRequest(method, f.agent.URL+"/agent/v1/"+path, bytes.NewReader(buf))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(featuresHeader, f.header)
	res, err := f.client.Do(r)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	f.reply = string(raw)
	if res.StatusCode != want || res.Header.Get("Cache-Control") != "no-store" {
		f.t.Fatalf("%s: want %d, got %d %s", path, want, res.StatusCode, raw)
	}
	if strings.Contains(f.reply, "private-inbox-key") {
		f.t.Fatalf("%s shows what must stay on the server: %s", path, raw)
	}
	var out map[string]any
	if err = json.Unmarshal(raw, &out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *loginFixture) sell(plan string) string {
	f.t.Helper()
	id := exclusiveRequest(f.t, f.gatewayFixture, "POST", "/api/admin/exclusive", "admin-session", map[string]any{"line": "one@example.test----test-only-pass----JBSWY3DPEHPK3PXP----" + f.inbox, "plan": plan}, 201)["id"].(string)
	exclusiveRequest(f.t, f.gatewayFixture, "POST", "/api/admin/exclusive/"+id+"/assign", "admin-session", map[string]any{"tenantId": f.device.TenantID}, 200)
	return id
}

func (f *loginFixture) only() map[string]any {
	f.t.Helper()
	return f.agentCall("state", nil, 200)["exclusiveAccounts"].([]any)[0].(map[string]any)
}

func TestSigningInOnAComputer(t *testing.T) {
	f := newLoginFixture(t)
	session := "admin-session"
	admin := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		return exclusiveRequest(t, f.gatewayFixture, method, path, session, body, want)
	}
	const settings = "/api/admin/client-login"
	if set := admin("GET", settings, nil, 200); set["mode"] != "off" || set["builtinRules"] != string(signin.BuiltinRules()) {
		t.Fatal("settings", set["mode"])
	}
	admin("PUT", settings, map[string]any{"mode": "all"}, 400)
	admin("PUT", settings, map[string]any{"rules": `{"submit":"("}`}, 400)
	insider := true
	if err := f.store.UpdateTenant(f.device.TenantID, store.TenantInput{Name: "Insider", MaxDevices: 3, UserKind: "exclusive", Insider: &insider}, "platform"); err != nil {
		t.Fatal(err)
	}
	if set := admin("PUT", settings, map[string]any{"mode": "test"}, 200); set["mode"] != "test" || set["insiders"] != 1.0 {
		t.Fatal(set["mode"], set["insiders"])
	}
	id := f.sell("plus")

	// An old client is told to update, a new one to sign in.
	header := f.header
	f.header = ""
	if card := f.only(); card["status"] != "update_required" {
		t.Fatal("old client", card)
	}
	f.agentCall("exclusive/login/start", map[string]any{"id": id}, 409)
	f.header = header
	state := f.agentCall("state", nil, 200)
	card := state["exclusiveAccounts"].([]any)[0].(map[string]any)
	if state["exclusiveClientLogin"] != true || card["login"] != "required" || card["status"] != "assigned" || state["grant"] != nil {
		t.Fatal("new client", state)
	}

	now := f.store.Now().UTC()
	f.setMail("111111", now.Add(-time.Hour).Format(time.RFC3339))
	start := f.agentCall("exclusive/login/start", map[string]any{"id": id}, 200)
	if start["email"] != "one@example.test" || start["plan"] != "plus" || start["mail"] != true || start["rules"] != nil || start["flow"] == "" {
		t.Fatal("start", start)
	}
	secret := func(field string, flow any, want int) any {
		t.Helper()
		return f.agentCall("exclusive/secret", map[string]any{"id": id, "field": field, "flow": flow}, want)["value"]
	}
	if secret("password", "", 200) != "test-only-pass" || len(secret("code", "", 200).(string)) != 6 {
		t.Fatal("secrets")
	}
	// Only a code that this sign-in asked for counts, and each of them once.
	if v := secret("mail", start["flow"], 200); v != "" {
		t.Fatal("gave an old code", v)
	}
	f.setMail("222222", now.Add(5*time.Second).Format(time.RFC3339))
	if v := secret("mail", start["flow"], 200); v != "222222" {
		t.Fatal("no code", v)
	}
	if v := secret("mail", start["flow"], 200); v != "" {
		t.Fatal("the same code again", v)
	}
	secret("mail", "sgn_other", 409)

	login := map[string]any{"id": id, "flow": start["flow"], "version": 1, "accessToken": f.token("plus", 240*time.Hour), "refreshToken": "device-rt-1"}
	broken := map[string]any{"id": id, "flow": start["flow"], "version": 1, "accessToken": f.token("plus", 240*time.Hour), "refreshToken": ""}
	f.agentCall("exclusive/login/result", broken, 400)
	f.agentCall("exclusive/login/result", map[string]any{"id": id, "flow": start["flow"], "fault": "network"}, 400)
	if r := f.agentCall("exclusive/login/result", login, 200); r["ok"] != true {
		t.Fatal("result", r)
	}
	state = f.agentCall("state", nil, 200)
	card = state["exclusiveAccounts"].([]any)[0].(map[string]any)
	if card["login"] != "device" || card["loginVersion"] != float64(1) || card["isCurrent"] != true || state["grant"].(map[string]any)["accountId"] != id {
		t.Fatal("after the sign-in", state)
	}

	// The stream delivers without tokens and allows a day without contact.
	c := dialV2(t, f.gatewayFixture)
	c.request(hub.AgentMessage{Type: "verify", Intent: "interactive"}, "verify_result")
	r := c.request(hub.AgentMessage{Type: "allocate"}, "verify_result")
	if r["decision"] != "active" || r["graceSeconds"] != float64(86400) || r["generation"] != float64(1) {
		t.Fatal("verdict", r)
	}
	m := activation(r)
	if a := c.request(m, "activated"); a["graceSeconds"] != float64(86400) {
		t.Fatal("activated", a)
	}
	push := c.read("token_push")
	if push["login"] != "device" || push["generation"] != float64(1) || push["accessToken"] != nil || push["refreshToken"] != nil || push["idToken"] != nil {
		t.Fatal("push", push)
	}
	delete(login, "flow")
	login["version"], login["refreshToken"], login["accessToken"] = 2, "device-rt-2", f.token("plus", 20*time.Minute)
	f.agentCall("exclusive/login/tokens", login, 200)
	c.read("grants_updated")
	if push = c.read("token_push"); push["generation"] != float64(2) || push["grantId"] != m.GrantID {
		t.Fatal("push after a renewal", push)
	}

	quota := map[string]any{"id": id, "plan": "plus", "quota": store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 25, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}}
	f.agentCall("exclusive/quota", quota, 200)
	if q := f.only()["quota"].([]any); q[0].(map[string]any)["remaining"] != float64(75) {
		t.Fatal("quota", q)
	}

	// The administrator asks: the computer that is there reads the quota.
	answer := make(chan map[string]any, 1)
	go func() { answer <- admin("POST", "/api/admin/exclusive/"+id+"/check", nil, 200) }()
	c.read("grants_updated")
	if wanted := f.agentCall("state", nil, 200)["exclusiveQuotaWanted"]; fmt.Sprint(wanted) != "["+id+"]" {
		t.Fatal("not asked", wanted)
	}
	quota["quota"] = store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 60, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}
	f.agentCall("exclusive/quota", quota, 200)
	if a := <-answer; a["quota"].([]any)[0].(map[string]any)["remaining"] != float64(40) || f.reads.Load() != 0 {
		t.Fatal("the server read by itself", a, f.reads.Load())
	}
	if f.agentCall("state", nil, 200)["exclusiveQuotaWanted"] != nil {
		t.Fatal("still asked")
	}

	// It renews by itself while it is there.
	own := admin("GET", "/api/state", nil, 200)["exclusiveAccounts"].([]any)[0].(map[string]any)["logins"].([]any)[0].(map[string]any)
	path := "/api/admin/exclusive/" + id + "/logins/" + own["id"].(string)
	admin("POST", path+"/renew", nil, 409)
	c.conn.CloseNow()
	for until := time.Now().Add(5 * time.Second); f.hub.IsOnline(f.device.ID) && time.Now().Before(until); {
		time.Sleep(10 * time.Millisecond)
	}

	// Away, the server reads with the uploaded login, and renews it only after
	// that has run out.
	if a := admin("POST", "/api/admin/exclusive/"+id+"/check", nil, 200); a["quota"].([]any)[0].(map[string]any)["remaining"] != float64(90) || f.reads.Load() != 1 {
		t.Fatal("no reading", a)
	}
	base := time.Now()
	f.store.SetClock(func() time.Time { return base.Add(30 * time.Minute) })
	if session = "later"; f.store.CreateSession(f.sessionHash(session), "platform", "", time.Hour) != nil {
		t.Fatal("no session")
	}
	admin("POST", "/api/admin/exclusive/"+id+"/check", nil, 409)
	admin("POST", path+"/renew", nil, 200)
	got := f.agentCall("exclusive/login/fetch", map[string]any{"id": id, "have": 2}, 200)
	if got["version"] != float64(3) || got["refreshToken"] != "server-rt-3" {
		t.Fatal("fetch", got["version"])
	}
	if got = f.agentCall("exclusive/login/fetch", map[string]any{"id": id, "have": 3}, 200); got["refreshToken"] != nil {
		t.Fatal("tokens again")
	}
	login["accessToken"], login["refreshToken"], login["version"] = f.token("plus", time.Hour), "device-rt-3", 3
	if r := f.agentCall("exclusive/login/tokens", login, 409); r["code"] != "login_outdated" {
		t.Fatal("overwrote a newer login", r)
	}

	f.agentCall("exclusive/login/lost", map[string]any{"id": id, "version": 3}, 200)
	if card = f.only(); card["login"] != "broken" {
		t.Fatal("lost", card)
	}
	admin("DELETE", path, nil, 200)
	admin("DELETE", path, nil, 404)
	if card = f.only(); card["login"] != "required" {
		t.Fatal("ended", card)
	}
	for _, private := range []string{"device-rt", "device-at", "test-only-", "private-inbox-key", "JBSWY"} {
		buf, _ := json.Marshal(admin("GET", "/api/state", nil, 200))
		if bytes.Contains(buf, []byte(private)) {
			t.Fatal("the console shows", private)
		}
	}
}

func TestWrongSubscription(t *testing.T) {
	f := newLoginFixture(t)
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	id := f.sell("plus")
	f.only()
	flow := f.agentCall("exclusive/login/start", map[string]any{"id": id}, 200)["flow"]
	login := map[string]any{"id": id, "flow": flow, "version": 1, "accessToken": f.token("free", 240*time.Hour), "refreshToken": "device-rt-1"}
	r := f.agentCall("exclusive/login/result", login, 200)
	if r["ok"] != false || r["fault"] != "plan" || r["outcome"] != "manual" {
		t.Fatal("sold plus, got free", r)
	}
	card, err := f.store.Exclusive(id)
	if err != nil || card.Status != "fault" || card.Fault != "plan" {
		t.Fatal(card.Status, err)
	}
	// Corrected, the card takes the login that fits.
	exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+id+"/profile", "admin-session", map[string]any{"password": "test-only-new"}, 200)
	login["accessToken"] = f.token("plus", 240*time.Hour)
	login["flow"] = f.agentCall("exclusive/login/start", map[string]any{"id": id}, 200)["flow"]
	if r = f.agentCall("exclusive/login/result", login, 200); r["ok"] != true {
		t.Fatal(r)
	}

	// The computer says that the subscription ended. The server looks itself.
	report := map[string]any{"id": id, "plan": "free", "quota": store.QuotaSnapshot{}}
	f.agentCall("exclusive/quota", report, 200)
	if card, _ = f.store.Exclusive(id); card.Status != "assigned" || f.reads.Load() != 1 || len(card.Quota) != 2 || card.QuotaError != "" {
		t.Fatal("believed the computer", card.Status, card.QuotaError, f.reads.Load())
	}
	f.agentCall("exclusive/quota", report, 200)
	if f.reads.Load() != 1 {
		t.Fatal("a computer makes the server ask again and again")
	}
	f.setUsage("free", 0)
	if err = f.coord.VerifyOwnPlan(t.Context(), id, f.device.ID); err != nil {
		t.Fatal(err)
	}
	if card, _ = f.store.Exclusive(id); card.Status != "fault" {
		t.Fatal("still sold as plus", card.Status)
	}
}

func TestSignInLimits(t *testing.T) {
	f := newLoginFixture(t)
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	id := f.sell("plus")
	f.only()
	var flow any
	for range 6 {
		flow = f.agentCall("exclusive/login/start", map[string]any{"id": id}, 200)["flow"]
	}
	f.agentCall("exclusive/login/start", map[string]any{"id": id}, 429)
	base := time.Now()
	f.store.SetClock(func() time.Time { return base.Add(signinTTL + time.Minute) })
	if r := f.agentCall("exclusive/secret", map[string]any{"id": id, "field": "mail", "flow": flow}, 409); r["code"] != "flow_missing" {
		t.Fatal(r)
	}
	// Someone who changes the password over an unencrypted link is stopped.
	r := httptest.NewRequest("PATCH", "http://portal.example.test/api/admin/exclusive/"+id+"/profile", strings.NewReader(`{"password":"x"}`))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-session"})
	w := httptest.NewRecorder()
	f.Handler().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
}

// A computer keeps a login that it could not report, unless the server itself
// refuses that. So every last word has a code.
func TestLastWordOnASignInHasACode(t *testing.T) {
	f := newLoginFixture(t)
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	id := f.sell("plus")
	f.only()
	flow := f.agentCall("exclusive/login/start", map[string]any{"id": id}, 200)["flow"]
	login := func(id string, valid time.Duration) map[string]any {
		return map[string]any{"id": id, "flow": flow, "version": 1, "accessToken": f.token("plus", valid), "refreshToken": "device-rt-1"}
	}
	if r := f.agentCall("exclusive/login/result", login(id, -time.Hour), 400); r["code"] != "signin_refused" || r["error"] == "" {
		t.Fatal("tokens that have ended", r)
	}
	other := login(id, time.Hour)
	other["flow"] = "sgn_other"
	if r := f.agentCall("exclusive/login/result", other, 409); r["code"] != "flow_missing" {
		t.Fatal(r)
	}
	later := time.Now().Add(29 * 24 * time.Hour)
	f.store.SetClock(func() time.Time { return later })
	if r := f.agentCall("exclusive/login/result", login(id, 40*24*time.Hour), 409); r["code"] != "signin_refused" {
		t.Fatal("the service has ended", r)
	}
}

// A computer without a network reports days later that the plan is another one.
// That still settles the account, and nobody has to sign in once more for it.
func TestLateLoginWithAnotherPlan(t *testing.T) {
	f := newLoginFixture(t)
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	id := f.sell("plus")
	f.only()
	flow := f.agentCall("exclusive/login/start", map[string]any{"id": id}, 200)["flow"]
	late := time.Now().Add(9 * 24 * time.Hour)
	f.store.SetClock(func() time.Time { return late })
	r := f.agentCall("exclusive/login/result", map[string]any{"id": id, "flow": flow, "version": 1, "accessToken": f.token("free", 20*24*time.Hour), "refreshToken": "device-rt-1"}, 200)
	if r["ok"] != false || r["fault"] != "plan" || r["outcome"] == "" {
		t.Fatal(r)
	}
	if card, err := f.store.Exclusive(id); err != nil || card.Fault != "plan" {
		t.Fatalf("%+v %v", card, err)
	}
}
