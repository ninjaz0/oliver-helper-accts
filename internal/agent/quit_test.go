package agent_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// staysAway plays what must not make a computer host whose user has quit. The own
// login is there again, and only a click changes that.
func (l *likeBefore) staysAway(what string) {
	l.t.Helper()
	l.do("stream good")
	for _, step := range []string{"", "lock", "unlock", "over", "server two", "crash", "break", "shell-crash"} {
		if step != "" {
			l.do(step)
		}
		if got := l.settles(); !strings.HasPrefix(got, "own, ") || strings.HasSuffix(got, "online") || strings.HasSuffix(got, "connecting") {
			l.t.Fatalf("%s, %q: %s, %+v", what, step, got, l.u.core.Snapshot().Lifecycle)
		}
	}
	l.do("click one")
	if got := l.settles(); got != "one, online" {
		l.t.Fatal(what, "a click does nothing:", got, l.u.core.Snapshot().LastError)
	}
	// From then on it is a session like any other.
	l.do("crash")
	if got := l.settles(); got != "one, online" {
		l.t.Fatal(what, "does not go on after a crash:", got)
	}
}

// Whoever has quit does not find their computer hosting again, wherever the end
// of the program is cut off once that is noted. Nor after the computer was turned
// off, however far a session had got.
func TestQuitStays(t *testing.T) {
	if testing.Short() {
		t.Skip("takes some minutes")
	}
	// All of it takes ten minutes, QUIT=all.
	few := map[string]bool{
		"embedded/hosting/quits": true, "embedded/paused/quits, and that is all": true, "embedded/never connected/quits": true,
		"embedded/never connected/the computer restarts": true, "session/hosting/quits, and that is all": true, "session/moved/the computer restarts": true,
	}
	for _, mode := range []string{"embedded", "session"} {
		for state, before := range map[string][]string{
			"hosting":         nil,
			"paused":          {"pause"},
			"never connected": {"stream off", "click one"},
			"moved":           {"stream off", "break", "server two"},
		} {
			for end, run := range map[string]func(*likeBefore){
				"quits": func(l *likeBefore) {
					l.must(l.u.core.QuitSession("a"))
					_, _ = l.u.core.Call(l.t.Context(), "prepare_shutdown", nil)
					l.ends()
				},
				"quits, and that is all": func(l *likeBefore) {
					l.must(l.u.core.QuitSession("a"))
					l.u.crash()
				},
				"quits while another operation is under way": func(l *likeBefore) {
					done := agent.HoldOperations(l.u.core)
					l.must(l.u.core.QuitSession("a"))
					time.AfterFunc(300*time.Millisecond, done)
					l.u.crash()
				},
				"the computer restarts": func(l *likeBefore) { l.u.crash(); l.u.reset.Store(true) },
			} {
				name := mode + "/" + state + "/" + end
				if !few[name] && os.Getenv("QUIT") != "all" {
					continue
				}
				t.Run(name, func(t *testing.T) {
					l := newLikeBefore(t, mode, state == "never connected")
					for _, step := range before {
						l.do(step)
						l.settles()
					}
					run(l)
					l.start("700")
					l.staysAway(end)
				})
			}
		}
	}
}

// ChatGPT is still open when somebody quits, and the program ends before it could
// take the login back. The next one does that, and does not go on.
func TestQuitWhileChatGPTIsOpen(t *testing.T) {
	for _, mode := range []string{"embedded", "session"} {
		t.Run(mode, func(t *testing.T) {
			l := newLikeBefore(t, mode, false)
			l.u.app.running.Store(true)
			l.u.app.refuse.Store(true)
			l.must(l.u.core.QuitSession("a"))
			if _, err := l.u.core.Call(t.Context(), "prepare_shutdown", nil); err == nil {
				t.Fatal("the test proves nothing")
			}
			l.u.crash()
			if !l.u.installed("one") {
				t.Fatal("the test proves nothing")
			}
			l.start("700")
			if !l.runs {
				t.Fatal("nobody takes the login back")
			}
			for until := time.Now().Add(2 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
				if s := l.u.core.Snapshot(); s.ConnectionState != "disconnected" {
					t.Fatal("goes on", s.ConnectionState)
				}
			}
			l.u.app.refuse.Store(false)
			l.u.app.running.Store(false)
			l.u.until("the login stays", func() bool { return l.now() == "own, disconnected" })
			l.staysAway("ChatGPT was open")
		})
	}
}

// Every write of the end of a session is the last one, once.
func TestQuitCutOffAtEveryWrite(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about a minute")
	}
	u := newUpdating(t, "embedded")
	u.app.running.Store(false)
	u.waitAck(t, u.card)
	n, stop := 0, false
	keep := t.TempDir()
	at := func(n int, name string) string { return filepath.Join(keep, string(rune('a'+n)), name) }
	agent.RefusesWrites(u.core, func(string) error {
		if !stop && n < 26 {
			copyState(t, u.dir, at(n, "dir"))
			copyState(t, u.home, at(n, "home"))
			n++
		}
		return nil
	})
	u.must(u.core.QuitSession("a"))
	u.call(t, "prepare_shutdown", "")
	agent.LeaveInOrder(u.core)
	u.end()
	stop = true
	if n < 5 {
		t.Fatal("only", n, "writes")
	}
	for i := 1; i < n; i++ { // before the first one, nothing tells it from a crash
		copyState(t, at(i, "dir"), u.dir)
		copyState(t, at(i, "home"), u.home)
		u.boot("700")
		if raw, _ := readLive(u.path); string(raw) != u.personal {
			t.Errorf("write %d of %d: the own login is not there at once", i, n)
		}
		time.Sleep(700 * time.Millisecond)
		if raw, _ := readLive(u.path); string(raw) != u.personal || u.core.Snapshot().ConnectionState != "disconnected" {
			t.Errorf("write %d of %d: %s", i, n, u.core.Snapshot().ConnectionState)
		}
		u.crash()
	}
}

// Closing the question again takes back what was just noted, and nothing else.
func TestQuitTakenBack(t *testing.T) {
	l := newLikeBefore(t, "embedded", false)
	core := l.u.core
	quit := func() string {
		raw, err := readLive(filepath.Join(l.dir, "lifecycle.json"))
		l.must(err)
		var life struct{ Quit string }
		l.must(json.Unmarshal(raw, &life))
		return life.Quit
	}
	l.must(core.QuitSession("a"))
	l.must(core.KeepSession("a"))
	if got := l.settles(); quit() != "" || got != "one, online" {
		t.Fatal("does not go on as before", quit(), got)
	}
	l.must(core.QuitSession("b"))
	l.must(core.QuitSession("c"))
	l.must(core.KeepSession("c"))
	if quit() != "b" {
		t.Fatal("takes back an earlier one", quit())
	}
	l.do("click two")
	l.must(core.QuitSession("d"))
	l.do("click two")
	l.must(core.KeepSession("d")) // late
	l.do("stop")
	l.must(core.QuitSession("e")) // nothing is hosted for a session
	l.must(core.KeepSession("e"))
	if s := core.Snapshot(); quit() != "" || s.Lifecycle.Intent != "stopped" {
		t.Fatal(quit(), s.Lifecycle.Intent)
	}
	if got := l.settles(); got != "own, disconnected" {
		t.Fatal("does not stay stopped", got)
	}
}

// A click counts when it arrives. If its user stops hosting while it waits for
// another operation, it is void.
func TestStoppingOvertakesAClick(t *testing.T) {
	for name, stop := range map[string]func(l *likeBefore){
		"stops": func(l *likeBefore) { l.do("stop") },
		"quits": func(l *likeBefore) { l.must(l.u.core.QuitSession("a")) },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLikeBefore(t, "embedded", false)
			l.do("stop")
			l.settles()
			l.u.call(t, "set_hosting_intent", `{"intent":"session"}`)
			done := agent.HoldOperations(l.u.core)
			clicked := make(chan error, 1)
			before := agent.Clicks(l.u.core)
			go func() {
				_, err := l.u.core.Call(t.Context(), "set_exclusive_current", json.RawMessage(`{"id":"`+l.ids["two"]+`"}`))
				clicked <- err
			}()
			for agent.Clicks(l.u.core) == before {
				time.Sleep(time.Millisecond)
			}
			stopped := make(chan struct{})
			go func() { stop(l); close(stopped) }()
			for agent.Clicks(l.u.core) < before+2 {
				time.Sleep(time.Millisecond)
			}
			done()
			if err := <-clicked; err == nil || !strings.Contains(err.Error(), "已停止") {
				t.Fatal("still counts", err)
			}
			<-stopped
			if got := l.settles(); got != "own, disconnected" {
				t.Fatal(got)
			}
			l.do("click two")
			if got := l.settles(); got != "two, online" {
				t.Fatal("the next click does nothing", got)
			}
		})
	}
}

// The disk does not take it. Its user hears of that, and nothing is installed any
// more as long as this program runs.
func TestQuitThatCannotBeSaved(t *testing.T) {
	l := newLikeBefore(t, "embedded", true)
	l.do("stream off")
	l.do("click one")
	agent.RefusesWrites(l.u.core, func(path string) error {
		if strings.HasSuffix(path, "lifecycle.json") {
			return errors.New("no space left on device")
		}
		return nil
	})
	if l.u.core.QuitSession("a") == nil {
		t.Fatal("says that it is saved")
	}
	l.do("stream good")
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		if l.u.installed("one") {
			t.Fatal("installed after that")
		}
		l.u.core.TriggerGrantsRefresh()
	}
	agent.RefusesWrites(l.u.core, nil)
}

// Somebody has signed in themselves meanwhile. That login stays.
func TestQuitKeepsAnOwnLogin(t *testing.T) {
	l := newLikeBefore(t, "embedded", false)
	l.must(l.u.core.QuitSession("a"))
	l.u.crash()
	mine := personalAuthJSON("me@own.test", "ws-own", "usr-own", "rt-own")
	l.must(os.WriteFile(l.path, mine, 0o600))
	l.start("700")
	for until := time.Now().Add(3 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		if raw, _ := readLive(l.path); string(raw) != string(mine) {
			t.Fatal("their login is gone")
		}
		l.u.core.TriggerGrantsRefresh()
	}
}

// Once an update has taken over, nothing that the end of this program looks like
// counts as quitting.
func TestUpdateIsNoQuit(t *testing.T) {
	for _, mode := range []string{"embedded", "session"} {
		for _, what := range []string{"orderly", "forced", "undone"} {
			l := newLikeBefore(t, mode, false)
			for until := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if _, err := l.u.prepare(what == "forced"); err == nil {
					break
				} else if time.Now().After(until) {
					t.Fatal(err)
				}
			}
			l.must(l.u.core.QuitSession("system"))
			l.ends()
			l.must(agent.ClearUpdateRecord(l.dir))
			l.start(map[bool]string{true: "700", false: "701"}[what == "undone"])
			if got := l.settles(); got != "one, online" {
				t.Fatal(mode, what, got)
			}
			// The new program does not work, and the old one comes back.
			l.ends()
			l.start("700")
			if got := l.settles(); mode == "embedded" && got != "own, disconnected" { // as in 0.7.3, for it took the login back
				t.Fatal(mode, what, got)
			}
		}
	}
}
