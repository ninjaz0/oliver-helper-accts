package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// The address counts when a sign-in begins. Once OpenAI has accepted it, the
// result is stored from wherever it comes: clients drop a login that is refused.
func TestOnlyTheStartOfASigninIsRefused(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	user := e.customer("one")
	e.must(e.st.SetClientLogin(store.ClientLoginOn, "platform"))
	card, err := e.st.CreateExclusive(store.ExclusiveInput{Email: "one@example.test", Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", Plan: "plus", ValidDays: 28}, "platform")
	e.must(err)
	e.must(e.st.AssignExclusive(card, user, "platform"))
	dev, _, token, err := e.st.LoginDevice("one", ipPassword, "one", "windows", "amd64", "one", store.AppInfo{})
	e.must(err)
	d := &ipDev{id: dev.ID, tenant: user, card: card, ip: ipCN, send: make(chan hub.ServerMessage, 1)}
	call := func(path string, body map[string]any) (int, map[string]any) {
		t.Helper()
		method, raw := "GET", []byte(nil)
		if body != nil {
			method = "POST"
			raw, _ = json.Marshal(body)
		}
		r := httptest.NewRequest(method, "/agent/v1/"+path, bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(featuresHeader, featureClientLogin)
		w := httptest.NewRecorder()
		e.s.Handler().ServeHTTP(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	if code, out := call("state", nil); code != 200 {
		t.Fatal(code, out)
	}
	e.rules(store.IPPause, store.IPPause)
	e.sample(d)
	if code, out := call("exclusive/login/start", map[string]any{"id": card}); code != 409 || out["code"] != "ip_paused" || out["flow"] != nil {
		t.Fatal("from a listed country", code, out)
	}
	e.src.score = map[string]int{ipUS: 90, ipUS2: 41}
	for _, ip := range []string{ipUS, ipUS2} {
		if _, err := e.s.lookUpIP(t.Context(), netip.MustParseAddr(ip)); err != nil {
			t.Fatal(err)
		}
	}
	d.ip = ipUS2
	e.sample(d)
	if code, out := call("exclusive/login/start", map[string]any{"id": card}); code != 409 || out["code"] != "ip_paused" || out["flow"] != nil {
		t.Fatal("with a low score", code, out)
	}
	d.ip = ipUS
	e.sample(d)
	code, start := call("exclusive/login/start", map[string]any{"id": card})
	if code != 200 || start["flow"] == nil {
		t.Fatal(code, start)
	}
	// The proxy goes away while the page of OpenAI is open.
	d.ip = ipCN
	e.sample(d)
	claims, _ := json.Marshal(map[string]any{"email": "one@example.test", "exp": e.now().Add(240 * time.Hour).Unix(), "https://api.openai.com/auth": map[string]string{
		"chatgpt_account_id": "ws-one", "chatgpt_user_id": "user-one", "chatgpt_plan_type": "plus"}})
	code, out := call("exclusive/login/result", map[string]any{"id": card, "flow": start["flow"], "version": 1,
		"accessToken": "at." + base64.RawURLEncoding.EncodeToString(claims) + ".sig", "refreshToken": "device-rt-1"})
	if code != 200 || out["ok"] != true {
		t.Fatal("the login is lost", code, out)
	}
}

// Whoever goes on is not asked, and does not wait for an answer either.
func TestGoingOnDoesNotWait(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.rules(store.IPOff, store.IPPause)
	e.must(e.st.ContinueIPSignin(store.IPContinue{DeviceID: d.id, TenantID: d.tenant, CardID: d.card, Addr: netip.MustParseAddr(ipUS2), Actor: "user"}, 41, 60))
	e.sample(d) // nothing is known about this address
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("waits")
	}
}

// The question is for one user and for half an hour, and it rests on an answer
// that is recent.
func TestSigninQuestionIsPrivateAndEnds(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d, stranger := e.waiting("one"), e.computer("stranger")
	stranger.ip = ipUS2
	e.src.score = map[string]int{ipUS: 41, ipUS2: 90}
	e.rules(store.IPOff, store.IPPause)
	e.sample(d)
	if got, _ := e.asksToSignIn(d, d.card); got == "" {
		t.Fatal("not refused")
	}
	asks := func(by *ipDev) any {
		t.Helper()
		all, _ := e.user(by, "GET", "/api/state", "", 200)["ipPaused"].(map[string]any)
		return all[d.id]
	}
	if asks(d) == nil || asks(stranger) != nil {
		t.Fatal(asks(d), asks(stranger))
	}
	e.clock.Add((ipSigninAskLife + time.Second).Milliseconds())
	if asks(d) != nil {
		t.Fatal("does not end")
	}
	// The address has got better since the old answer.
	e.checked("")
	d.session = ""
	e.src.score[ipUS] = 90
	e.sample(d)
	if got, _ := e.asksToSignIn(d, d.card); got != "" || len(e.src.asked()) != 2 {
		t.Fatal("refused for an old answer", got, e.src.asked())
	}
}

// A computer that keeps changing its address does not use up the quota.
func TestFourthAddressHasToSettle(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.rules(store.IPOff, store.IPPause)
	for n, ip := range []string{"8.8.8.1", "8.8.8.2", "8.8.8.3", "8.8.8.4"} {
		d.ip = ip
		e.sample(d)
		e.must(e.st.RecordClientPresence(d.id, "clean"))
		if waits := e.s.holdBackIP(d.id, d.conn); waits != (n < 3) {
			t.Fatal(ip, "waits:", waits)
		}
	}
}
