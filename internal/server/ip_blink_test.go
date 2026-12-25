package server

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// newcomer is a computer that has never used an account. Its card wants a
// sign-in on the computer itself.
type newcomer struct {
	*ipEnv
	d     *ipDev
	token string
}

func newNewcomer(t *testing.T) *newcomer {
	t.Helper()
	e := newIPEnv(t)
	user := e.customer("one")
	e.must(e.st.SetClientLogin(store.ClientLoginOn, "platform"))
	card, err := e.st.CreateExclusive(store.ExclusiveInput{Email: "one@example.test", Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", Plan: "plus", ValidDays: 28}, "platform")
	e.must(err)
	e.must(e.st.AssignExclusive(card, user, "platform"))
	dev, _, token, err := e.st.LoginDevice("one", ipPassword, "one", "windows", "amd64", "one", store.AppInfo{})
	e.must(err)
	n := &newcomer{e, &ipDev{id: dev.ID, tenant: user, card: card, ip: ipUS, send: make(chan hub.ServerMessage, 1)}, token}
	n.want("state", nil, 200)
	return n
}

func (n *newcomer) want(path string, body any, status int) map[string]any {
	n.Helper()
	method, raw := "GET", []byte(nil)
	if body != nil {
		method = "POST"
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, "/agent/v1/"+path, bytes.NewReader(raw))
	r.Header.Set("Authorization", "Bearer "+n.token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(featuresHeader, featureClientLogin+","+featureIPPause)
	w := httptest.NewRecorder()
	n.s.Handler().ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != status {
		n.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
	return out
}

func (n *newcomer) start(status int) map[string]any {
	n.Helper()
	return n.want("exclusive/login/start", map[string]any{"id": n.d.card}, status)
}

func (n *newcomer) secret(flow any, field string, status int) map[string]any {
	n.Helper()
	body := map[string]any{"id": n.d.card, "field": field}
	if flow != nil {
		body["flow"] = flow
	}
	return n.want("exclusive/secret", body, status)
}

// from has the computer use an address for a while.
func (n *newcomer) from(ip string, d time.Duration) {
	n.Helper()
	n.d.ip = ip
	for ; d > 0; d -= 5 * time.Second {
		n.sample(n.d)
	}
}

// A proxy that changes its node goes without for a moment. A sign-in under way
// waits for half a minute and gets nothing meanwhile.
func TestSigninSitsOutABlink(t *testing.T) {
	t.Parallel()
	n := newNewcomer(t)
	n.rules(store.IPPause, store.IPObserve)
	n.from(ipUS, 5*time.Second)
	flow := n.start(200)["flow"]
	why := func(want string) {
		t.Helper()
		got, _ := n.want("state", nil, 200)["ipSignin"].(map[string]any)
		if text, _ := got["text"].(string); got == nil || text != want || want != "" && (got["rule"] != "region" || got["canContinue"] != nil) {
			t.Fatal("the client hears", got)
		}
	}
	why("")
	for range 2 {
		n.from(ipCN, 5*time.Second)
		for range 5 {
			for _, field := range []string{"password", "code", "mail"} {
				if out := n.secret(flow, field, 409); out["code"] != "ip_wait" || out["error"] != "当前 IP 在中国大陆，换到支持的地区后自动继续登录" || out["value"] != nil {
					t.Fatal(field, out)
				}
			}
			// Nothing is put on this computer, and nobody else is put off.
			if out := n.want("exclusive/current", map[string]any{"id": n.d.card}, 409); out["code"] != "ip_paused" {
				t.Fatal(out)
			}
			if out := n.secret(nil, "password", 409); out["code"] != "ip_paused" {
				t.Fatal(out)
			}
			n.from(ipCN, 5*time.Second)
		}
		// It goes on by itself, and the next time counts anew.
		n.from(ipUS, 5*time.Second)
		if out := n.secret(flow, "password", 200); out["value"] != "fake-password" {
			t.Fatal(out)
		}
		why("")
	}
	n.from(ipCN, 35*time.Second)
	out := n.secret(flow, "password", 409)
	if p, _ := out["ipPause"].(map[string]any); out["code"] != "ip_paused" || p["rule"] != "region" || p["text"] != "当前 IP 在中国大陆，换到支持的地区后再试" {
		t.Fatal("waits for ever", out)
	}
	why("当前 IP 在中国大陆，换到支持的地区后再试")
	n.from(ipUS, 5*time.Second)
	why("")
}

// The server starts again in the middle of a sign-in. What it says about that goes
// on, and it never says that nothing is wrong unless it knows.
func TestSigninIsRememberedAfterARestart(t *testing.T) {
	t.Parallel()
	const bad = "当前 IP 在中国大陆，换到支持的地区后再试"
	n := newNewcomer(t)
	n.rules(store.IPPause, store.IPObserve)
	says := func() any {
		t.Helper()
		got, told := n.want("state", nil, 200)["ipSignin"]
		if m, _ := got.(map[string]any); m["text"] != nil {
			return m["text"]
		}
		return told // that nothing is wrong
	}
	n.from(ipUS, 5*time.Second)
	if got := says(); got != false {
		t.Fatal("knows about a computer that does not sign in", got)
	}
	flow := n.start(200)["flow"]
	if got := says(); got != true {
		t.Fatal(got)
	}
	n.s.signins.end(func(string, signinFlow) bool { return true }) // all that it had in memory
	n.from(ipCN, 35*time.Second)
	if got := says(); got != bad {
		t.Fatal("after a restart", got)
	}
	if out := n.secret(flow, "password", 409); out["code"] != "ip_paused" {
		t.Fatal(out)
	}
	if got := says(); got != bad {
		t.Fatal(got)
	}
	n.from(ipUS, 5*time.Second)
	if got := says(); got != true {
		t.Fatal("does not say that it is over", got)
	}
	n.clock.Add(ipSigninTold.Milliseconds())
	if got := says(); got != false {
		t.Fatal("still knows", got)
	}
}

// The address may change at any moment while a request is judged. The sign-in
// gets what it wants or is put off, but it never ends for that.
func TestBlinkBeginsWhileItIsJudged(t *testing.T) {
	t.Parallel()
	for n := range 12 {
		n := n + 1
		e := newNewcomer(t)
		e.rules(store.IPPause, store.IPObserve)
		e.from(ipUS, 5*time.Second)
		flow := e.start(200)["flow"]
		e.clock.Add(5000)
		var left atomic.Int64 // nothing happens before it is set, or below zero
		reached := false
		e.st.SetClock(func() time.Time {
			if left.Add(-1) == 0 {
				reached = true
				e.d.ip = ipCN
				e.report(e.d)
			}
			return e.now()
		})
		raw, _ := json.Marshal(map[string]any{"id": e.d.card, "field": "password", "flow": flow})
		r := httptest.NewRequest("POST", "/agent/v1/exclusive/secret", bytes.NewReader(raw))
		w := httptest.NewRecorder()
		left.Store(int64(n))
		if refused := e.s.refuseSigninSecret(w, r, store.Device{ID: e.d.id, TenantID: e.d.tenant}); refused && !strings.Contains(w.Body.String(), "ip_wait") {
			t.Fatal("change number", n, w.Code, w.Body)
		}
		left.Store(0)
		if n == 1 && !reached {
			t.Fatal("nothing asks for the time")
		}
	}
}

// What the address prevents is no attempt. Only real ones count.
func TestRefusedStartsDoNotCount(t *testing.T) {
	t.Parallel()
	n := newNewcomer(t)
	n.rules(store.IPPause, store.IPPause)
	n.src.score = map[string]int{ipUS: 90}
	n.from(ipCN, 5*time.Second)
	for range 9 {
		if out := n.start(409); out["code"] != "ip_paused" {
			t.Fatal(out)
		}
	}
	_, err := n.s.lookUpIP(t.Context(), netip.MustParseAddr(ipUS))
	n.must(err)
	n.from(ipUS, 5*time.Second)
	for range 6 {
		n.start(200)
	}
	n.start(429)
	// Whoever has none left does not make the server ask about another address.
	n.from(ipUS2, 5*time.Second)
	n.start(429)
	if got := n.src.asked(); len(got) != 1 {
		t.Fatal("asked", got)
	}
}

// The client asks its user the same as the portal does, with everything that
// the answer needs. The answer names the line that was on screen.
func TestSigninQuestionReachesTheClient(t *testing.T) {
	t.Parallel()
	n := newNewcomer(t)
	n.rules(store.IPPause, store.IPPause)
	n.src.score = map[string]int{ipUS: 41}
	_, err := n.s.lookUpIP(t.Context(), netip.MustParseAddr(ipUS))
	n.must(err)
	n.from(ipUS, 5*time.Second)
	check := func(p map[string]any, line float64) map[string]any {
		t.Helper()
		if p["canContinue"] != true || p["cardId"] != n.d.card || p["rule"] != "score" || p["line"] != line || p["signin"] != true || p["heldAt"] == nil ||
			!strings.HasPrefix(p["title"].(string), "IP 评分 41，低于 ") || !strings.Contains(p["notice"].(string), "不补发、不退款") || strings.Contains(p["text"].(string), "网页") {
			t.Fatal(p)
		}
		return p
	}
	out := n.start(409)
	if out["code"] != "ip_paused" || !strings.Contains(out["error"].(string), "网页首页") {
		t.Fatal("clients up to 0.7.2 show", out)
	}
	p := check(out["ipPause"].(map[string]any), 60)
	state := n.want("state", nil, 200)
	if check(state["ipSignin"].(map[string]any), 60)["heldAt"] != p["heldAt"] || state["ipPause"] != nil {
		t.Fatal(state["ipSignin"], state["ipPause"])
	}
	answer := func(p map[string]any, status int) map[string]any {
		t.Helper()
		return n.want("ip/continue", map[string]any{"cardId": p["cardId"], "heldAt": p["heldAt"], "line": p["line"], "signin": true}, status)
	}
	// The administrator changes the line while the question is on screen.
	rules, err := n.st.IPRules()
	n.must(err)
	rules.Line = 50
	_, _, err = n.st.SetIPRules(rules, nil, "platform")
	n.must(err)
	if out := answer(p, 409); out["code"] != "ip_changed" {
		t.Fatal(out)
	}
	p = check(n.start(409)["ipPause"].(map[string]any), 50)
	answer(p, 200)
	if state := n.want("state", nil, 200)["ipSignin"]; state != nil {
		t.Fatal("still asks", state)
	}
	n.start(200)
}

// A line that has changed since is another question.
func TestGoingOnNamesTheLineOnScreen(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.src.score = map[string]int{ipUS: 41}
	e.rules(store.IPOff, store.IPPause)
	e.run(3 * time.Minute)
	e.want(d, "score")
	seen := func() map[string]any {
		return e.user(d, "GET", "/api/state", "", 200)["ipPaused"].(map[string]any)[d.id].(map[string]any)
	}
	answer := func(p map[string]any, line any, status int) {
		t.Helper()
		body := map[string]any{"deviceId": d.id, "cardId": p["cardId"], "heldAt": p["heldAt"]}
		if line != nil {
			body["line"] = line
		}
		raw, _ := json.Marshal(body)
		e.user(d, "POST", "/api/ip/continue", string(raw), status)
	}
	was := seen()
	rules, err := e.st.IPRules()
	e.must(err)
	rules.Line = 70
	_, _, err = e.st.SetIPRules(rules, nil, "platform")
	e.must(err)
	answer(was, was["line"], 409)
	answer(was, nil, 409) // an older page may still show the old one
	now := seen()
	if now["heldAt"] != was["heldAt"] || now["line"] != 70.0 {
		t.Fatal(was, now)
	}
	e.clock.Add(61_000)
	answer(now, nil, 200)
	waived, err := e.st.IPWaived(d.tenant, d.id, d.card)
	if err != nil || !waived {
		t.Fatal(waived, err)
	}
}

// The seconds of a paused computer count from the first time. However often its
// connection breaks, they end, and a computer that was off gets them as well.
func TestBrokenConnectionsDoNotProlongAPause(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.computer("one")
	e.rules(store.IPPause, store.IPOff)
	d.ip = ipCN
	e.run(3 * time.Minute)
	e.want(d, "region")
	dev := store.Device{ID: d.id, TenantID: d.tenant}
	g, err := e.st.GetActiveGrantForDevice(d.id)
	e.must(err)
	st, err := e.st.DispatchState(d.id)
	e.must(err)
	// connect returns when the login has to go, or nothing if the server ends
	// the connection without a word.
	connect := func() (by time.Time, ok bool) {
		t.Helper()
		id := e.hub.Register(d.id, make(chan hub.ServerMessage, 64), make(chan hub.CloseDirective, 1), func() {})
		r, ok := e.s.processFrame(t.Context(), dev, &agentStream{id: id}, hub.AgentMessage{Type: "verify", Intent: "resume", ReqID: "r", GrantID: g.ID, Mode: "share", DeviceSeq: st.Seq})
		if !ok {
			return by, false
		}
		if r.Decision != "active" || r.EndsAt != *r.VerifyBy {
			t.Fatalf("%+v", r)
		}
		by, err := time.Parse(time.RFC3339, r.EndsAt)
		e.must(err)
		return by, true
	}
	for range 2 { // the second time after an hour without a connection
		first, ok := connect()
		if left := first.Sub(e.now()); !ok || left < 9*time.Second || left > 10*time.Second {
			t.Fatal(first, ok, left)
		}
		for e.now().Before(first) {
			by, ok := connect()
			if ok && (!by.Equal(first) || first.Sub(e.now()) < ipShortLeast) || !ok && first.Sub(e.now()) >= ipShortLeast {
				t.Fatalf("%v before the end: until %v, answered %t", first.Sub(e.now()), by, ok)
			}
			e.clock.Add(700)
		}
		e.clock.Add(time.Hour.Milliseconds())
	}
	// Another pause has its own.
	if _, ok := connect(); !ok {
		t.Fatal("no answer")
	}
	e.clock.Add(8000)
	e.s.pushIP(d.id)
	if by, ok := connect(); !ok || by.Sub(e.now()) < 9*time.Second {
		t.Fatal("counts the last pause", by, ok)
	}
}
