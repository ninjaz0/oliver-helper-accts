package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Only a person who presses the button for it cancels a card. The end of a window,
// of a notice or of this program says nothing about that.
func TestWhoCancelsACard(t *testing.T) {
	for name, tc := range map[string]struct {
		do      func(*signinFixture)
		cancels bool
	}{
		"the button on the card":    {func(f *signinFixture) { _ = f.cancelled(clicked(context.Background())) }, true},
		"the button in the window":  {func(f *signinFixture) { f.window.happen <- signinCancel }, true},
		"the window is closed":      {func(f *signinFixture) { f.window.happen <- signinClosed }, false},
		"a notice is closed":        {func(f *signinFixture) { f.stop() }, false},
		"the program ends":          {func(f *signinFixture) { f.leave() }, false},
		"the core does not answer":  {func(f *signinFixture) { f.core.mu.Lock(); f.core.err = errors.New("busy"); f.core.mu.Unlock() }, false},
		"the login is there by now": {func(f *signinFixture) { f.core.phase(agent.SigninDone); f.wait("done") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSigninFixture(t)
			f.begin()
			f.wait("window")
			tc.do(f)
			for until := time.Now().Add(20 * time.Second); f.running(); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("goes on")
				}
			}
			f.core.mu.Lock()
			defer f.core.mu.Unlock()
			if want := map[bool][]string{true: {"card f"}}[tc.cancels]; !slices.Equal(f.core.person, want) {
				t.Fatal(f.core.person)
			}
		})
	}
}

// What a sign-in still has to do is void once its card is cancelled. Cards that
// shall only be able to take over are no click, and cancelling them is none either.
func TestCancellingVoidsTheRest(t *testing.T) {
	b, core, _ := newTestBridge(t)
	one, two := json.RawMessage(`{"id":"one"}`), json.RawMessage(`{"id":"two"}`)
	c := settledCore{core, b}
	before := clicked(context.Background())
	cancelledNow(clicked(context.Background()), "one")
	for _, method := range []string{"set_exclusive_current", "exclusive_login_start"} {
		if _, err := c.Call(before, method, one); !errors.Is(err, errCancelledSince) {
			t.Fatal(method, err)
		}
		if _, err := c.Call(before, method, two); err != nil {
			t.Fatal("another card", method, err)
		}
		if _, err := c.Call(clicked(context.Background()), method, one); err != nil {
			t.Fatal("the next click", method, err)
		}
	}
	before = clicked(context.Background())
	if _, err := bcall(t, b, "stop_hosting", `{"cancel":"two"}`); err != nil {
		t.Fatal(err)
	}
	core.mu.Lock()
	calls := slices.Clone(core.calls[len(core.calls)-2:])
	core.mu.Unlock()
	at, ok := lastCancel.Load("two")
	if n := fmt.Sprintf(`"n":%d`, at); !ok || calls[0].method != "exclusive_login_cancel" || !strings.Contains(string(calls[0].at), `"id":"two"`) || !strings.Contains(string(calls[0].at), `"person":true`) ||
		calls[1].method != "stop_hosting" || !strings.Contains(string(calls[0].at), n) || !strings.Contains(string(calls[1].at), n) {
		t.Fatal("the button that gives up an installation does not count", calls)
	}

	f := newSigninFixture(t)
	f.core.mu.Lock()
	f.core.cards = store.ExclusiveState{ExclusiveAutoSwitch: true, ExclusiveAccounts: []store.ExclusiveCard{{ID: "spare", Status: "assigned", Login: store.LoginRequired}}}
	f.core.mu.Unlock()
	f.begin()
	f.wait("window")
	f.core.phase(agent.SigninDone)
	f.opens("spare")
	if err := f.cancelled(clicked(context.Background())); err != nil {
		t.Fatal(err)
	}
	f.core.mu.Lock()
	defer f.core.mu.Unlock()
	if !slices.Equal(f.core.spares, []string{"spare"}) || len(f.core.person) != 0 {
		t.Fatal(f.core.spares, f.core.person)
	}
}

// lastWord waits for what the pages say in the end about a sign-in that was
// cancelled in its window. Before that, they may say for a moment that it was
// cancelled: the sign-in ends first, and then the reason takes that place.
func (f *signinFixture) lastWord(want string) string {
	f.t.Helper()
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		s := f.current()
		if s.Phase == "failed" && s.Error != errSigninStopped.Error() {
			return s.Error
		}
		if time.Now().After(until) {
			f.t.Fatalf("want %q in the end, got %+v", want, s)
		}
	}
}

// Whoever cancels hears of it if the card may come all the same, wherever they have
// pressed the button.
func TestCancellingSaysWhatWentWrong(t *testing.T) {
	was := cancelLimit
	cancelLimit = 200 * time.Millisecond
	defer func() { cancelLimit = was }()
	for name, tc := range map[string]struct {
		breaks func(*signinCore)
		says   string
	}{
		"not saved":        {func(c *signinCore) { c.err = errors.New(agent.CancelNotSaved) }, agent.CancelNotSaved},
		"no answer":        {func(c *signinCore) { c.hold = make(chan struct{}) }, errCancelNotHeard.Error()},
		"nobody is there":  {func(c *signinCore) { c.err = agent.ErrCoreNotReady }, errCancelNotHeard.Error()},
		"an older program": {func(c *signinCore) { c.err = errors.New("这次登录已经结束") }, ""},
		"all is well":      {func(*signinCore) {}, ""},
	} {
		for _, window := range []bool{false, true} {
			f := newSigninFixture(t)
			f.begin()
			f.wait("window")
			f.core.mu.Lock()
			tc.breaks(f.core)
			hold := f.core.hold
			f.core.mu.Unlock()
			said := ""
			if window {
				f.window.happen <- signinCancel
				if tc.says != "" {
					said = f.lastWord(tc.says)
				} else {
					for until := time.Now().Add(20 * time.Second); f.running() || f.current().Phase != ""; time.Sleep(5 * time.Millisecond) {
						if time.Now().After(until) {
							t.Fatal(name, "goes on", f.current())
						}
					}
				}
			} else if err := f.cancelled(clicked(context.Background())); err != nil {
				said = err.Error()
			}
			if said != tc.says {
				t.Fatal(name, window, said)
			}
			if hold != nil {
				f.core.mu.Lock()
				f.core.hold = nil
				f.core.mu.Unlock()
				close(hold)
			}
			f.stop() // the page has shown it
			if s := f.current(); s.Phase != "" {
				t.Fatal(name, s)
			}
		}
	}
}
