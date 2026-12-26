package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// orderHost writes down when the core is told that its user quits.
type orderHost struct {
	*fakeHost
	core *fakeCore
}

func (h orderHost) quitSession(name string, at json.RawMessage) error {
	if n := len(h.core.methods()); n > 0 {
		h.session = append(h.session, "late")
	}
	return h.fakeHost.quitSession(name, at)
}

// Quitting is noted before anything else happens, and only where a session ends.
func TestQuitIsNotedFirst(t *testing.T) {
	for _, tc := range []struct {
		kind, choice string
		says         bool
	}{{"session", "quit", true}, {"embedded", "quit", true}, {"service", "ui_only", false}, {"service", "stop_and_quit", false}, {"session", "return_first", true}} {
		b, core, host := newTestBridge(t)
		b.core = hostingPeer{core}
		b.host = orderHost{host, core}
		host.bg.Kind = tc.kind
		core.errs["prepare_shutdown"], core.errs["return_if_match"] = errors.New("cleanup pending"), errors.New("no answer")
		core.results["stop_hosting_if_match"] = agent.StopResult{}
		quit := func(prompt string) {
			t.Helper()
			if _, err := bcall(t, b, "quit_app", `{"choice":"`+tc.choice+`","expectedVersion":"v","prompt":"`+prompt+`"}`); err != nil {
				t.Fatal(tc, err)
			}
		}
		quit("one")
		if !tc.says {
			if len(host.session) != 0 {
				t.Fatal(tc, host.session)
			}
			continue
		}
		if !slices.Equal(host.session, []string{"quit asked one"}) {
			t.Fatal(tc, host.session)
		}
		// Every window has a question of its own, and closing one is about that.
		quit("one")
		quit("two")
		if _, err := bcall(t, b, "stay", `{"prompt":"one"}`); err != nil {
			t.Fatal(err)
		}
		if want := []string{"quit asked one", "late", "quit asked one", "late", "quit asked two", "keep asked one"}; !slices.Equal(host.session, want) {
			t.Fatal(tc, host.session)
		}
	}
}

func TestQuitThatIsNotSaved(t *testing.T) {
	b, core, host := newTestBridge(t)
	b.core = hostingPeer{core}
	host.bg.Kind, host.sessionErr = "embedded", errors.New("disk full")
	got, err := bcall(t, b, "quit_app", `{"choice":"quit","expectedVersion":"v"}`)
	if err != nil || host.quits != 0 || got.(map[string]any)["text"] != quitNotSaved || len(core.methods()) != 0 {
		t.Fatal(got, err, core.methods())
	}
	// Nobody is kept in the program for that.
	if got, _ = bcall(t, b, "quit_app", `{"choice":"quit","expectedVersion":"v"}`); host.quits != 0 || len(host.session) != 2 {
		t.Fatal("trying again does not save it", got, host.session)
	}
	if _, err = bcall(t, b, "quit_app", `{"choice":"quit","acceptPending":true,"expectedVersion":"v"}`); err != nil || host.quits != 1 {
		t.Fatal(err, host.quits)
	}
}

// A click that still waits, here for ChatGPT to be installed, keeps the number that
// it had when somebody made it. So does the end of a sign-in.
func TestClicksKeepTheirNumbers(t *testing.T) {
	number := func(raw json.RawMessage) float64 {
		t.Helper()
		var p map[string]any
		if json.Unmarshal(raw, &p) != nil || p["run"] != clickRun {
			t.Fatalf("no number: %s", raw)
		}
		return p["n"].(float64)
	}
	b, core, host := newTestBridge(t)
	wait := make(chan struct{})
	b.install = &waitingInstall{wait: wait, begun: make(chan struct{}, 9)}
	done := make(chan error, 1)
	go func() {
		_, err := b.Call(context.Background(), "set_exclusive_current", json.RawMessage(`{"id":"exc_1"}`))
		done <- err
	}()
	<-b.install.(*waitingInstall).begun
	signin := clicked(context.Background())
	f := newSigninFixture(t)
	b.signin = f.signinController
	if _, err := bcall(t, b, "stop_hosting", ""); err != nil {
		t.Fatal(err)
	}
	stop := number(core.last().at)
	if _, err := bcall(t, b, "set_background_hosting", `{"enabled":false}`); err != nil || number(host.at) <= stop {
		t.Fatal("turning the background off", err)
	}
	close(wait)
	if err := <-done; !errors.Is(err, errStoppedSince) {
		t.Fatal("still counts", err)
	}
	c := settledCore{core, b}
	if _, err := c.Call(signin, "set_exclusive_current", json.RawMessage(`{"id":"exc_1"}`)); !errors.Is(err, errStoppedSince) {
		t.Fatal("the end of a sign-in still counts", err)
	}
	if _, err := c.Call(signin, "exclusive_login_status", nil); err != nil {
		t.Fatal("the sign-in itself goes on", err)
	}
	if number(numbered(signin, nil)) >= stop || number(hostingFor(signin, "session", nil)) >= stop {
		t.Fatal("has become a new one")
	}
	// The controller has the number of the click that began the sign-in.
	if err := f.startAt(signin, "card"); err != nil {
		t.Fatal(err)
	}
	f.core.mu.Lock()
	f.core.settled = func(ctx context.Context) error {
		return stillWanted(ctx, "set_exclusive_current", json.RawMessage(`{"id":"card"}`))
	}
	f.core.mu.Unlock()
	f.opens("card")
	f.wait("window")
	f.core.phase(agent.SigninDone)
	if s := f.wait("failed"); !strings.Contains(s.Error, "已停止") {
		t.Fatal(s)
	}
	if _, err := bcall(t, b, "set_exclusive_current", `{"id":"exc_1"}`); err != nil || number(core.last().at) <= stop {
		t.Fatal("the next one has not", err)
	}
}

type waitingInstall struct {
	installJob
	wait, begun chan struct{}
}

func (w *waitingInstall) Settle(context.Context) error {
	w.begun <- struct{}{}
	<-w.wait
	return nil
}

// Windows says why it ends a program. An installer that replaces files is no
// reason to stop hosting.
func TestSystemEnds(t *testing.T) {
	const logoff = 0x80000000
	for _, tc := range []struct {
		msg            uint32
		wParam, lParam uintptr
		ends           bool
	}{
		{wmEndSession, 1, 0, true}, {wmEndSession, 1, logoff, true},
		{wmEndSession, 0, 0, false}, // somebody has called it off
		{wmEndSession, 1, sessionCloseApp, false},
		{0x11, 1, 0, false}, // only the question
		{0x10, 1, 0, false},
	} {
		if systemEnds(tc.msg, tc.wParam, tc.lParam) != tc.ends {
			t.Errorf("%+v", tc)
		}
	}
}

// Going back to a login of one's own says no to all that was asked for before.
func TestTheOwnLoginEndsHosting(t *testing.T) {
	for _, call := range [][2]string{{"restore_personal", ""}, {"switch_account", `{"source":"personal","id":"p"}`}, {"logout", ""}} {
		b, core, _ := newTestBridge(t)
		before := clicked(t.Context())
		if _, err := bcall(t, b, call[0], call[1]); err != nil && call[0] != "restore_personal" { // it answers in another form
			t.Fatal(call, err)
		}
		if n := len(core.methods()); n == 0 || !strings.Contains(string(core.calls[0].at), `"run"`) {
			t.Fatal(call, "has no number")
		}
		if err := stillWanted(before, "connect", nil); !errors.Is(err, errStoppedSince) {
			t.Fatal(call, err)
		}
	}
	if endsHosting("switch_account", json.RawMessage(`{"source":"cloud","id":"g"}`)) {
		t.Fatal("asks for an account")
	}
}
