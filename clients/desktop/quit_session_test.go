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
		quit := func() {
			t.Helper()
			if _, err := bcall(t, b, "quit_app", `{"choice":"`+tc.choice+`","expectedVersion":"v"}`); err != nil {
				t.Fatal(tc, err)
			}
		}
		quit()
		if !tc.says {
			if len(host.session) != 0 {
				t.Fatal(tc, host.session)
			}
			continue
		}
		if len(host.session) != 1 || !strings.HasPrefix(host.session[0], "quit ") {
			t.Fatal(tc, host.session)
		}
		// However often it is tried again, it is one end, and staying takes it back.
		first := host.session[0]
		quit()
		for range 2 {
			if _, err := bcall(t, b, "stay", ""); err != nil {
				t.Fatal(err)
			}
		}
		if want := []string{first, "late", first, strings.Replace(first, "quit", "keep", 1)}; !slices.Equal(host.session, want) {
			t.Fatal(tc, host.session)
		}
		quit()
		if last := host.session[len(host.session)-1]; last == first {
			t.Fatal("the next end has the name of one that was taken back")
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
	if _, err := bcall(t, b, "stop_hosting", ""); err != nil {
		t.Fatal(err)
	}
	stop := number(core.last().at)
	if _, err := bcall(t, b, "set_background_hosting", `{"enabled":false}`); err != nil || number(host.at) <= stop {
		t.Fatal("turning the background off", err)
	}
	close(wait)
	if err := <-done; err != nil || number(core.last().at) >= stop {
		t.Fatal("the click has become a new one", err)
	}
	c := settledCore{core, b}
	if _, err := c.Call(signin, "set_exclusive_current", json.RawMessage(`{"id":"exc_1"}`)); err != nil || number(core.last().at) >= stop {
		t.Fatal("the end of the sign-in has", err)
	}
	if !strings.Contains(string(core.last().at), `"id":"exc_1"`) || number(hostingFor(signin, "session")) >= stop {
		t.Fatal(string(core.last().at))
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
