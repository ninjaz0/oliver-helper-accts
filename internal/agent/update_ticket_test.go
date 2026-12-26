package agent_test

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// updating is a computer whose program is replaced while ChatGPT runs.
type updating struct {
	*signinGateway
	home    string
	mode    string
	skipped atomic.Int64            // uptime and clock moved forward
	wall    atomic.Int64            // the clock alone was set
	asks    time.Duration           // how long a program that starts asks about a login that it finds, a second if not said
	writes  func(path string) error // hears of every write of the program
	reset   atomic.Bool             // the computer was restarted
	stop    context.CancelFunc
	done    chan struct{}
	card    string
	parent  time.Duration // how long the process of a session waits for its shell
}

var testsBegan = time.Now()

func (u *updating) clock() time.Time { return time.Now().Add(time.Duration(u.skipped.Load())) }

func (u *updating) uptime() time.Duration {
	if u.reset.Load() {
		return time.Minute
	}
	return time.Hour + time.Since(testsBegan) + time.Duration(u.skipped.Load())
}

// runsAs says which program runs from now on. A real one knows that before it
// starts and never changes it, so all programs of a test must have ended before
// another build begins.
func runsAs(build string) {
	if agent.Build != build {
		agent.Build = build
	}
}

func keepsBuild(t *testing.T) {
	old := agent.Build
	t.Cleanup(func() { runsAs(old) })
}

// boot starts the program of a build on the same folders.
func (u *updating) boot(build string) {
	u.t.Helper()
	runsAs(build)
	c, err := agent.NewCore(u.dir, []string{u.home})
	u.must(err)
	c.OpenAI.AuthBaseURL, c.OpenAI.ChatGPTBaseURL = u.openai.URL, u.openai.URL
	if u.writes != nil {
		agent.HearsWrites(c, u.writes)
	}
	u.t.Cleanup(agent.SignsIn(c, u.page))
	c.DesktopRunning = u.app.running.Load
	c.Desktop = agent.NewDesktopManager(u.app)
	c.HostMode = u.mode
	c.Now, c.NowMono, c.Steady = func() time.Time { return u.clock().Add(time.Duration(u.wall.Load())) }, u.clock, u.clock
	agent.Uptime(c, u.uptime)
	c.AskFirst = cmp.Or(u.asks, time.Second)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	u.core, u.stop, u.done = c, stop, done
	if limit := u.parent; limit > 0 { // like serve-local
		go func() {
			if !c.AwaitParent(ctx, limit) {
				stop()
			}
		}()
	}
	go func() { defer close(done); _ = c.Run(ctx) }()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u.must(c.WaitReady(wait))
	u.t.Cleanup(func() { stop(); <-done })
}

func (u *updating) end() { u.t.Helper(); u.stop(); <-u.done }

func (u *updating) record() agent.UpdateRecord {
	app := filepath.Join(u.home, "Test.app")
	return agent.UpdateRecord{HostPID: os.Getpid(), HelperPID: os.Getpid(), App: app, Stage: agent.StagePath(app, 701), Kept: agent.StagePath(app, 701), FromBuild: 700, Build: 701, FromVersion: "0.7.0", Version: "0.7.1", Nonce: "nonce", Phase: agent.UpdatePrepared}
}

func (u *updating) prepare(force bool) (agent.PrepareUpdateResult, error) {
	raw, _ := json.Marshal(map[string]any{"record": u.record(), "force": force})
	out, err := u.core.Call(context.Background(), "prepare_update", raw)
	r, _ := out.(agent.PrepareUpdateResult)
	return r, err
}

// handOver prepares the update as soon as the program allows it.
func (u *updating) handOver() agent.PrepareUpdateResult {
	u.t.Helper()
	for until := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		r, err := u.prepare(false)
		if err == nil {
			return r
		}
		if !strings.Contains(err.Error(), agent.ErrUpdateBusy.Error()) || time.Now().After(until) {
			u.t.Fatal(err, u.core.Snapshot().Lifecycle)
		}
	}
}

func (u *updating) online() {
	u.t.Helper()
	for until := time.Now().Add(10 * time.Second); u.core.Snapshot().ConnectionState != "online"; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			s := u.core.Snapshot()
			u.t.Fatal(s.ConnectionState, s.LastError, s.Lifecycle)
		}
	}
}

// newUnused has signed in to its card, and nobody has used it yet.
func newUnused(t *testing.T, mode string) *updating {
	keepsBuild(t)
	u := &updating{signinGateway: newSigninGateway(t), mode: mode}
	u.home = filepath.Dir(u.path)
	u.ctx = t.Context()
	u.boot("700")
	u.card = u.sell("one", 5)
	u.login()
	u.signIn(u.card, "one")
	return u
}

func newUpdating(t *testing.T, mode string) *updating {
	u := newUnused(t, mode)
	u.app.running.Store(true)
	u.app.cannotAsk.Store(true)
	intent := "auto"
	if mode == "embedded" {
		intent = "session" // like Windows, and a Mac without the background service
	}
	u.call(t, "set_hosting_intent", `{"intent":"`+intent+`"}`)
	u.call(t, "set_exclusive_current", `{"id":"`+u.card+`"}`)
	u.until("not installed", func() bool { return u.installed("one") })
	u.online()
	for until := time.Now().Add(5 * time.Second); u.app.opens.Load() != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("ChatGPT was not opened again")
		}
	}
	return u
}

func ticket(dir string) string { return filepath.Join(dir, "update-ticket.json") }

func TestUpdateLeavesChatGPTAlone(t *testing.T) {
	for _, name := range []string{"background", "embedded", "background, ChatGPT closed", "embedded, ChatGPT closed"} {
		t.Run(name, func(t *testing.T) {
			mode, _, closed := strings.Cut(name, ",")
			u := newUpdating(t, mode)
			// Without ChatGPT, the program would take the login back at its end.
			u.app.running.Store(!closed)
			before, err := readLive(u.path)
			u.must(err)
			info, _ := os.Stat(u.path)
			quits := u.app.quits.Load()

			if r := u.handOver(); !r.Hosting {
				t.Fatal("hosting would end")
			}
			raw, err := readLive(ticket(u.dir))
			u.must(err)
			if fi, _ := os.Stat(ticket(u.dir)); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 || strings.Contains(string(raw), "real-rt") || strings.Contains(string(raw), "ath.") {
				t.Fatal("the ticket is not private or holds a credential")
			}
			if _, err := u.core.Call(t.Context(), "stop_hosting", nil); err == nil {
				t.Fatal("changes something during the handoff")
			}
			u.end()
			if now, _ := readLive(u.path); string(now) != string(before) {
				t.Fatal("the login was taken away")
			}
			if fi, _ := os.Stat(u.path); !fi.ModTime().Equal(info.ModTime()) {
				t.Fatal("the login was written again")
			}

			// The new program must not start before the installer is through.
			agent.Build = "701"
			c, _ := agent.NewCore(u.dir, []string{u.home})
			if c.Run(t.Context()) == nil {
				t.Fatal("started in the middle of an update")
			}
			u.must(agent.ClearUpdateRecord(u.dir))
			opened := u.app.opens.Load()
			u.boot("701")
			if _, err := os.Stat(ticket(u.dir)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the ticket can be used again")
			}
			u.online()
			u.until("not hosted any more", func() bool {
				return u.installed("one") && u.core.Snapshot().View.InstalledEmail == "one@example.test"
			})
			if u.app.quits.Load() != quits || u.app.opens.Load() != opened || u.app.running.Load() == closed {
				t.Fatalf("ChatGPT was closed: %d %d", u.app.quits.Load()-quits, u.app.opens.Load()-opened)
			}
			// Everything still works as before, also taking the login back.
			u.call(t, "stop_hosting", "")
			if now, _ := readLive(u.path); string(now) != u.personal {
				t.Fatalf("the own login did not come back: %s", now)
			}
		})
	}
}

// The background service does not come up after the update. The shell goes on with
// the login by itself instead.
func TestUpdateGoesOnInASession(t *testing.T) {
	u := newUpdating(t, "background")
	quits, opened := u.app.quits.Load(), u.app.opens.Load()
	u.handOver()
	u.end()
	if !agent.PendingHosting(u.dir) || agent.PendingSession(u.dir) || agent.SessionInterrupted(u.core) {
		t.Fatal("the shell does not learn that something is hosted")
	}
	u.must(agent.ClearUpdateRecord(u.dir))
	u.mode = "session"
	u.boot("701")
	if !u.installed("one") {
		t.Fatal("the login is gone")
	}
	agent.AttachSessionParent(u.core)
	agent.ContinueResumed(u.core)
	u.online()
	if !u.installed("one") || u.app.quits.Load() != quits || u.app.opens.Load() != opened {
		t.Fatal("ChatGPT was interrupted")
	}
	if l := u.core.Snapshot().Lifecycle; l.Intent != "auto" {
		t.Fatal("the choice of the person has changed", l.Intent)
	}
}

// crash ends the program without a chance to do anything.
func (u *updating) crash() {
	u.t.Helper()
	keep := u.t.TempDir()
	copyState(u.t, u.dir, filepath.Join(keep, "dir"))
	copyState(u.t, u.home, filepath.Join(keep, "home"))
	running := u.app.running.Swap(false)
	u.end()
	copyState(u.t, filepath.Join(keep, "dir"), u.dir)
	copyState(u.t, filepath.Join(keep, "home"), u.home)
	u.app.running.Store(running)
	u.app.quits.Store(0)
	u.app.opens.Store(0)
}

// connect has the shell of a session process appear.
func (u *updating) connect() {
	if u.mode == "session" {
		agent.AttachSessionParent(u.core)
		agent.ContinueResumed(u.core)
	}
}

// Somebody hosts for this session, as everybody does on Windows. A crash is not
// the end of it, but only a crash.
func TestSessionGoesOnAfterACrash(t *testing.T) {
	for _, mode := range []string{"embedded", "session"} {
		begin := func(t *testing.T) *updating {
			u := newUpdating(t, "embedded")
			u.mode = mode
			return u
		}
		t.Run(mode+"/crash", func(t *testing.T) {
			u := begin(t)
			u.crash()
			if !agent.SessionInterrupted(u.core) {
				t.Fatal("the shell does not learn of the session")
			}
			u.boot("700")
			u.connect()
			u.online()
			time.Sleep(500 * time.Millisecond)
			if !u.installed("one") || u.app.quits.Load() != 0 || u.app.opens.Load() != 0 {
				t.Fatal("ChatGPT was interrupted", u.app.quits.Load(), u.app.opens.Load())
			}
			if l := u.core.Snapshot().Lifecycle; l.Intent != "session" {
				t.Fatal("the choice of the person has changed", l.Intent)
			}
		})
		t.Run(mode+"/no network", func(t *testing.T) {
			u := begin(t)
			u.crash()
			u.app.running.Store(false)
			u.unplug()
			u.boot("700")
			u.connect()
			u.until("keeps the login without an answer", func() bool { raw, _ := readLive(u.path); return string(raw) == u.personal })
		})
		for name, change := range map[string]func(*updating){
			"computer restarted": func(u *updating) { u.reset.Store(true) },
			"ended by the administrator": func(u *updating) {
				own, err := u.db.OwnLogins(u.card)
				u.must(err)
				u.must(u.db.EndDeviceLogin(u.card, own[0].ID, "platform"))
			},
			"own login since": func(u *updating) { u.must(os.WriteFile(u.path, []byte(u.personal), 0o600)) },
		} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				u := begin(t)
				u.crash()
				u.app.running.Store(false)
				change(u)
				u.boot("700")
				u.connect()
				u.until("the own login is not there", func() bool { raw, _ := readLive(u.path); return string(raw) == u.personal })
				time.Sleep(700 * time.Millisecond)
				if raw, _ := readLive(u.path); string(raw) != u.personal || u.core.Snapshot().ConnectionState == "online" {
					t.Fatal("hosts by itself", u.core.Snapshot().ConnectionState)
				}
			})
		}
		t.Run(mode+"/quit in order", func(t *testing.T) {
			u := begin(t)
			u.app.running.Store(false)
			u.end()
			if agent.SessionInterrupted(u.core) {
				t.Fatal("the shell would start the session again")
			}
			u.boot("700")
			u.connect()
			time.Sleep(700 * time.Millisecond)
			if raw, _ := readLive(u.path); string(raw) != u.personal || u.core.Snapshot().ConnectionState != "disconnected" {
				t.Fatal("hosts by itself", u.core.Snapshot().ConnectionState)
			}
		})
	}
}

// The process of a session ends together with its shell, also if that crashes.
// The next one goes on with the same account, unless the person had quit.
func TestSessionAfterItsShellIsGone(t *testing.T) {
	for _, quits := range []bool{false, true} {
		u := newUpdating(t, "embedded")
		u.app.running.Store(false)
		u.crash()
		u.mode = "session"
		u.boot("700")
		u.connect()
		u.online()
		if quits {
			u.call(t, "prepare_shutdown", "")
		}
		agent.LoseSessionParent(u.core)
		u.end()
		if raw, _ := readLive(u.path); string(raw) != u.personal {
			t.Fatal("the session did not end")
		}
		if agent.SessionInterrupted(u.core) == quits {
			t.Fatal("the shell learns the wrong thing, the person has quit:", quits)
		}
		u.boot("700")
		u.connect()
		if quits {
			time.Sleep(700 * time.Millisecond)
			if raw, _ := readLive(u.path); string(raw) != u.personal {
				t.Fatal("hosts although the person had quit")
			}
			continue
		}
		u.until("does not go on", func() bool { return u.installed("one") })
	}
}

// The same while ChatGPT is open. Nobody asks it to quit when the shell is gone,
// so the login is still in place, and the next session simply goes on with it.
func TestSessionGoesOnWhileChatGPTIsOpen(t *testing.T) {
	begin := func(t *testing.T) *updating {
		u := newUpdating(t, "embedded")
		u.crash()
		u.mode = "session"
		u.boot("700")
		u.connect()
		u.online()
		agent.LoseSessionParent(u.core)
		u.end()
		if !u.installed("one") || !agent.SessionInterrupted(u.core) {
			t.Fatal("not left as it was")
		}
		u.app.cannotAsk.Store(false) // like ChatGPT on a Mac, the only system with such a process
		u.app.quits.Store(0)
		u.app.opens.Store(0)
		return u
	}
	t.Run("goes on", func(t *testing.T) {
		u := begin(t)
		u.boot("700")
		u.connect()
		u.online()
		time.Sleep(700 * time.Millisecond)
		if quits, opens := u.app.quits.Load(), u.app.opens.Load(); !u.installed("one") || quits != 0 || opens != 0 {
			t.Fatal("ChatGPT was closed and opened", quits, opens)
		}
	})
	t.Run("ended meanwhile", func(t *testing.T) {
		u := begin(t)
		own, err := u.db.OwnLogins(u.card)
		u.must(err)
		u.must(u.db.EndDeviceLogin(u.card, own[0].ID, "platform"))
		u.boot("700")
		u.connect()
		u.until("keeps the login", func() bool { raw, _ := readLive(u.path); return string(raw) == u.personal })
	})
	t.Run("the login was being changed", func(t *testing.T) {
		u := begin(t)
		path := filepath.Join(u.dir, "lifecycle.json")
		raw, err := readLive(path)
		u.must(err)
		touched := strings.Replace(string(raw), `"phase": "restoring",`, `"phase": "restoring_files",`, 2)
		if touched == string(raw) {
			t.Fatal("no operation is left", string(raw))
		}
		u.must(os.WriteFile(path, []byte(touched), 0o600))
		u.boot("700")
		u.connect()
		u.until("goes on in the middle of a change", func() bool { return u.app.quits.Load() > 0 })
	})
}

// If the next session may not go on, it puts the own login back before its shell
// can connect. ChatGPT takes its time to quit then, which is no reason to end.
func TestSessionStartsWithASlowChatGPT(t *testing.T) {
	begin := func(t *testing.T) *updating {
		u := newUpdating(t, "embedded")
		u.crash()
		path := filepath.Join(u.dir, "lifecycle.json")
		var l map[string]any
		raw, err := readLive(path)
		u.must(err)
		u.must(json.Unmarshal(raw, &l))
		l["recoveryCheck"] = true // it has crashed while it asked the server
		raw, _ = json.Marshal(l)
		u.must(os.WriteFile(path, raw, 0o600))
		u.app.cannotAsk.Store(false)
		u.app.quitting.Store(int64(2 * time.Second))
		u.mode, u.parent = "session", 500*time.Millisecond
		u.boot("700")
		if raw, _ := readLive(u.path); string(raw) != u.personal || u.app.quits.Load() != 1 {
			t.Fatal("did not put the own login back", u.app.quits.Load())
		}
		return u
	}
	t.Run("connects", func(t *testing.T) {
		u := begin(t)
		u.connect()
		u.until("ChatGPT stays closed", func() bool { return u.app.opens.Load() == 1 && u.app.running.Load() })
		time.Sleep(time.Second)
		if !u.core.Ready() {
			t.Fatal("ended although its shell is there")
		}
	})
	t.Run("nobody connects", func(t *testing.T) {
		u := begin(t)
		select {
		case <-u.done:
		case <-time.After(30 * time.Second):
			t.Fatal("goes on without a shell")
		}
		if raw, _ := readLive(u.path); string(raw) != u.personal {
			t.Fatal("a login was left behind")
		}
	})
}

// Whatever does not match the ticket leads to the recovery after a crash: hosting
// continues only after the server has agreed, or else the login goes back. If the
// computer was started again as well, it goes back at once.
func TestUpdateTicketRefused(t *testing.T) {
	for name, change := range map[string]func(*updating){
		"computer restarted": func(u *updating) { u.reset.Store(true) },
		"clock changed": func(u *updating) {
			raw, _ := readLive(ticket(u.dir))
			var t map[string]any
			_ = json.Unmarshal(raw, &t)
			t["writtenAt"] = time.Now().Add(-time.Hour)
			raw, _ = json.Marshal(t)
			u.must(os.WriteFile(ticket(u.dir), raw, 0o600))
		},
		"another build": func(u *updating) {
			raw, _ := readLive(ticket(u.dir))
			u.must(os.WriteFile(ticket(u.dir), []byte(strings.Replace(string(raw), "[700,701]", "[699,702]", 1)), 0o600))
		},
		"broken ticket": func(u *updating) { u.must(os.WriteFile(ticket(u.dir), []byte("{"), 0o600)) },
		"no ticket":     func(u *updating) { u.must(os.Remove(ticket(u.dir))) },
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdating(t, "embedded")
			u.app.running.Store(false)
			u.handOver()
			u.end()
			change(u)
			u.must(agent.ClearUpdateRecord(u.dir))
			u.unplug()
			u.boot("701")
			if now, _ := readLive(u.path); name == "computer restarted" && string(now) != u.personal {
				t.Fatalf("the hosted login stayed: %.200s", now)
			}
			u.until("the hosted login stays without an answer", func() bool { now, _ := readLive(u.path); return string(now) == u.personal })
			if _, err := os.Stat(ticket(u.dir)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the ticket is still there")
			}
		})
	}
	t.Run("signed in elsewhere", func(t *testing.T) {
		u := newUpdating(t, "embedded")
		u.app.running.Store(false)
		u.handOver()
		u.end()
		own := `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-mine"}`
		u.must(os.WriteFile(u.path, []byte(own), 0o600))
		u.must(agent.ClearUpdateRecord(u.dir))
		u.boot("701")
		time.Sleep(100 * time.Millisecond)
		if now, _ := readLive(u.path); string(now) != own {
			t.Fatalf("overwrote a login of the person: %.200s", now)
		}
	})
}

// The login may stay no longer than the last confirmation allowed, also if the
// server cannot be reached after the update.
func TestUpdateTicketRunsOut(t *testing.T) {
	u := newUpdating(t, "embedded")
	u.app.running.Store(false)
	u.handOver()
	u.end()
	u.cut.Store(true)
	u.must(agent.ClearUpdateRecord(u.dir))
	u.boot("701")
	time.Sleep(300 * time.Millisecond)
	if !u.installed("one") {
		t.Fatal("lost the login although the time is not over")
	}
	u.skipped.Add(int64(25 * time.Hour))
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if now, _ := readLive(u.path); string(now) == u.personal {
			return
		}
		if time.Now().After(until) {
			t.Fatal("the login stayed after its time")
		}
	}
}

// An update that takes longer than the login may stay without contact does not
// take it away before the server was asked. Neither does one that had to go ahead
// while the server did not answer.
func TestLateUpdateAsksFirst(t *testing.T) {
	for _, mode := range []string{"background", "embedded"} {
		for _, name := range []string{"slow", "forced without the server", "no server afterwards", "forced by 0.7.1"} {
			if name == "forced by 0.7.1" && mode == "embedded" {
				continue // It leaves no ticket, and a session does not begin by itself.
			}
			t.Run(mode+", "+name, func(t *testing.T) {
				u := newUpdating(t, mode)
				quits := u.app.quits.Load()
				switch name {
				case "forced without the server", "forced by 0.7.1":
					u.cut.Store(true)
					u.core.AskFirst = time.Minute
					u.skipped.Add(int64(25 * time.Hour))
					for until := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
						if _, err := u.prepare(false); err != nil && strings.Contains(err.Error(), agent.ErrUpdateBusy.Error()) {
							break
						}
						if time.Now().After(until) {
							t.Fatal("does not wait for the server")
						}
					}
					r, err := u.prepare(true)
					u.must(err)
					if !r.Hosting {
						t.Fatal("hosting would end")
					}
					u.end()
					u.cut.Store(false)
					if name == "forced by 0.7.1" {
						u.must(os.Remove(ticket(u.dir)))
						// That version also left no record of a live check.
						path := filepath.Join(u.dir, "lifecycle.json")
						raw, err := readLive(path)
						u.must(err)
						var life map[string]json.RawMessage
						u.must(json.Unmarshal(raw, &life))
						delete(life, "checkSpent")
						raw, err = json.Marshal(life)
						u.must(err)
						u.must(os.WriteFile(path, raw, 0600))
					}
				default:
					u.handOver()
					u.end()
					u.skipped.Add(int64(25 * time.Hour))
					u.cut.Store(name == "no server afterwards")
				}
				u.must(agent.ClearUpdateRecord(u.dir))
				u.boot("701")
				if name == "no server afterwards" {
					for until := time.Now().Add(8 * time.Second); u.core.Snapshot().Lifecycle.DesktopPhase != "waiting_cleanup"; time.Sleep(20 * time.Millisecond) {
						if time.Now().After(until) {
							t.Fatal("the login stayed after its time")
						}
					}
					return // ChatGPT runs and cannot ask, see TestReturnAfterTheLimitRestartsOnce.
				}
				u.online()
				time.Sleep(500 * time.Millisecond)
				if !u.installed("one") || u.app.quits.Load() != quits {
					t.Fatal("closed ChatGPT", u.app.quits.Load()-quits)
				}
			})
		}
	}
}

// If the installer never starts, the old program goes on as if nothing was.
func TestUpdateHandoffWithdrawn(t *testing.T) {
	for _, how := range []string{"record removed", "patience"} {
		t.Run(how, func(t *testing.T) {
			u := newUpdating(t, "background")
			quits := u.app.quits.Load()
			u.handOver()
			if how == "patience" {
				u.core.ExpireHandoff()
			} else {
				u.must(agent.ClearUpdateRecord(u.dir))
				u.call(t, "get_snapshot", "")
			}
			u.online()
			if _, err := os.Stat(ticket(u.dir)); !errors.Is(err, os.ErrNotExist) || !u.installed("one") || u.app.quits.Load() != quits {
				t.Fatal("not as before")
			}
			// An end now is a real one and gives the login back.
			u.app.running.Store(false)
			u.end()
			if now, _ := readLive(u.path); string(now) != u.personal {
				t.Fatal("the hosted login stayed")
			}
		})
	}
	t.Run("installer has taken over", func(t *testing.T) {
		u := newUpdating(t, "background")
		u.handOver()
		r := u.record()
		r.Phase = agent.UpdateReady
		u.must(r.Save(u.dir))
		u.core.ExpireHandoff()
		if _, err := os.Stat(ticket(u.dir)); err != nil {
			t.Fatal("withdrew an update that is being installed")
		}
	})
}

func TestUpdateWaitsForSignIn(t *testing.T) {
	u := newUpdating(t, "embedded")
	second := u.sell("two", 5)
	s := u.start(second)
	if _, err := u.prepare(false); err == nil || !strings.Contains(err.Error(), agent.ErrUpdateBusy.Error()) {
		t.Fatal(err)
	}
	if _, err := u.prepare(true); err != nil {
		t.Fatal(err)
	}
	if u.ended.Load() == 0 {
		t.Fatal("the sign-in goes on", s.Flow)
	}
}

// Too old for too long: the login goes back, nothing can begin, and everything is
// as before once the lock is gone.
func TestUpdateLock(t *testing.T) {
	for _, mode := range []string{"background", "embedded"} {
		t.Run(mode, func(t *testing.T) {
			u := newUpdating(t, mode)
			opened := u.app.opens.Load()
			u.call(t, "set_update_lock", `{"locked":true}`)
			if now, _ := readLive(u.path); string(now) != u.personal {
				t.Fatalf("still hosted: %.200s", now)
			}
			if _, err := u.core.Call(t.Context(), "set_exclusive_current", json.RawMessage(`{"id":"`+u.card+`"}`)); err == nil {
				time.Sleep(300 * time.Millisecond)
				if u.installed("one") {
					t.Fatal("hosts although it is locked")
				}
			}
			u.call(t, "set_update_lock", `{"locked":true}`) // again changes nothing
			// ChatGPT was closed to take the login back, and is open again. Nobody
			// has asked for anything now, so it is not closed once more.
			u.until("ChatGPT was not opened again", func() bool { return u.app.running.Load() && u.app.opens.Load() > opened })
			quits := u.app.quits.Load()
			u.call(t, "set_update_lock", `{"locked":false}`)
			u.until("does not wait for ChatGPT", func() bool { return u.core.Snapshot().Lifecycle.DesktopPhase == "waiting_install" })
			if u.installed("one") || !u.app.running.Load() || u.app.quits.Load() != quits {
				t.Fatal("ChatGPT was interrupted")
			}
			u.app.running.Store(false) // the person closes it
			u.until("does not go on", func() bool { return u.installed("one") })
		})
	}
}

// The disk is full while the login is taken back. This program writes nothing any
// more then. A repeated lock must not take that for done, and the next start
// finishes it.
func TestUpdateLockIsNotDoneWithTheLoginThere(t *testing.T) {
	u := newUpdating(t, "background")
	var full atomic.Bool
	full.Store(true)
	agent.RefusesWrites(u.core, func(string) error {
		if full.Load() {
			return errors.New("no space left on device")
		}
		return nil
	})
	if _, err := u.core.Call(t.Context(), "set_update_lock", json.RawMessage(`{"locked":true}`)); err == nil {
		t.Fatal("says that it worked")
	}
	if now, _ := readLive(u.path); string(now) == u.personal {
		t.Fatal("the test proves nothing")
	}
	if _, err := u.core.Call(t.Context(), "set_update_lock", json.RawMessage(`{"locked":true}`)); err == nil {
		t.Fatal("takes it for done")
	}
	if !u.core.Snapshot().UpdateLocked {
		t.Fatal("the next shell cannot see the lock")
	}
	full.Store(false)
	u.end()
	u.app.running.Store(false)
	u.boot("700")
	u.call(t, "set_update_lock", `{"locked":true}`)
	if now, _ := readLive(u.path); string(now) != u.personal {
		t.Fatalf("still hosted: %.200s", now)
	}
}

// The window that asked for the lock is gone. Nothing stays locked for ever.
func TestUpdateLockEndsWithItsShell(t *testing.T) {
	u := newUpdating(t, "background")
	u.app.running.Store(false)
	u.call(t, "set_update_lock", `{"locked":true}`)
	if u.installed("one") {
		t.Fatal("still hosted")
	}
	u.core.ShellDisappears()
	if u.core.Snapshot().UpdateLocked {
		t.Fatal("still locked")
	}
	u.until("does not go on", func() bool { return u.installed("one") })
}

// Whoever signs in again is another computer to the server, which has to hear
// that the release did not work here. An answer like "too many requests" is none.
func TestOutcomeReachesTheServer(t *testing.T) {
	u := newUpdating(t, "background")
	u.must(agent.UpdateNotes{Refused: []int{699, 701}, Last: &agent.UpdateOutcome{Result: "undone", From: 700, Build: 701, At: time.Now()}}.Save(u.dir))
	known := func() bool {
		d, err := u.db.ClientDevice(u.core.Snapshot().Config.DeviceID)
		if err != nil || d.Result != "undone" || d.ResultBuild != 701 {
			return false
		}
		for _, build := range []int{699, 701} { // not only the last one
			if yes, err := u.db.ClientRefuses(u.core.Snapshot().Config.DeviceID, build); err != nil || !yes {
				return false
			}
		}
		return true
	}
	u.core.Report(t.Context())
	if !known() {
		t.Fatal("not reported")
	}
	first := u.core.Snapshot().Config.DeviceID
	u.call(t, "logout", "{}")
	u.login()
	if u.core.Snapshot().Config.DeviceID == first {
		t.Fatal("the test proves nothing")
	}
	u.core.Report(t.Context())
	if !known() {
		t.Fatal("the server knows nothing about the new computer")
	}

	for status, again := range map[int]bool{429: true, 408: true, 401: true, 426: true, 502: true, 400: false, 404: false, 200: false} {
		asked := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked++; w.WriteHeader(status) }))
		c := agent.ReportsTo(t, srv.URL)
		c.Report(t.Context())
		c.Report(t.Context())
		srv.Close()
		if asked != map[bool]int{true: 2, false: 1}[again] {
			t.Errorf("%d: asked %d times", status, asked)
		}
	}
}

// Versions without a build must always update.
// That must not look like the end of their login.
func TestLegacyClientIsToldToUpdate(t *testing.T) {
	u := newUpdating(t, "background")
	u.app.running.Store(false)
	u.end()
	u.boot("") // like 0.6.0
	u.until("not told", func() bool {
		s := u.core.Snapshot()
		return s.ConnectionState == "reconnecting" && strings.Contains(s.LastError, "需要更新")
	})
	if s := u.core.Snapshot(); !s.Enrolled || s.Lifecycle.Intent != "auto" {
		t.Fatalf("%+v", s.Lifecycle)
	}
	u.end()
	u.boot("700")
	u.online()
}

// The real server and the real client agree on every step of a push.
func TestPushReachesTheComputer(t *testing.T) {
	releases := t.TempDir()
	pub, priv, _ := ed25519.GenerateKey(nil)
	keys := []update.ReleaseKey{{Name: "main", Public: pub}}
	gatewayConfig = func(c *server.Config) { c.ReleasesDir, c.ReleaseKeys = releases, keys }
	defer func() { gatewayConfig = nil }()

	blob := []byte("a compressed program")
	sum := hexSHA(blob)
	r := update.Release{Product: update.Product, Version: "0.7.1", Build: 701, PublishedAt: "2026-12-24T00:00:00Z", Windows: map[string]*update.BundleRelease{}}
	program := &update.BundleRelease{Files: []update.FileArtifact{{
		Path: update.WindowsProgram, SHA256: hexSHA([]byte("program")), Size: 7, Mode: 0o755, GzURL: "/downloads/files/" + sum + ".gz", GzSHA256: sum, GzSize: int64(len(blob))}}}
	r.Windows["amd64"] = program
	r.MacOS = &update.BundleRelease{}
	for _, p := range []string{"Contents/MacOS/OliverACCTS", "Contents/Helpers/accts-agent", "Contents/Info.plist", "Contents/_CodeSignature/CodeResources"} {
		f := program.Files[0]
		f.Path = p
		r.MacOS.Files = append(r.MacOS.Files, f)
	}
	payload, _ := json.Marshal(r)
	signed, err := update.SignRelease(payload, priv)
	if err != nil {
		t.Fatal(err)
	}
	for p, data := range map[string][]byte{"files/" + sum + ".gz": blob, "signed/701.json": signed} {
		p = filepath.Join(releases, p)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	u := newUpdating(t, "background")
	src, err := agent.SourceWithKeys(u.dir, keys)
	u.must(err)
	defer src.Close()
	if p, err := src.Policy(t.Context()); err != nil || p.Build != 0 {
		t.Fatal(p, err)
	}
	yes := true
	u.must(u.db.UpdateTenant(u.tenant, store.TenantInput{Name: "demo", Username: "demo", MaxDevices: 2, UserKind: "exclusive", Insider: &yes}, "platform"))
	u.must(u.db.PushClientTest(701, "0.7.1", "platform"))
	u.until("the computer does not hear about it", func() bool {
		p := u.core.Snapshot().ClientUpdate
		return p != nil && *p == agent.UpdatePolicy{Build: 701, Required: true, Spread: 600}
	})
	// Right before it installs something, the computer asks with its login.
	mine, err := agent.SourceWithKeys(u.dir, keys)
	u.must(err)
	defer mine.Close()
	if p, err := mine.Policy(t.Context()); err != nil || p.Build != 701 {
		t.Fatal(p, err)
	}
	u.must(u.db.HoldClientUpdate("x", "platform"))
	if p, err := mine.Policy(t.Context()); err != nil || p.Build != 0 {
		t.Fatal("does not hear at once that it is held", p, err)
	}
	u.must(u.db.PushClientTest(701, "0.7.1", "platform"))
	got, err := src.Release(t.Context(), 701)
	if err != nil || got.Version != "0.7.1" {
		t.Fatal(got, err)
	}
	if _, err := src.Release(t.Context(), 702); !errors.Is(err, agent.ErrUpdateServer) {
		t.Fatal(err)
	}

	// The next program tells how it went, once.
	u.must(agent.UpdateNotes{Last: &agent.UpdateOutcome{Result: "updated", From: 700, Build: 701, At: time.Now()}}.Save(u.dir))
	u.until("the server does not hear about it", func() bool {
		d, err := u.db.ClientDevice(u.core.Snapshot().Config.DeviceID)
		return err == nil && d.Result == "updated" && d.ResultBuild == 701 && d.Build == 700
	})
	u.must(u.db.PromoteClient(701, "0.7.1", nil, false, "platform"))
	if p, err := src.Policy(t.Context()); err != nil || p.Build != 701 || !p.Required {
		t.Fatal(p, err)
	}
}

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
