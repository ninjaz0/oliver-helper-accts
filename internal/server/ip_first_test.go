package server

import (
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// waiting is a computer without a login whose address reports, in the state in
// which the score is asked before anything is handed out.
func (e *ipEnv) waiting(name string) *ipDev {
	e.Helper()
	d := e.computer(name)
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	return d
}

// A pause that comes before the login has taken over. The computer does not wait
// for a lookup any more, and its address is asked about as rarely as that of any
// other paused one.
func TestPauseBeforeTheLoginEndsTheWait(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.src.score[ipUS] = 41
	e.rules(store.IPOff, store.IPPause)
	e.sample(d)
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if !e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("did not wait")
	}
	e.look()
	e.s.releaseIP()
	e.want(d, "score")
	e.run(time.Hour)
	e.want(d, "score")
	if n := len(e.src.asked()); n != 1 {
		t.Fatal("asked", n, "times about the address of a paused computer within an hour")
	}
	e.s.ip.mu.Lock()
	defer e.s.ip.mu.Unlock()
	if len(e.s.ip.back) != 0 {
		t.Fatal("still waits")
	}
}

// A round that starts while a lookup is under way still lists that address. Its
// answer must not be asked for once more.
func TestOneLookupForOneSignin(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.src.score[ipUS] = 90
	e.rules(store.IPOff, store.IPPause)
	e.sample(d)
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if !e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("did not wait")
	}
	e.src.during = func() { e.must(e.s.watchIP(t.Context())) }
	e.must(e.s.watchIP(t.Context()))
	e.s.nextIPLookup(t.Context())
	e.src.during = nil
	e.s.nextIPLookup(t.Context()) // it was told to, during the first one
	if n := len(e.src.asked()); n != 1 {
		t.Fatal("asked", n, "times")
	}
}

// Waiting for an answer is no reason to look at everything over and over.
func TestWaitingDoesNotSpin(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.rules(store.IPOff, store.IPPause)
	e.sample(d)
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if !e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("did not wait")
	}
	// The answer does not come, and only what the rounds ask for wakes them.
	var rounds atomic.Int64
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	e.s.eachIPTick(ctx, time.Hour, func() {
		if rounds.Add(1); e.s.watchIP(ctx) != nil && ctx.Err() == nil {
			t.Error("a round failed")
		}
	})
	if n := rounds.Load(); n > 5 {
		t.Fatal(n, "rounds within two seconds")
	}
}

// Several users that come to one address at the same time mean that the entry
// is wrong. Then a score pauses nobody, and does not refuse a sign-in either.
func TestCrowdAtTheSigninAndTheLogin(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	e.src.score = map[string]int{ipUS: 90, ipUS2: 41}
	e.rules(store.IPOff, store.IPPause)
	devs := []*ipDev{e.computer("a"), e.computer("b"), e.computer("c")}
	e.run(3 * time.Minute)
	for _, d := range devs {
		d.ip = ipUS2
	}
	e.run(15 * time.Second)
	d := devs[0]
	if got, _ := e.asksToSignIn(d, d.card); got != "" {
		t.Error("refused a sign-in", got)
	}
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if e.s.holdBackIP(d.id, d.conn) {
		t.Error("held a login back")
	}
	e.want(d, "")
}

// What is written down is what the user has read, also if the line moves while
// the question is on screen.
func TestSigninAnswerIsToTheTextOnScreen(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.src.score[ipUS] = 41
	e.rules(store.IPOff, store.IPPause)
	e.sample(d)
	if got, _ := e.asksToSignIn(d, d.card); got == "" {
		t.Fatal("not refused")
	}
	p := e.user(d, "GET", "/api/state", "", 200)["ipPaused"].(map[string]any)[d.id].(map[string]any)
	if p["title"] != "IP 评分 41，低于 60" {
		t.Fatal(p)
	}
	r, err := e.st.IPRules()
	e.must(err)
	r.Line = 80
	_, _, err = e.st.SetIPRules(r, nil, "platform")
	e.must(err)
	raw, _ := json.Marshal(map[string]any{"deviceId": d.id, "cardId": d.card, "heldAt": p["heldAt"], "signin": true})
	e.user(d, "POST", "/api/ip/continue", string(raw), 409)
	if yes, err := e.st.IPWaived(d.tenant, d.id, d.card); err != nil || yes {
		t.Fatal("agreed to something that was not on screen", err)
	}
}

// The latest round may be older than the refusal and still have the address
// from before. The user was sent to the portal, so the question has to be there.
func TestSigninQuestionOutlivesAnOlderRound(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.src.score = map[string]int{ipUS: 41, ipUS2: 90}
	e.rules(store.IPOff, store.IPPause)
	e.sample(d)
	if got, _ := e.asksToSignIn(d, d.card); got == "" { // now the score is known
		t.Fatal("not refused")
	}
	d.ip = ipUS2
	e.sample(d)
	e.must(e.s.watchIP(t.Context()))
	for len(e.s.ip.wake) > 0 {
		<-e.s.ip.wake
	}
	d.ip = ipUS
	e.sample(d)
	if got, _ := e.asksToSignIn(d, d.card); !strings.Contains(got, "网页首页") {
		t.Fatal(got)
	}
	all, _ := e.user(d, "GET", "/api/state", "", 200)["ipPaused"].(map[string]any)
	if all[d.id] == nil {
		t.Fatal("told to answer a question that is not there")
	}
}

// Somebody's own request may keep a computer busy for as long as OpenAI takes to
// answer. The others get their login all the same.
func TestBusyComputerDoesNotKeepOthersWaiting(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	busy := e.waiting("busy")
	busy.ip = ipUS2
	e.src.score = map[string]int{ipUS: 90, ipUS2: 41}
	e.rules(store.IPOff, store.IPPause)
	devs := []*ipDev{busy}
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		devs = append(devs, e.waiting(name))
	}
	e.clock.Add(5000)
	for _, d := range devs {
		e.report(d)
		e.must(e.st.RecordClientPresence(d.id, "clean"))
		if !e.s.holdBackIP(d.id, d.conn) {
			t.Fatal("did not wait")
		}
		for len(d.send) > 0 {
			<-d.send
		}
	}
	for _, ip := range []string{ipUS, ipUS2} {
		if _, err := e.s.lookUpIP(t.Context(), netip.MustParseAddr(ip)); err != nil {
			t.Fatal(err)
		}
	}
	free := e.s.lockDevice(busy.id)
	done := make(chan struct{})
	go func() { defer close(done); e.s.releaseIP() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("one computer that is busy stops everybody")
	}
	free()
	<-done
	for _, d := range devs[1:] {
		if len(d.send) == 0 {
			t.Error("no login")
		}
	}
	e.want(busy, "")
	e.s.releaseIP()
	e.want(busy, "score") // as soon as it is not busy any more
}

// Once the sign-in goes through, for whatever reason, there is nothing left to
// ask. An answer would only cost its user the cover.
func TestSigninThatGoesThroughEndsTheQuestion(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.src.score[ipUS] = 41
	e.rules(store.IPOff, store.IPPause)
	e.sample(d)
	if got, _ := e.asksToSignIn(d, d.card); got == "" {
		t.Fatal("not refused")
	}
	e.src.off = true
	e.sample(d)
	if got, _ := e.asksToSignIn(d, d.card); got != "" {
		t.Fatal("refused without a key", got)
	}
	if all := e.user(d, "GET", "/api/state", "", 200)["ipPaused"]; all != nil {
		t.Fatal("still asks", all)
	}
}

// Regions pause and scores are only observed. A low score then neither delays a
// login nor holds it back, whether it is known or not.
func TestObservedScoreHoldsNoLoginBack(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.src.score[ipUS] = 41
	e.rules(store.IPPause, store.IPObserve)
	e.sample(d)
	for _, known := range []bool{false, true} {
		if known {
			if _, err := e.s.lookUpIP(t.Context(), netip.MustParseAddr(ipUS)); err != nil {
				t.Fatal(err)
			}
		}
		e.must(e.st.RecordClientPresence(d.id, "clean"))
		if e.s.holdBackIP(d.id, d.conn) {
			t.Fatal("held back, known:", known)
		}
		if got, took := e.asksToSignIn(d, d.card); got != "" || took > 2*time.Second {
			t.Fatal("refused or delayed, known:", known, got, took)
		}
	}
	e.want(d, "")
}
