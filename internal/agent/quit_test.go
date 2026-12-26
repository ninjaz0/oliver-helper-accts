package agent_test

import (
	"encoding/json"
	"errors"
	"fmt"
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
					l.must(l.u.core.QuitSession("a", nil))
					_, _ = l.u.core.Call(l.t.Context(), "prepare_shutdown", nil)
					l.ends()
				},
				"quits, and that is all": func(l *likeBefore) {
					l.must(l.u.core.QuitSession("a", nil))
					l.u.crash()
				},
				"quits while another operation is under way": func(l *likeBefore) {
					done := agent.HoldOperations(l.u.core)
					l.must(l.u.core.QuitSession("a", nil))
					time.AfterFunc(300*time.Millisecond, done)
					l.u.crash()
				},
				"the computer restarts": func(l *likeBefore) { l.u.crash(); l.u.reset.Store(true) },
			} {
				name := mode + "/" + state + "/" + end
				if !few[name] && os.Getenv("QUIT") != "all" {
					continue
				}
				l := newLikeBefore(t, mode, state == "never connected")
				defer l.aside(t, name, func(*testing.T) {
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
		l := newLikeBefore(t, mode, false)
		defer l.aside(t, mode, func(t *testing.T) {
			l.u.app.running.Store(true)
			l.u.app.refuse.Store(true)
			l.must(l.u.core.QuitSession("a", nil))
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
	u.must(u.core.QuitSession("a", nil))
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
	quit := l.quit
	l.must(core.QuitSession("a", nil))
	l.must(core.KeepSession("a"))
	if got := l.settles(); quit() != "" || got != "one, online" {
		t.Fatal("does not go on as before", quit(), got)
	}
	// However often it is tried, it is one end. The computer is turned off while the
	// question is still open: then taking it back comes too late.
	l.must(core.QuitSession("b", nil))
	l.must(core.QuitSession("b", nil))
	l.must(core.KeepSession("b"))
	if quit() != "" {
		t.Fatal("does not take back what was tried twice", quit())
	}
	l.must(core.QuitSession("c", nil))
	l.must(core.QuitSession("system", nil))
	l.must(core.KeepSession("c"))
	if quit() != "system" {
		t.Fatal("takes back an end that was not meant", quit())
	}
	// Two windows have asked. Each answer is about its own question.
	l.do("click two")
	l.must(core.QuitSession("settings", nil))
	l.must(core.QuitSession("tray", nil))
	l.must(core.KeepSession("settings"))
	if quit() != "tray" {
		t.Fatal("takes back that of another window", quit())
	}
	l.must(core.KeepSession("tray"))
	if quit() != "" {
		t.Fatal("both have stayed", quit())
	}
	l.do("click two")
	l.must(core.QuitSession("d", nil))
	l.do("click two")
	l.must(core.KeepSession("d")) // late
	l.do("stop")
	l.must(core.QuitSession("e", nil)) // nothing is hosted for a session
	l.must(core.KeepSession("e"))
	if s := core.Snapshot(); quit() != "" || s.Lifecycle.Intent != "stopped" {
		t.Fatal(quit(), s.Lifecycle.Intent)
	}
	if got := l.settles(); got != "own, disconnected" {
		t.Fatal("does not stay stopped", got)
	}
}

// Each click has its number from the moment when somebody made it. However long it
// has to wait on its way, stopping or quitting after it makes it void.
func TestStoppingOvertakesAClick(t *testing.T) {
	at := func(n int, more string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"run":"shell","n":%d%s}`, n, more))
	}
	for name, stop := range map[string]func(l *likeBefore){
		"stops": func(l *likeBefore) { _, _ = l.u.core.Call(l.t.Context(), "stop_hosting", at(6, "")) },
		"quits": func(l *likeBefore) {
			l.must(l.u.core.QuitSession("a", at(6, "")))
			l.u.call(l.t, "prepare_shutdown", "")
		},
		"goes back to the own login": func(l *likeBefore) { _, _ = l.u.core.Call(l.t.Context(), "restore_personal", at(6, "")) },
		"stops, and that waits": func(l *likeBefore) {
			done := agent.HoldOperations(l.u.core)
			time.AfterFunc(300*time.Millisecond, done)
			_, _ = l.u.core.Call(l.t.Context(), "stop_hosting", at(6, ""))
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLikeBefore(t, "embedded", false)
			stop(l)
			l.settles()
			for _, call := range [][2]string{{"set_hosting_intent", `,"intent":"session"`}, {"set_exclusive_current", `,"id":"` + l.ids["two"] + `"`}, {"connect", ""},
				{"switch_account", `,"source":"cloud","id":"` + l.ids["two"] + `"`},
				{"switch_account_if_match", `,"source":"cloud","id":"` + l.ids["two"] + `","hostingIntent":"session","expectedVersion":"` + l.u.core.Snapshot().Version + `"`}} {
				if _, err := l.u.core.Call(t.Context(), call[0], at(5, call[1])); err == nil {
					t.Fatal("still counts", call)
				}
			}
			if got := l.settles(); got != "own, disconnected" {
				t.Fatal(got)
			}
			if intent := l.u.core.Snapshot().Lifecycle.Intent; strings.HasPrefix(name, "stops") && intent != "stopped" {
				t.Fatal("hosts again", intent)
			}
			if name == "quits" && l.quit() != "a" {
				t.Fatal("takes the end back", l.quit())
			}
			for _, call := range [][2]string{{"set_hosting_intent", `,"intent":"session"`}, {"set_exclusive_current", `,"id":"` + l.ids["two"] + `"`}} {
				if _, err := l.u.core.Call(t.Context(), call[0], at(7, call[1])); err != nil {
					t.Fatal("the next click", call, err)
				}
			}
			if got := l.settles(); got != "two, online" {
				t.Fatal("the next click does nothing", got)
			}
			// The numbers of another shell begin anew.
			l.must(l.u.core.QuitSession("b", at(9, "")))
			if _, err := l.u.core.Call(t.Context(), "set_exclusive_current", json.RawMessage(`{"run":"next","n":1,"id":"`+l.ids["one"]+`"}`)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// quit is what the disk says about the end of the session.
func (l *likeBefore) quit() string {
	l.t.Helper()
	raw, err := readLive(filepath.Join(l.dir, "lifecycle.json"))
	l.must(err)
	var life struct{ Quit []string }
	l.must(json.Unmarshal(raw, &life))
	return strings.Join(life.Quit, " and ")
}

// The disk does not take it. Its user hears of that, and nothing is installed any
// more as long as this program runs. Once the disk works again, trying it again is
// enough, also if something else could not be saved in between.
func TestQuitThatCannotBeSaved(t *testing.T) {
	for _, other := range []bool{false, true} {
		l := newLikeBefore(t, "embedded", true)
		defer l.aside(t, fmt.Sprintf("something else too: %v", other), func(t *testing.T) {
			l.do("stream off")
			l.do("click one")
			agent.RefusesWrites(l.u.core, func(path string) error {
				if strings.HasSuffix(path, "lifecycle.json") {
					return errors.New("no space left on device")
				}
				return nil
			})
			if other {
				_, _ = l.u.core.Call(t.Context(), "set_hosting_intent", json.RawMessage(`{"intent":"session"}`))
			}
			for range 2 {
				if l.u.core.QuitSession("a", nil) == nil || l.quit() != "" {
					t.Fatal("says that it is saved")
				}
			}
			l.do("stream good")
			for until := time.Now().Add(4 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
				if l.u.installed("one") {
					t.Fatal("installed after that")
				}
				l.u.core.TriggerGrantsRefresh()
			}
			agent.RefusesWrites(l.u.core, nil)
			if err := l.u.core.QuitSession("a", nil); err != nil || l.quit() != "a" {
				t.Fatal("is not tried again", err, l.quit())
			}
			l.u.crash()
			l.start("700")
			l.staysAway("saved at the second time")
		})
	}
}

// Somebody has signed in themselves meanwhile. That login stays.
func TestQuitKeepsAnOwnLogin(t *testing.T) {
	l := newLikeBefore(t, "embedded", false)
	l.must(l.u.core.QuitSession("a", nil))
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
			t.Run(mode+"/"+what, func(t *testing.T) { // which ends the last program too
				l := newLikeBefore(t, mode, false)
				for until := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
					if _, err := l.u.prepare(what == "forced"); err == nil {
						break
					} else if time.Now().After(until) {
						t.Fatal(err)
					}
				}
				l.must(l.u.core.QuitSession("system", nil))
				l.ends()
				l.must(agent.ClearUpdateRecord(l.dir))
				l.start(map[bool]string{true: "700", false: "701"}[what == "undone"])
				if got := l.settles(); got != "one, online" {
					t.Fatal(got)
				}
				// The new program does not work, and the old one comes back.
				l.ends()
				l.start("700")
				if got := l.settles(); mode == "embedded" && got != "own, disconnected" { // as in 0.7.3, for it took the login back
					t.Fatal(got)
				}
			})
		}
	}
}

// The system has corrected the clock since the last save. That is no restart, and
// what an update has left goes on. Signing out settles everything.
func TestQuitIsNotGuessed(t *testing.T) {
	for _, by := range []time.Duration{-2 * time.Minute, 11 * time.Minute, 12 * time.Hour} {
		for _, what := range []string{"update", "crash before the first connection"} {
			t.Run(what+", "+by.String(), func(t *testing.T) { // which ends the last program too
				l := newLikeBefore(t, "embedded", what != "update")
				if what != "update" {
					l.do("stream off")
					l.do("click one")
					l.u.crash()
					l.u.wall.Store(int64(by))
					l.start("700")
					l.do("stream good")
				} else {
					l.u.handOver()
					l.ends()
					l.must(agent.ClearUpdateRecord(l.dir))
					// It was corrected after the state was saved, and before the update.
					p := filepath.Join(l.dir, "lifecycle.json")
					raw, err := os.ReadFile(p)
					l.must(err)
					life := map[string]any{}
					l.must(json.Unmarshal(raw, &life))
					life["sessionBoot"] = life["sessionBoot"].(float64) + by.Seconds()
					raw, _ = json.Marshal(life)
					l.must(os.WriteFile(p, raw, 0o600))
					l.start("701")
				}
				if got := l.settles(); got != "one, online" || l.quit() != "" {
					t.Fatal(got, l.quit())
				}
			})
		}
	}
	l := newLikeBefore(t, "embedded", false)
	l.must(l.u.core.QuitSession("a", nil))
	l.u.call(t, "prepare_shutdown", "")
	l.u.call(t, "logout", "")
	if l.quit() != "" {
		t.Fatal("the next user finds it", l.quit())
	}
}

// An older program has read what this one leaves, saved its own idea of it, and
// has been replaced again. Tried with 0.7.0 to 0.7.3: none of them hosts by itself,
// for the target is not on the disk any more, and neither does this one after it.
func TestQuitThroughAnOlderProgram(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		l := newLikeBefore(t, "embedded", fresh)
		defer l.aside(t, fmt.Sprintf("never connected: %v", fresh), func(t *testing.T) {
			if fresh {
				l.do("stream off")
				l.do("click one")
			}
			l.must(l.u.core.QuitSession("a", nil))
			l.u.crash()
			p := filepath.Join(l.dir, "lifecycle.json")
			raw, err := readLive(p)
			l.must(err)
			life := map[string]any{}
			l.must(json.Unmarshal(raw, &life))
			if life["targetGrant"] != nil || life["exclusiveHold"] != true || life["sessionBoot"] != nil {
				t.Fatalf("older programs go on: %s", raw)
			}
			for _, k := range []string{"quit", "holdsOlder", "sessionUp"} {
				delete(life, k)
			}
			life["sessionBoot"] = float64(l.u.core.Now().Add(-l.u.uptime()).Unix())
			raw, _ = json.Marshal(life)
			l.must(os.WriteFile(p, raw, 0o600))
			l.start("700")
			l.staysAway("an older program")
		})
	}
}
