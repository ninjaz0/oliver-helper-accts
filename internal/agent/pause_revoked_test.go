package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// restingGateway is a computer with a card that it signed in to itself, and a
// server that pauses by the score.
type restingGateway struct {
	*signinGateway
	id      string
	version int64
}

// newRestingGateway builds one. It must not run in parallel, what follows may.
func newRestingGateway(t *testing.T) *restingGateway {
	t.Helper()
	g := &restingGateway{signinGateway: newSigninGateway(t)}
	g.id = g.sell("one", 28)
	rules, err := g.db.IPRules()
	g.must(err)
	rules.Score = store.IPPause
	rules, _, err = g.db.SetIPRules(rules, nil, "platform")
	g.must(err)
	g.version = rules.Version
	g.run(t)
	g.ctx = t.Context()
	g.login()
	g.signIn(g.id, "one")
	g.host(g.id)
	g.until("not installed", func() bool { return g.installed("one") })
	g.waitAck(t, g.id)
	return g
}

func (g *restingGateway) disk() string { raw, _ := os.ReadFile(g.path); return string(raw) }

func (g *restingGateway) pause() {
	g.t.Helper()
	got, err := g.db.PauseIP(store.IPPauseRequest{DeviceID: g.device(), TenantID: g.tenant, Rule: store.IPScore, Score: 41, Mark: "m", Version: g.version, Limit: -1})
	if err != nil || got != store.IPPaused {
		g.t.Fatal(got, err)
	}
}

func (g *restingGateway) resume() {
	g.t.Helper()
	if ok, err := g.db.ResumeIP(g.device(), store.IPScore, "score"); err != nil || !ok {
		g.t.Fatal(ok, err)
	}
}

// slow waits for longer than a pause takes to arrive.
func (g *restingGateway) slow(what string, ok func(s agent.LocalSnapshot) bool) {
	g.t.Helper()
	for until := time.Now().Add(45 * time.Second); !ok(g.core.Snapshot()); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(until) {
			s := g.core.Snapshot()
			g.t.Fatalf("%s: %s %q phase=%s conflicts=%v status=%s notices=%+v disk=%.200s", what, s.ConnectionState, s.LastError,
				s.Lifecycle.DesktopPhase, s.Lifecycle.Conflicts, s.View.StatusText, s.View.Notices, g.disk())
		}
	}
}

func (g *restingGateway) stays(login string, d time.Duration) {
	g.t.Helper()
	for from := time.Now(); time.Since(from) < d; time.Sleep(50 * time.Millisecond) {
		if got := g.disk(); got != login {
			g.t.Fatalf("has %.200s, want %.200s", got, login)
		}
	}
}

func (g *restingGateway) rests() {
	g.t.Helper()
	g.slow("does not rest", func(s agent.LocalSnapshot) bool { return s.View.StatusText == "已暂停" && g.disk() == g.personal })
}

// revokeDevice does what the console does, or only the half that the computer
// has to find out by itself.
func (g *restingGateway) revokeDevice(tell bool) {
	g.t.Helper()
	id := g.device()
	_, err := g.db.RevokeDevice(id, "", "", "platform")
	g.must(err)
	if tell {
		g.hub.Disconnect(id, &hub.ServerMessage{Type: "revoked"})
	}
}

// revokedWhilePaused revokes a computer at some moment of a pause. The login of
// the user is there, nothing speaks of a pause any more, and they can sign in
// again.
func revokedWhilePaused(when string) func(*testing.T, *restingGateway) {
	return func(t *testing.T, g *restingGateway) {
		switch when {
		case "before it rests":
			g.pause()
			g.revokeDevice(true)
		case "ChatGPT stays open":
			g.app.running.Store(true)
			g.app.refuse.Store(true)
			g.pause()
			g.slow("does not wait for ChatGPT", func(s agent.LocalSnapshot) bool { return s.Lifecycle.DesktopPhase == "waiting_cleanup" })
			g.revokeDevice(true)
			time.Sleep(time.Second)
			g.app.refuse.Store(false)
			g.app.running.Store(false)
		case "restart":
			g.pause()
			g.rests()
			g.must(g.core.ShutdownLocal(context.Background()))
			g.revokeDevice(true)
			core, err := agent.NewCore(g.dir, []string{filepath.Dir(g.path)})
			g.must(err)
			core.DesktopRunning, core.Desktop, core.HostMode = g.app.running.Load, agent.NewDesktopManager(g.app), "background"
			core.OpenAI.AuthBaseURL, core.OpenAI.ChatGPTBaseURL = g.openai.URL, g.openai.URL
			agent.ShowsPage(core, g.page)
			g.core = core
			g.run(t)
			g.ctx = t.Context()
		case "no contact":
			g.pause()
			g.rests()
			g.cut.Store(true)
			g.hub.DisconnectWithCode(g.device(), 1013, "trial", nil)
			g.revokeDevice(false)
			time.Sleep(2 * time.Second)
			g.cut.Store(false)
		case "waiting to resume":
			g.pause()
			g.rests()
			g.app.running.Store(true)
			g.app.refuse.Store(true)
			g.resume()
			g.slow("does not wait to resume", func(s agent.LocalSnapshot) bool {
				return s.Lifecycle.DesktopPhase == "waiting_install" && s.View.PauseOver
			})
			g.revokeDevice(true)
		case "just over":
			g.pause()
			g.rests()
			g.resume()
			g.revokeDevice(true)
		default:
			g.pause()
			g.rests()
			g.revokeDevice(when == "resting")
		}
		g.slow("still paused, or without the login of the user", func(s agent.LocalSnapshot) bool {
			return g.disk() == g.personal && s.Pause == nil && !s.PauseOver && (s.View.StatusText == "已失效" || s.View.StatusText == "凭证过期")
		})
		if s := g.core.Snapshot(); len(s.Lifecycle.Conflicts) != 0 || s.Lifecycle.PendingReturn != nil || s.Lifecycle.DesktopPhase != "" {
			t.Fatalf("%+v", s.Lifecycle)
		}
		// What the computer had signed in to is over, also at OpenAI.
		g.sched.RunTick(t.Context())
		g.revoke()
		if n := g.openai.open(); n != 0 {
			t.Fatal("logins that still work", n)
		}

		// There may never be another sign-in on a removed computer.
		g.until("keeps the login of the revoked computer", func() bool { v, _ := g.file(g.id); return v == 0 })
		g.login()
		if g.disk() != g.personal {
			t.Fatal("signing in changed the login")
		}
		if when == "waiting to resume" {
			if !g.app.running.Load() {
				t.Fatal("closed the user's ChatGPT")
			}
			g.app.refuse.Store(false)
			g.app.running.Store(false)
		}
		// It hosts, rests and comes back like any other.
		g.signIn(g.id, "one")
		g.host(g.id)
		g.slow("does not host again", func(agent.LocalSnapshot) bool { return g.installed("one") })
		if when != "resting" {
			return
		}
		g.waitAck(t, g.id)
		g.pause()
		g.rests()
		g.resume()
		g.slow("does not come back", func(s agent.LocalSnapshot) bool { return g.installed("one") && s.Pause == nil })
	}
}

// The administrator ends the sign-in to the card while the computer rests. The
// end of the pause must not bring it back.
func endedWhilePaused(t *testing.T, g *restingGateway) {
	g.pause()
	g.rests()
	own, err := g.db.OwnLogins(g.id)
	g.must(err)
	g.must(g.db.EndDeviceLogin(g.id, own[0].ID, "platform"))
	g.until("keeps an ended login while paused", func() bool { v, _ := g.file(g.id); return v == 0 })
	g.stays(g.personal, 2*time.Second)
	g.resume()
	g.stays(g.personal, 4*time.Second)
	g.revoke()
	if n := g.openai.open(); n != 0 {
		t.Fatal("logins that still work", n)
	}
	g.signIn(g.id, "one")
	g.host(g.id)
	g.slow("cannot sign in again", func(agent.LocalSnapshot) bool { return g.installed("one") })
}

// Somebody signs in to ChatGPT over the hosted login, and then the computer is
// paused. Neither the pause nor its end may take that login away.
func pausedOverANewLogin(t *testing.T, g *restingGateway) {
	const since = `{"OPENAI_API_KEY":"signed in since"}`
	g.must(os.WriteFile(g.path, []byte(since), 0600))
	g.pause()
	g.stays(since, 14*time.Second)
	g.resume()
	g.stays(since, 5*time.Second)
	if len(g.core.Snapshot().Lifecycle.Conflicts) == 0 {
		t.Fatal("nobody asks the user")
	}
	g.call(t, "resolve_conflict", `{"action":"keep_local"}`)
	g.stays(since, 3*time.Second)
	g.host(g.id)
	g.slow("cannot go on with the card", func(agent.LocalSnapshot) bool { return g.installed("one") })
}

func TestRestingComputer(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about a minute")
	}
	scenarios := []struct {
		name string
		run  func(*testing.T, *restingGateway)
	}{
		{"the sign-in to the card is ended", endedWhilePaused},
		{"signed in over it", pausedOverANewLogin},
	}
	// The last one starts the background service again, with the settings of the
	// environment that the latest gateway left behind.
	for _, when := range []string{"resting", "unnoticed", "before it rests", "ChatGPT stays open", "no contact", "just over", "waiting to resume", "restart"} {
		scenarios = append(scenarios, struct {
			name string
			run  func(*testing.T, *restingGateway)
		}{"revoked/" + when, revokedWhilePaused(when)})
	}
	gateways := make([]*restingGateway, len(scenarios))
	for n := range scenarios {
		gateways[n] = newRestingGateway(t)
	}
	for n, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			g := gateways[n]
			g.t, g.ctx = t, t.Context()
			sc.run(t, g)
		})
	}
}
