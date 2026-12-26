package agent_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// signedInAgain is a computer that hosted a card whose login has ended. Its user
// has signed in once more, and right then the address is bad: the server does not
// let the card be used.
func signedInAgain(t *testing.T, p *ipTrial, g *signinGateway, id string) (flow string) {
	t.Helper()
	g.signIn(id, "one")
	g.host(id)
	g.until("not installed", func() bool { return g.installed("one") })
	g.openai.mu.Lock()
	for _, l := range g.openai.logins {
		l.ended = true
	}
	g.openai.mu.Unlock()
	g.skew.Store(int64(20 * time.Second)) // the next reading is due
	_, _ = g.core.Call(g.ctx, "refresh_exclusive", json.RawMessage(`{"id":"`+id+`"}`))
	g.until("goes on with a dead login", func() bool { return g.card(id).Login == store.LoginBroken && !g.installed("one") })
	s := g.start(id)
	p.entry.source.Store(badExit)
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		if _, err := g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(`{"flow":"`+s.Flow+`","field":"password"}`)); err != nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("the address does not count")
		}
	}
	g.person <- g.openai.signIn("one@example.test")
	g.phase(s.Flow, agent.SigninDone)
	if err := g.choose(id); err == nil {
		t.Fatal("used at a bad address")
	}
	return s.Flow
}

func (g *signinGateway) choose(id string) error {
	_, err := g.core.Call(g.ctx, "set_exclusive_current", json.RawMessage(`{"id":"`+id+`",`+nextClick()+`}`))
	return err
}

var clicksMade atomic.Int64

// nextClick is what the shell adds for each one.
func nextClick() string { return fmt.Sprintf(`"run":"shell","n":%d`, clicksMade.Add(1)) }

func (g *signinGateway) cancel(flow, id, params string) {
	g.t.Helper()
	if params == "" { // a person
		params = `,"person":true`
	}
	_, err := g.core.Call(g.ctx, "exclusive_login_cancel", json.RawMessage(`{"flow":"`+flow+`","id":"`+id+`",`+nextClick()+params+`}`))
	g.must(err)
}

// staysOff fails if the card is installed, for longer than that would take: if
// nobody cancels, it is there after about five seconds.
func (g *signinGateway) staysOff(what string) {
	g.t.Helper()
	for from := time.Now(); time.Since(from) < 10*time.Second; time.Sleep(100 * time.Millisecond) {
		if g.installed("one") || g.installed("two") {
			g.t.Fatal(what, "installed after", time.Since(from))
		}
		g.core.TriggerGrantsRefresh()
	}
	if s := g.core.Snapshot(); s.ConnectionState != "disconnected" || s.LastError != "" || s.Lifecycle.Intent != "auto" || s.Lifecycle.Phase != "idle" || s.Lifecycle.DesktopPhase != "" || s.View.Lifecycle.StatusLine == "正在托管" {
		g.t.Fatal(what, s.ConnectionState, s.LastError, s.Lifecycle, s.View.Lifecycle.StatusLine)
	}
}

func (g *signinGateway) comes(what, name string) {
	g.t.Helper()
	for until := time.Now().Add(40 * time.Second); !g.installed(name); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(until) {
			g.t.Fatal(what, g.core.Snapshot().ConnectionState, g.core.Snapshot().Lifecycle)
		}
	}
}

// Whoever cancels while the computer waits for a good address does not get the
// account by itself later on. The login stays, for the next click.
func TestCancelledAccountDoesNotComeByItself(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about two minutes")
	}
	for name, run := range map[string]func(t *testing.T, p *ipTrial, g *signinGateway, id, flow string){
		"nobody cancels": func(t *testing.T, p *ipTrial, g *signinGateway, _, _ string) {
			p.entry.source.Store(goodExit)
			g.comes("does not go on", "one")
		},
		"the shell ends": func(t *testing.T, p *ipTrial, g *signinGateway, id, flow string) {
			g.cancel(flow, id, `,"leaving":true`)
			p.entry.source.Store(goodExit)
			g.comes("the end of the shell counts as a click", "one")
		},
		"cancelled": func(t *testing.T, p *ipTrial, g *signinGateway, id, flow string) {
			g.until("does not wait for the login", func() bool { return g.core.Snapshot().Lifecycle.Phase == "active" })
			g.cancel(flow, id, "")
			// Programs before 0.7.4 only know the second one.
			if l := g.lifeOnDisk(); len(l.NotNow) != 1 || !l.ExclusiveHold || !l.HoldsOlder {
				t.Fatalf("not on the disk: %+v", l)
			}
			if l := g.core.Snapshot().View.Lifecycle; l.State != "idle" || l.StatusLine != "" {
				t.Fatal("still says", l.State, l.StatusLine)
			}
			p.entry.source.Store(goodExit)
			g.staysOff("cancelled")
			g.must(g.core.ShutdownLocal(t.Context()))
			g.run(t)
			g.staysOff("cancelled before a restart")
			if v, _ := g.file(id); v != 1 || g.card(id).Login != store.LoginDevice || g.openai.open() != 1 {
				t.Fatal("lost the login", v, g.card(id).Login, g.openai.open())
			}
			g.must(g.choose(id))
			g.comes("the next click does nothing", "one")
			// It is an account like any other again.
			g.must(g.core.ShutdownLocal(t.Context()))
			g.run(t)
			g.comes("does not come back after a restart", "one")
		},
		"cancelled, and another one is next": func(t *testing.T, p *ipTrial, g *signinGateway, id, flow string) {
			two := g.sell("two", 28)
			g.until("no second card", func() bool { return g.card(two).ID != "" })
			g.cancel(flow, id, "")
			p.entry.source.Store(goodExit)
			g.staysOff("cancelled")
			g.signIn(two, "two")
			g.staysOff("signing in to another one")
			// The server goes over to the other one, as it does for an empty card.
			g.must(g.db.SetExclusiveCurrent(g.tenant, g.device(), two, "platform"))
			g.comes("does not take the other one", "two")
			g.until("stays on the disk for ever", func() bool {
				l := g.lifeOnDisk()
				return len(l.NotNow) == 0 && !l.ExclusiveHold && !l.HoldsOlder
			})
			// That settles it. While the computer is off the server comes back.
			g.must(g.core.ShutdownLocal(t.Context()))
			g.must(g.db.SetExclusiveCurrent(g.tenant, g.device(), id, "platform"))
			g.run(t)
			g.comes("stays away for ever", "one")
		},
		"cancelled while ChatGPT stays open": func(t *testing.T, p *ipTrial, g *signinGateway, id, flow string) {
			p.app.running.Store(true)
			p.app.cannotAsk.Store(true)
			p.entry.source.Store(goodExit)
			g.until("does not wait for ChatGPT", func() bool { return g.core.Snapshot().Lifecycle.DesktopPhase == "waiting_install" })
			g.cancel(flow, id, "")
			g.staysOff("cancelled")
			g.must(g.choose(id))
			g.comes("the next click does nothing", "one")
		},
	} {
		p, g, id := newSigninTrial(t)
		defer t.Run(name, func(t *testing.T) { // once all of them are there, next to each other
			t.Parallel()
			p.ctx, g.ctx, g.t = t.Context(), t.Context(), t
			p.judging(t)
			g.login()
			run(t, p, g, id, signedInAgain(t, p, g, id))
		})
	}
}

// The computer has never used an account, and the click is just on its way to the
// server when somebody cancels.
func TestCancelledWhileTheServerIsAsked(t *testing.T) {
	_, g, id := signinTrial(t)
	s := g.start(id)
	g.person <- g.openai.signIn("one@example.test")
	g.phase(s.Flow, agent.SigninDone)
	g.call(t, "set_hosting_intent", `{"intent":"auto"}`)
	begun, gate := make(chan struct{}, 9), make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	slow := func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/exclusive/current") {
			begun <- struct{}{}
			<-gate
		}
		return false
	}
	g.instead.Store(&slow)
	done := make(chan error, 1)
	go func() { done <- g.choose(id) }()
	<-begun
	g.cancel(s.Flow, id, "")
	open()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "已取消") {
		t.Fatal(err)
	}
	g.staysOff("cancelled")
	g.must(g.choose(id))
	g.comes("the next click does nothing", "one")
}
