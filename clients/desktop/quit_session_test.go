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

func (h orderHost) quitSession(name string) error {
	if n := len(h.core.methods()); n > 0 {
		h.session = append(h.session, "late")
	}
	return h.fakeHost.quitSession(name)
}

// Quitting is noted before anything else happens, and only where a session ends.
func TestQuitIsNotedFirst(t *testing.T) {
	for _, tc := range []struct {
		kind, choice string
		says         int
	}{{"session", "quit", 1}, {"embedded", "quit", 1}, {"service", "ui_only", 0}, {"service", "stop_and_quit", 0}, {"session", "return_first", 1}} {
		b, core, host := newTestBridge(t)
		b.core = hostingPeer{core}
		b.host = orderHost{host, core}
		host.bg.Kind = tc.kind
		core.errs["prepare_shutdown"] = errors.New("cleanup pending")
		core.results["stop_hosting_if_match"] = agent.StopResult{}
		_, err := bcall(t, b, "quit_app", `{"choice":"`+tc.choice+`","expectedVersion":"v"}`)
		if err != nil {
			t.Fatal(tc, err)
		}
		said := slices.DeleteFunc(slices.Clone(host.session), func(s string) bool { return tc.choice == "return_first" && s == "late" }) // after the account was returned
		if len(said) != tc.says || tc.says > 0 && !strings.HasPrefix(said[0], "quit ") {
			t.Fatal(tc, host.session)
		}
		// They stay after all. That takes back what was said, once.
		for range 2 {
			if _, err := bcall(t, b, "stay", ""); err != nil {
				t.Fatal(err)
			}
		}
		if tc.says > 0 && host.session[len(host.session)-1] != strings.Replace(said[0], "quit", "keep", 1) {
			t.Fatal(tc, host.session)
		}
		if kept := strings.Count(strings.Join(host.session, " "), "keep "); kept != tc.says {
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
	if _, err = bcall(t, b, "quit_app", `{"choice":"quit","acceptPending":true,"expectedVersion":"v"}`); err != nil || host.quits != 1 {
		t.Fatal(err, host.quits)
	}
}

// A click that still waits, here for ChatGPT to be installed, is void once its
// user has stopped hosting or quit. The next one is not.
func TestStoppingVoidsAWaitingClick(t *testing.T) {
	for method, params := range map[string]string{"stop_hosting": "", "quit_app": `{"choice":"quit"}`} {
		b, core, _ := newTestBridge(t)
		wait := make(chan struct{})
		b.install = &waitingInstall{wait: wait, begun: make(chan struct{}, 9)}
		clicked := make(chan error, 1)
		go func() {
			_, err := b.Call(context.Background(), "set_exclusive_current", json.RawMessage(`{"id":"exc_1"}`))
			clicked <- err
		}()
		<-b.install.(*waitingInstall).begun
		// The end of a sign-in from before belongs to a click as well.
		signin := b.stands(context.Background())
		if _, err := bcall(t, b, method, params); err != nil {
			t.Fatal(err)
		}
		close(wait)
		if err := <-clicked; err == nil || !strings.Contains(err.Error(), "已停止") || slices.Contains(core.methods(), "set_exclusive_current") {
			t.Fatal(method, err, core.methods())
		}
		c := settledCore{core, b}
		if _, err := c.Call(signin, "set_exclusive_current", json.RawMessage(`{"id":"exc_1"}`)); !errors.Is(err, errStoppedSince) {
			t.Fatal(method, err)
		}
		if _, err := c.Call(signin, "exclusive_login_status", nil); errors.Is(err, errStoppedSince) {
			t.Fatal("the sign-in itself goes on")
		}
		if _, err := bcall(t, b, "set_exclusive_current", `{"id":"exc_1"}`); err != nil {
			t.Fatal(method, err)
		}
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
