package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestHiddenExclusiveEndpoints(t *testing.T) {
	f := newLoginFixture(t)
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateSession(f.sessionHash("owner"), "tenant", f.device.TenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	id := f.sell("plus")
	if f.only()["email"] != "one@example.test" {
		t.Fatal("default visibility")
	}
	patch := func(hidden bool) {
		exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+id+"/profile", "admin-session", map[string]any{"hideInfo": hidden}, 200)
	}
	patch(true)
	safe := func(path string, v any) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"one@example.test", "test-only-pass", "JBSWY3DPEHPK3PXP", "private-inbox-key"} {
			if strings.Contains(string(raw), s) {
				t.Fatalf("private field in %s", path)
			}
		}
	}
	req := map[string]string{"id": id}
	if f.only()["status"] != "update_required" {
		t.Fatal("legacy client needs update")
	}
	safe("legacy", f.reply)
	safe("start", f.agentCall("exclusive/login/start", req, 409))
	f.header += ",hidden-info"
	a := f.only()
	alias, _ := a["email"].(string)
	if !strings.HasPrefix(alias, "独享账号 ") || a["hideInfo"] != true || a["status"] != "assigned" {
		t.Fatal("missing alias or login")
	}
	for _, path := range []string{"/api/state", "/api/shop", "/api/shop/orders", "/api/shop/gifts", "/api/shop/teams", "/api/wallet", "/api/invite", "/api/announcements", "/api/badges", "/api/swap-requests", "/api/auth/sessions"} {
		safe(path, exclusiveRequest(t, f.gatewayFixture, "GET", path, "owner", nil, 200))
	}
	safe("state", f.agentCall("state", nil, 200))
	secret := func(field string, flow any, status int) any {
		out := f.agentCall("exclusive/secret", map[string]any{"id": id, "field": field, "flow": flow}, status)
		if status != 200 {
			safe(field, out)
		}
		return out["value"]
	}
	for _, field := range []string{"password", "code"} {
		secret(field, "", 403)
		secret(field, "wrong", 403)
	}
	closed := f.agentCall("exclusive/login/start", req, 200)["flow"]
	safe("close", f.agentCall("exclusive/login/close", map[string]any{"id": id, "flow": closed}, 200))
	secret("password", closed, 403)
	secret("mail", closed, 409)
	start := f.agentCall("exclusive/login/start", req, 200)
	if start["hideInfo"] != true || start["email"] != "one@example.test" {
		t.Fatal("missing login data")
	}
	flow := start["flow"]
	secret("mail", flow, 200)
	safe("mail", f.reply)
	secret("visit", flow, 409)
	if secret("password", flow, 200) != "test-only-pass" || len(secret("code", flow, 200).(string)) != 6 {
		t.Fatal("automatic sign-in")
	}
	secret("password", "", 403)
	safe("result", f.agentCall("exclusive/login/result", map[string]any{"id": id, "flow": flow, "version": 1, "accessToken": f.token("plus", time.Hour*24*10), "refreshToken": "device-rt-2"}, 200))
	secret("password", flow, 403)
	safe("current", f.agentCall("exclusive/current", req, 200))
	safe("state with grant", f.agentCall("state", nil, 200))
	if a = f.only(); a["email"] != alias || a["login"] != "device" {
		t.Fatal("lost alias or login")
	}
	safe("portal current", exclusiveRequest(t, f.gatewayFixture, "POST", "/api/exclusive/current", "owner", map[string]any{"id": id, "deviceId": f.device.ID}, 200))
	safe("portal auto", exclusiveRequest(t, f.gatewayFixture, "PUT", "/api/exclusive/auto-switch", "owner", map[string]any{"enabled": false}, 200))
	status, _, body := agentDo(t, &usageEnv{gatewayFixture: f.gatewayFixture}, f.client, "PUT", "/agent/v1/exclusive/auto-switch", []byte(`{"enabled":false}`), nil)
	if status != 200 {
		t.Fatal(status)
	}
	safe("auto", string(body))
	safe("quota", f.agentCall("exclusive/quota", map[string]any{"id": id, "plan": "plus", "quota": store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 25, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}}, 200))
	safe("refresh", f.agentCall("exclusive/refresh", req, 200))
	safe("tokens", f.agentCall("exclusive/login/tokens", map[string]any{"id": id, "version": 2, "accessToken": f.token("plus", 240*time.Hour), "refreshToken": "device-rt-next"}, 200))
	safe("fetch", f.agentCall("exclusive/login/fetch", map[string]any{"id": id, "have": 2}, 200))
	c := dialV2(t, f.gatewayFixture)
	safe("verify", c.request(hub.AgentMessage{Type: "verify", Intent: "interactive"}, "verify_result"))
	verdict := c.request(hub.AgentMessage{Type: "allocate"}, "verify_result")
	safe("allocate", verdict)
	safe("activate", c.request(activation(verdict), "activated"))
	push := c.read("token_push")
	safe("stream", push)
	if push["email"] != alias {
		t.Fatal("push name")
	}
	c.conn.CloseNow()
	f.header = "client-login"
	if a = f.only(); a["login"] != "device" || a["status"] != "update_required" || a["loginVersion"] != float64(2) || a["isCurrent"] == true {
		t.Fatal("legacy client would lose the login")
	}
	f.header += ",hidden-info"
	patch(false)
	if a = f.only(); a["email"] != "one@example.test" || a["login"] != "device" {
		t.Fatal("restore")
	}
	patch(true)
	safe("lost", f.agentCall("exclusive/login/lost", map[string]any{"id": id, "version": 2}, 200))
}

func TestHiddenShopAndSupport(t *testing.T) {
	f := newClientShop(t)
	f.fund(t, 10000)
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	id := f.boss.do("POST", "/api/admin/exclusive", map[string]any{"line": fakeProfile, "plan": "plus", "hideInfo": true}, 201)["id"].(string)
	product := f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": "Plus", "effect": "exclusive", "plan": "plus", "price": 1000, "listed": true, "rebateBp": -1}, 200)["id"]
	order := f.user.do("POST", "/api/shop/orders", map[string]any{"productId": product, "price": 1000, "idem": idem()}, 200)
	check := func(result any) {
		t.Helper()
		raw, _ := json.Marshal(result)
		for _, v := range []string{"example@example.test", "test-only-", "JBSWY3DPEHPK3PXP"} {
			if strings.Contains(string(raw), v) {
				t.Fatal("profile in shop reply")
			}
		}
	}
	check(order)
	if order["status"] != "active" {
		t.Fatal("not delivered")
	}
	for _, result := range []map[string]any{f.user.do("GET", "/api/shop/orders", nil, 200), f.pc.do("GET", "/agent/v1/shop", nil, 200, "")} {
		check(result)
		if result["orders"].([]any)[0].(map[string]any)["cardEmail"] != store.ExclusiveAlias(id) {
			t.Fatal("wrong account")
		}
	}
	renew := f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": "续期", "price": 100, "effect": "exclusive_renew", "plan": "plus", "days": 28, "listed": true, "rebateBp": -1}, 200)["id"]
	check(f.pc.do("GET", "/agent/v1/state", nil, 200, ""))
	check(f.pc.do("POST", "/agent/v1/shop/orders", map[string]any{"productId": renew, "parentId": order["id"], "price": 100, "proof": f.pc.proof, "idem": idem()}, 200, ""))
	check(f.user.do("GET", "/api/shop/orders", nil, 200))
	check(f.user.do("POST", "/api/shop/orders/"+order["id"].(string)+"/help", map[string]string{"text": "请检查"}, 200))
}

func TestHiddenUsageViews(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	makeExclusiveOwner(t, e.gatewayFixture)
	id, err := e.store.CreateExclusive(store.ExclusiveInput{Line: fakeProfile, HideInfo: true}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	err = e.store.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: "example@example.test", PlanType: "pro", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: time.Now().Add(time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "private-at", RefreshToken: "private-rt", ChatGPTAccountID: id}, SourceKind: "login", Actor: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.store.AssignExclusive(id, e.tenant, "platform"); err != nil {
		t.Fatal(err)
	}
	state := e.call(t, "/agent/v1/state", nil, 200)
	config := usageConfig(t, e, e.primary())
	event := usageEvent(t, dedupKey(t, config), "resp-private", state["grant"].(map[string]any)["id"].(string), time.Now().UnixMilli())
	postBatch(t, e, e.primary(), usage.UsageBatchRequest{KeyVersion: config.KeyVersion, Events: []usage.WireUsageEvent{event}}, 200)
	session := e.tenantSession(t, e.tenant)
	for _, path := range []string{"breakdown?by=account", "report?by=account&tz=UTC", "summary", "series", "devices"} {
		raw, _ := json.Marshal(e.web(t, session, "GET", "/api/usage/"+path, 200))
		if strings.Contains(string(raw), "example@example.test") || (strings.Contains(path, "by=account") && !strings.Contains(string(raw), store.ExclusiveAlias(id))) {
			t.Fatal("usage display", path)
		}
	}
}

func TestHiddenGiftAndTeamDelivery(t *testing.T) {
	f := newShopServer(t)
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two", "three"} {
		f.boss.do("POST", "/api/admin/exclusive", map[string]any{"line": strings.Replace(fakeProfile, "example@", name+"@", 1), "plan": "plus", "hideInfo": true}, 201)
	}
	product := f.plus(6800)
	f.fund(50000)
	f.openGifts(2)
	f.teamOffer(product, nil, 200)
	f.openTeams(2)
	check := func(reply map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(reply)
		if err != nil || strings.Contains(string(raw), "@example.test") || strings.Contains(string(raw), "test-only-") || strings.Contains(string(raw), "JBSWY3DPEHPK3PXP") {
			t.Fatal("profile in gift or team response")
		}
		return reply
	}
	recipient := f.at(t, "198.51.100.33")
	gift := check(f.user.do("POST", "/api/shop/gifts", f.gift(product, 6800), 200))
	check(recipient.do("POST", "/api/auth/register", map[string]any{"username": "recipient", "password": "demo-password", "gift": gift["code"]}, 200))
	check(f.user.do("GET", "/api/shop/gifts", nil, 200))
	member := f.at(t, "198.51.100.34")
	team := check(f.user.do("POST", "/api/shop/teams", teamBody(product, 6100, ""), 200))
	code := team["code"].(string)
	check(member.do("POST", "/api/auth/register", map[string]any{"username": "member", "password": "demo-password", "team": code}, 200))
	tenant := member.do("GET", "/api/state", nil, 200)["tenantId"].(string)
	f.boss.do("POST", "/api/admin/shop/wallets/"+tenant+"/adjust", map[string]any{"cash": 7000, "reason": "test", "idem": idem()}, 200)
	check(member.do("POST", "/api/shop/teams/look", map[string]any{"code": code}, 200))
	check(member.do("POST", "/api/shop/teams", teamBody(product, 6100, code), 200))
	names := map[string]bool{}
	for _, user := range []*browser{recipient, f.user, member} {
		check(user.do("GET", "/api/shop/teams", nil, 200))
		orders := check(user.do("GET", "/api/shop/orders", nil, 200))["orders"].([]any)
		if len(orders) != 1 {
			t.Fatal("missing order")
		}
		order := orders[0].(map[string]any)
		name, _ := order["cardEmail"].(string)
		if order["status"] != "active" || !strings.HasPrefix(name, "独享账号 ") || names[name] {
			t.Fatal("missing or duplicate account name")
		}
		names[name] = true
		check(user.do("GET", "/api/state", nil, 200))
	}
}

func TestHiddenMailVisit(t *testing.T) {
	f := newMailFixture(t, false)
	useWebsites(t, inbox.Website{ID: "second", Name: "样例二站", Method: inbox.Visit, Rules: mailsite.Site{URL: "https://codes.example.test/", Line: "#line", Submit: "#s", Code: "#c"}})
	exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", map[string]any{"mailSource": "second", "hideInfo": true}, 200)
	visit := func(status int) string {
		t.Helper()
		out, _ := f.agentCallRaw("exclusive/secret", map[string]any{"id": f.id, "field": "visit", "flow": f.flow}, status)["value"].(string)
		return out
	}
	f.header += ",hidden-info"
	f.start()
	f.ask("waits", true, "visit", "able")
	if list, _ := f.waits(""); len(list) != 1 || strings.Contains(f.reply, `"visit":true`) {
		t.Fatal("unprotected client must ask the administrator")
	}
	visit(409)
	f.header += ",covered-mail"
	f.start()
	visit(409)
	f.ask("waits", true, "visit", "able")
	f.at(mailSilence + time.Second)
	visit(409)
	f.ask("waits", true, "visit", "failed")
	visit(409)
	f.start()
	f.ask("waits", true, "visit", "able")
	if strings.Contains(f.reply, "codes.example") || !strings.Contains(f.reply, `"visit":true`) {
		t.Fatal("covered visit not offered")
	}
	if list, _ := f.waits(""); len(list) != 0 {
		t.Fatal("asked administrator early")
	}
	for i := range mailVisits {
		if i == 1 {
			f.signins.end(func(string, signinFlow) bool { return true })
			f.ask("waits", true, "visit", "able")
		}
		var job mailsite.Job
		if json.Unmarshal([]byte(visit(200)), &job) != nil || !job.HideInfo || job.Email != "one@example.test" || job.Password != "test-only-pass" || job.Secret != "JBSWY3DPEHPK3PXP" {
			t.Fatal("missing login fields")
		}
	}
	visit(409)
	f.ask("waits", true, "visit", "failed")
	if list, _ := f.waits(""); len(list) != 1 {
		t.Fatal("no administrator fallback")
	}
	f.agentCall("exclusive/secret", map[string]any{"id": f.id, "field": "visit", "flow": f.flow}, 409)
	f.enter("123456", 200)
	if code, _ := f.ask("waits", true, "visit", "able"); code != "123456" {
		t.Fatal("missing code")
	}
	f.at(store.ExclusiveSigninWindow + time.Minute)
	for _, field := range []string{"code", "password"} {
		f.agentCall("exclusive/secret", map[string]any{"id": f.id, "field": field, "flow": f.flow}, 403)
	}
}

func TestHiddenExpiredSecondMailVisit(t *testing.T) {
	f := newMailFixture(t, false)
	useWebsites(t, inbox.Website{ID: "second", Name: "样例二站", Method: inbox.Visit, Rules: mailsite.Site{URL: "https://codes.example.test/", Line: "#line", Submit: "#s", Code: "#c"}})
	exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", map[string]any{"mailSource": "second", "hideInfo": true}, 200)
	f.header += ",hidden-info,covered-mail"
	f.at(0)
	f.start()
	visit := map[string]any{"id": f.id, "field": "visit", "flow": f.flow}
	f.ask("waits", true, "visit", "able")
	f.agentCallRaw("exclusive/secret", visit, 200)
	f.at(35 * time.Second)
	f.ask("waits", true, "visit", "failed")
	f.enter("123456", 200)
	if code, _ := f.ask("waits", true, "visit", "able"); code != "123456" {
		t.Fatal("first code")
	}
	// A new request may still be waiting after the original visit expires.
	f.at(store.MailVisitWindow - time.Second)
	f.ask("waits", true, "visit", "able")
	f.at(store.MailVisitWindow)
	f.agentCallRaw("exclusive/secret", visit, 409)
	if !strings.Contains(f.reply, "no_visit") {
		t.Fatal("visit should end without closing login")
	}
	f.ask("waits", true, "visit", "able")
	if strings.Contains(f.reply, `"visit":true`) {
		t.Fatal("offered an expired visit")
	}
	if list, _ := f.waits(""); len(list) != 1 {
		t.Fatal("no administrator fallback")
	}
	f.enter("654321", 200)
	if code, _ := f.ask("waits", true); code != "654321" {
		t.Fatal("second code")
	}
}

func TestHiddenLoginRestart(t *testing.T) {
	f := newMailFixture(t, false)
	f.base = f.base.Truncate(time.Millisecond)
	f.at(time.Second)
	f.header += ",hidden-info,covered-mail"
	exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", map[string]any{"hideInfo": true}, 200)
	f.start()
	f.ask("waits", true, "passwordRefused", true)
	reset := func() { f.signins.end(func(string, signinFlow) bool { return true }) }
	reset()
	secret := func(field string, want int) {
		t.Helper()
		f.agentCall("exclusive/secret", map[string]any{"id": f.id, "field": field, "flow": f.flow}, want)
	}
	secret("password", 200)
	f.at(31 * time.Second)
	_, left := f.ask("waits", true, "passwordRefused", true)
	f.signins.mu.Lock()
	start := f.signins.open[f.device.ID].start
	f.signins.mu.Unlock()
	if !start.Equal(f.base.Truncate(time.Second).Add(2 * time.Second)) {
		t.Fatal("restart must exclude mail from the login's first second")
	}
	if list, _ := f.waits(""); len(list) != 1 || left != mailWaitTime-30*time.Second {
		t.Fatal("lost wait or extended deadline", left)
	}
	f.enter("123456", 200)
	if code, _ := f.ask("waits", true, "passwordRefused", true); code != "123456" {
		t.Fatal("no code")
	}
	reset()
	f.agentCall("exclusive/login/close", map[string]any{"id": f.id, "flow": f.flow}, 200)
	secret("password", 403)
	secret("mail", 409)
	f.start()
	f.ask("waits", true, "passwordRefused", true)
	reset()
	f.ask("waits", true, "passwordRefused", true)
	f.agentCall("exclusive/login/result", map[string]any{"id": f.id, "flow": f.flow, "fault": "mail", "passwordRefused": true}, 409)
	if card, err := f.store.Exclusive(f.id); err != nil || card.Fault != "" {
		t.Fatal("interrupted mail wait blamed the account", err)
	}
}
