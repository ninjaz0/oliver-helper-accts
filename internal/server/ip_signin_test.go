package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// asksToSignIn starts a sign-in to a card and lets the watch go on meanwhile. It
// returns why it was refused, or nothing.
func (e *ipEnv) asksToSignIn(d *ipDev, card string) (why string, took time.Duration) {
	e.Helper()
	stop, done, lookups := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-e.s.ip.wake:
				if err := e.s.watchIP(e.Context()); err != nil {
					e.Error(err)
				}
				select {
				case lookups <- struct{}{}: // one at a time, and it may hang
					go func() { defer func() { <-lookups }(); e.s.nextIPLookup(e.Context()) }()
				default:
				}
			}
		}
	}()
	w, from := httptest.NewRecorder(), time.Now()
	refused := e.s.refuseSignin(w, httptest.NewRequest("POST", "/agent/v1/exclusive/login/start", nil), store.Device{ID: d.id, TenantID: d.tenant}, card)
	took = time.Since(from)
	close(stop)
	<-done
	// Whatever is still asked ends before the test goes on, or with the test if
	// there is no answer.
	if ended := func() { lookups <- struct{}{} }; e.src.during == nil {
		ended()
	} else {
		e.Cleanup(ended)
	}
	if !refused {
		return "", took
	}
	var out struct{ Error, Code string }
	e.must(json.Unmarshal(w.Body.Bytes(), &out))
	if w.Code != 409 || out.Code != "ip_paused" || out.Error == "" {
		e.Fatal(w.Code, w.Body)
	}
	return out.Error, took
}

func (e *ipEnv) sample(d *ipDev) { e.Helper(); e.clock.Add(5000); e.report(d) }

// The page of OpenAI is not opened from a listed country, whatever the computer
// has already.
func TestSigninFromAListedCountry(t *testing.T) {
	t.Parallel()
	const why = "当前 IP 在中国大陆，换到支持的地区后再试"
	e := newIPEnv(t)
	d := e.computer("one")
	d.ip = ipCN
	e.rules(store.IPPause, store.IPObserve)
	e.sample(d)
	db, err := sql.Open("sqlite", e.main+"?_pragma=busy_timeout(5000)")
	e.must(err)
	defer db.Close()
	for _, local := range []string{"clean", "installed"} {
		e.must(e.st.RecordClientPresence(d.id, local))
		if got, took := e.asksToSignIn(d, d.card); got != why || took > 2*time.Second {
			t.Fatal(local, got, took)
		}
	}
	// It has signed in to another card with a client that does not know pauses.
	_, err = db.Exec(`INSERT INTO exclusive_logins(id,card_id,tenant_id,device_id,state,version,created_at,uploaded_at,enc_tokens) VALUES('l1',?,?,?,'active',1,0,0,x'00')`, d.card, d.tenant, d.id)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := e.st.IPDevice(t.Context(), d.id); err != nil || !info.OwnLogin {
		t.Fatal(info, err)
	}
	if got, _ := e.asksToSignIn(d, "exc_other"); got != why {
		t.Fatal("a second card", got)
	}
	if _, err := e.st.SetIPPass(d.tenant, 1, "platform"); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.asksToSignIn(d, d.card); got != "" {
		t.Fatal("refused in spite of a pass", got)
	}
}

// Without a sample it waits for one, but not for ever.
func TestSigninWaitsForASample(t *testing.T) {
	t.Parallel()
	t.Run("none", func(t *testing.T) {
		t.Parallel()
		e := newIPEnv(t)
		d := e.computer("one")
		e.rules(store.IPPause, store.IPPause)
		if got, took := e.asksToSignIn(d, d.card); got != "" || took < ipHoldBackWait || took > ipHoldBackWait+3*time.Second {
			t.Fatal(got, took)
		}
	})
	t.Run("late", func(t *testing.T) {
		t.Parallel()
		e := newIPEnv(t)
		d := e.computer("one")
		d.ip = ipCN
		e.rules(store.IPPause, store.IPPause)
		first := make(chan struct{})
		go func() { defer close(first); time.Sleep(time.Second); e.report(d) }()
		got, _ := e.asksToSignIn(d, d.card)
		<-first
		if !strings.Contains(got, "中国大陆") {
			t.Fatal(got)
		}
	})
}

func TestSigninWithALowScore(t *testing.T) {
	t.Parallel()
	const why = "当前 IP 评分 41，低于 60。换 IP，或在网页首页点「继续使用」后再上号"
	e := newIPEnv(t)
	d := e.computer("one")
	other := e.newCard(d.tenant, "second")
	second := e.join("two", d.tenant, d.card)
	stranger := e.computer("stranger")
	e.src.score = map[string]int{ipUS: 41, ipUS2: 18}
	e.rules(store.IPPause, store.IPPause)
	for _, x := range []*ipDev{d, second} {
		e.must(e.st.RecordClientPresence(x.id, "clean"))
	}
	fresh := func() { t.Helper(); e.sample(d); e.report(second) }
	ask := func() map[string]any {
		t.Helper()
		all, _ := e.user(d, "GET", "/api/state", "", 200)["ipPaused"].(map[string]any)
		p, _ := all[d.id].(map[string]any)
		return p
	}
	fresh()
	if got, took := e.asksToSignIn(d, d.card); got != why || took > 4*time.Second {
		t.Fatal(got, took)
	}
	if len(e.src.asked()) != 1 {
		t.Fatal("asked", e.src.asked())
	}
	p := ask()
	if p["signin"] != true || p["canContinue"] != true || p["cardId"] != d.card || p["title"] != "IP 评分 41，低于 60" ||
		p["notice"] != "继续使用后，如果账号被封，不补发、不退款。" || p["text"] != "当前 IP 评分 41，低于 60。换 IP 后再上号" {
		t.Fatal(p)
	}
	// The computer is not paused, and its client must not think so.
	e.want(d, "")
	resp := map[string]any{}
	e.must(e.s.addAgentIP(resp, httptest.NewRequest("GET", "/agent/v1/state", nil), store.Device{ID: d.id, TenantID: d.tenant}))
	if resp["ipPause"] != nil {
		t.Fatal(resp)
	}
	// A second try asks nobody again, and leaves the question on the page as it is.
	fresh()
	if got, _ := e.asksToSignIn(d, d.card); got != why || len(e.src.asked()) != 1 || ask()["heldAt"] != p["heldAt"] {
		t.Fatal(got, e.src.asked())
	}

	answer := func(by *ipDev, change map[string]any, status int) {
		t.Helper()
		body := map[string]any{"deviceId": d.id, "cardId": d.card, "heldAt": p["heldAt"], "signin": true}
		for k, v := range change {
			body[k] = v
		}
		raw, _ := json.Marshal(body)
		e.user(by, "POST", "/api/ip/continue", string(raw), status)
	}
	answer(d, map[string]any{"cardId": other}, 409)
	answer(d, map[string]any{"heldAt": 17}, 409)
	answer(d, map[string]any{"deviceId": second.id}, 409)
	answer(stranger, nil, 409)
	db, err := sql.Open("sqlite", e.main+"?_pragma=busy_timeout(5000)")
	e.must(err)
	defer db.Close()
	waivers := func() (n int) {
		t.Helper()
		e.must(db.QueryRow(`SELECT count(*) FROM ip_waivers`).Scan(&n))
		return n
	}
	if waivers() != 0 {
		t.Fatal("a wrong answer counts")
	}
	answer(d, nil, 200)
	answer(d, nil, 200) // the second click
	var device, card, tenant, name, ip, notice, actor string
	var score int
	e.must(db.QueryRow(`SELECT device_id,card_id,tenant_id,device_name,ip,score,notice,actor FROM ip_waivers`).Scan(&device, &card, &tenant, &name, &ip, &score, &notice, &actor))
	if waivers() != 1 || device != d.id || card != d.card || tenant != d.tenant || name == "" || ip != ipUS || score != 41 || actor == "" ||
		notice != "IP 评分 41，低于 60。继续使用后，如果账号被封，不补发、不退款。" {
		t.Fatal(device, card, tenant, name, ip, score, notice, actor)
	}
	if ask() != nil {
		t.Fatal("still asks")
	}
	fresh()
	if got, _ := e.asksToSignIn(d, d.card); got != "" {
		t.Fatal("refused although the user goes on", got)
	}
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("signed in, but the login is held back")
	}
	// It is about that computer and that card.
	if got, _ := e.asksToSignIn(d, other); got != why {
		t.Fatal("another card", got)
	}
	if got, _ := e.asksToSignIn(second, d.card); got != why {
		t.Fatal("another computer", got)
	}
	// The question goes with the address, and an old answer does not count.
	p = ask()
	if p["cardId"] != other {
		t.Fatal(p)
	}
	d.ip = "8.8.8.9"
	fresh()
	e.look()
	if ask() != nil {
		t.Fatal("asks about an address that is gone")
	}
	answer(d, map[string]any{"cardId": other}, 409)
	// Nor when the rule is off.
	d.ip = ipUS
	fresh()
	if got, _ := e.asksToSignIn(d, other); got != why {
		t.Fatal(got)
	}
	e.rules(store.IPPause, store.IPObserve)
	if ask() != nil {
		t.Fatal("asks without a rule")
	}
	if got, took := e.asksToSignIn(d, other); got != "" || took > 2*time.Second || waivers() != 1 {
		t.Fatal("refused while only observing", got, took)
	}
}

// Nothing about the lookups keeps somebody from signing in.
func TestSigninWithoutAScore(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prepare func(*ipEnv)
		slow    bool
	}{
		"good":          {prepare: func(e *ipEnv) { e.src.score[ipUS] = 60 }},
		"no score":      {prepare: func(e *ipEnv) { delete(e.src.score, ipUS) }},
		"no key":        {prepare: func(e *ipEnv) { e.src.off = true }},
		"no quota":      {prepare: func(e *ipEnv) { e.s.ip.cfg.Quota = 0 }},
		"fails":         {prepare: func(e *ipEnv) { e.src.err = errors.New("down") }},
		"never answers": {prepare: func(e *ipEnv) { e.src.during = func() { <-e.Context().Done() } }, slow: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newIPEnv(t)
			d := e.computer("one")
			e.src.score[ipUS] = 41
			e.rules(store.IPPause, store.IPPause)
			tc.prepare(e)
			e.sample(d)
			got, took := e.asksToSignIn(d, d.card)
			if got != "" || tc.slow != (took >= ipHoldBackWait) || took > ipHoldBackWait+3*time.Second {
				t.Fatal(got, took)
			}
			if len(e.src.asked()) > 1 {
				t.Fatal("asked again and again", e.src.asked())
			}
		})
	}
}
