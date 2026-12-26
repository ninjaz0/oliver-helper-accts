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
	if at, ok := lastCancel.Load("two"); !ok || !strings.Contains(string(core.last().at), fmt.Sprintf(`"n":%d`, at)) {
		t.Fatal("the button that gives up an installation does not count", string(core.last().at))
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

// Only what matters to them is told to whoever has cancelled.
func TestCancellingSaysWhatIsNotSaved(t *testing.T) {
	for text, told := range map[string]bool{agent.CancelNotSaved: true, "这次登录已经结束": false} {
		f := newSigninFixture(t)
		f.begin()
		f.wait("window")
		f.core.mu.Lock()
		f.core.err = errors.New(text)
		f.core.mu.Unlock()
		if err := f.cancelled(clicked(context.Background())); (err != nil) != told {
			t.Fatal(text, err)
		}
		if f.running() {
			t.Fatal("goes on")
		}
	}
}
