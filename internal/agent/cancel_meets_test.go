package agent_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// quiet fails if anything is installed, for longer than that would take.
func (g *signinGateway) quiet(what string, d time.Duration) {
	g.t.Helper()
	for from := time.Now(); time.Since(from) < d; time.Sleep(50 * time.Millisecond) {
		if g.installed("one") || g.installed("two") {
			g.t.Fatal(what, "installed after", time.Since(from))
		}
		g.core.TriggerGrantsRefresh()
	}
}

// disk is what a program finds that starts now.
func (g *signinGateway) lifeOnDisk() (l struct {
	Intent                    string
	NotNow                    []string
	ExclusiveHold, HoldsOlder bool
}) {
	g.t.Helper()
	raw, err := readLive(filepath.Join(g.dir, "lifecycle.json"))
	g.must(err)
	g.must(json.Unmarshal(raw, &l))
	return l
}

// A cancellation meets every other thing that is under way at the worst moment.
func TestCancelMeets(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about two minutes")
	}
	type trial struct {
		*signinGateway
		one, two, flow, at string // the click that began the sign-in
	}
	choose := func(g *trial) error {
		_, err := g.core.Call(g.ctx, "set_exclusive_current", json.RawMessage(`{"id":"`+g.one+`",`+g.at+`}`))
		return err
	}
	hosts := func(g *trial) error {
		_, err := g.core.Call(g.ctx, "set_hosting_intent", json.RawMessage(`{"intent":"auto","id":"`+g.one+`",`+g.at+`}`))
		return err
	}
	lists := func(code int) func(*testing.T, *trial) {
		return func(t *testing.T, g *trial) {
			g.must(hosts(g))
			f := func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/agent/v1/state" {
					return false
				}
				w.WriteHeader(code)
				return true
			}
			g.instead.Store(&f)
			if err := choose(g); err == nil || !strings.Contains(err.Error(), "已选择账号") {
				t.Fatal(err)
			}
			g.cancel(g.flow, g.one, "")
			g.instead.Store(nil)
		}
	}
	for name, run := range map[string]func(*testing.T, *trial){
		"a list that a proxy refuses with 401": lists(http.StatusUnauthorized),
		"a list that a proxy refuses with 403": lists(http.StatusForbidden),
		"a request that comes later": func(t *testing.T, g *trial) {
			g.cancel(g.flow, g.one, "")
			if err := hosts(g); err == nil || g.core.Snapshot().Lifecycle.Intent != "stopped" {
				t.Fatal("begins to host", err)
			}
			if err := choose(g); err == nil {
				t.Fatal("carries out what was cancelled")
			}
		},
		"half of a request": func(t *testing.T, g *trial) {
			g.must(hosts(g))
			g.cancel(g.flow, g.one, "")
			if err := choose(g); err == nil || !strings.Contains(err.Error(), "已取消") {
				t.Fatal(err)
			}
		},
		// The button that gives up an installation stops hosting. They go on with the
		// other card, which does not get through, and the server comes back to this one.
		"an installation that is given up": func(t *testing.T, g *trial) {
			none := func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/agent/v2/stream" {
					return false
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			g.instead.Store(&none)
			g.must(hosts(g))
			g.must(choose(g))
			at := nextClick()
			_, err := g.core.Call(g.ctx, "exclusive_login_cancel", json.RawMessage(`{"id":"`+g.one+`","person":true,`+at+`}`))
			g.must(err)
			_, err = g.core.Call(g.ctx, "stop_hosting", json.RawMessage(`{`+at+`}`))
			g.must(err)
			_, err = g.core.Call(g.ctx, "set_hosting_intent", json.RawMessage(`{"intent":"auto","id":"`+g.two+`",`+nextClick()+`}`))
			g.must(err)
			g.must(g.signinGateway.choose(g.two))
			g.must(g.db.SetExclusiveCurrent(g.tenant, g.device(), g.one, "platform"))
			g.instead.Store(nil)
		},
		// Another account is only in use once all of its files are written.
		"another account that is only half installed": func(t *testing.T, g *trial) {
			g.must(hosts(g))
			g.cancel(g.flow, g.one, "")
			tried := make(chan struct{}, 99)
			agent.RefusesWrites(g.core, func(path string) error {
				if strings.HasSuffix(path, "agent-state.json") {
					tried <- struct{}{}
					return errors.New("no space left on device")
				}
				return nil
			})
			g.must(g.signinGateway.choose(g.two))
			select {
			case <-tried:
			case <-time.After(20 * time.Second):
				t.Fatal("is not installed at all")
			}
			g.must(g.core.ShutdownLocal(t.Context()))
			agent.RefusesWrites(g.core, nil)
			if l := g.lifeOnDisk(); len(l.NotNow) != 1 {
				t.Fatalf("settled by half an installation: %+v", l)
			}
			g.must(g.db.SetExclusiveCurrent(g.tenant, g.device(), g.one, "platform"))
			g.run(t)
		},
		// It connects for the other card, and by then the server has gone over.
		"a connection that brings another card": func(t *testing.T, g *trial) {
			g.must(hosts(g))
			var stage atomic.Int32
			reached := make(chan struct{}, 99)
			f := func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/agent/v2/stream" {
					return false
				}
				switch stage.Load() {
				case 0:
					reached <- struct{}{}
					w.WriteHeader(http.StatusServiceUnavailable)
					return true
				case 1:
					stage.Store(2)
					_ = g.db.SetExclusiveCurrent(g.tenant, g.device(), g.one, "platform")
				}
				return false
			}
			g.instead.Store(&f)
			g.must(choose(g))
			<-reached
			g.cancel(g.flow, g.one, "")
			g.must(g.db.SetExclusiveCurrent(g.tenant, g.device(), g.two, "platform"))
			stage.Store(1)
			g.until("does not connect", func() bool { return stage.Load() == 2 })
			g.until("says that something is wrong", func() bool {
				s := g.core.Snapshot()
				return s.ConnectionState == "disconnected" && s.LastError == ""
			})
		},
	} {
		p, g, one := newSigninTrial(t)
		defer t.Run(name, func(t *testing.T) { // once all of them are there, next to each other
			t.Parallel()
			p.ctx, g.ctx, g.t = t.Context(), t.Context(), t
			p.judging(t)
			g.login()
			o := &trial{signinGateway: g, one: one, two: g.sell("two", 28)}
			g.until("no second card", func() bool { return g.card(o.two).ID != "" })
			g.signIn(o.two, "two")
			o.at = nextClick()
			s := g.start(one)
			g.person <- g.openai.signIn("one@example.test")
			g.phase(s.Flow, agent.SigninDone)
			o.flow = s.Flow
			run(t, o)
			g.quiet(name, 4*time.Second)
			g.must(g.core.ShutdownLocal(t.Context()))
			g.run(t)
			g.quiet(name+", and a restart", 3*time.Second)
			g.host(one)
			g.comes("the next click does nothing", "one")
			if l := g.lifeOnDisk(); len(l.NotNow) > 0 || l.ExclusiveHold || l.HoldsOlder {
				t.Fatalf("does not end with that click: %+v", l)
			}
		})
	}
}

// The disk does not take it. Whoever has cancelled hears of that, and the card
// stays away as long as this program runs.
func TestCancelThatCannotBeSaved(t *testing.T) {
	_, g, one := signinTrial(t)
	at := nextClick()
	s := g.start(one)
	g.person <- g.openai.signIn("one@example.test")
	g.phase(s.Flow, agent.SigninDone)
	_, err := g.core.Call(g.ctx, "set_hosting_intent", json.RawMessage(`{"intent":"auto","id":"`+one+`",`+at+`}`))
	g.must(err)
	agent.RefusesWrites(g.core, func(path string) error {
		if strings.HasSuffix(path, "lifecycle.json") {
			return errors.New("no space left on device")
		}
		return nil
	})
	if _, err := g.core.Call(g.ctx, "exclusive_login_cancel", json.RawMessage(`{"flow":"`+s.Flow+`","id":"`+one+`","person":true,`+nextClick()+`}`)); err == nil || err.Error() != agent.CancelNotSaved {
		t.Fatal("says that it is saved")
	}
	agent.RefusesWrites(g.core, nil)
	g.must(g.db.SetExclusiveCurrent(g.tenant, g.device(), one, "platform"))
	_, _ = g.core.Call(g.ctx, "set_exclusive_current", json.RawMessage(`{"id":"`+one+`",`+at+`}`))
	g.quiet("not saved", 4*time.Second)
}

// Whoever signs out takes along what they have cancelled.
func TestCancelIsGoneWithItsUser(t *testing.T) {
	_, g, one := signinTrial(t)
	s := g.start(one)
	g.person <- g.openai.signIn("one@example.test")
	g.phase(s.Flow, agent.SigninDone)
	g.cancel(s.Flow, one, "")
	if l := g.lifeOnDisk(); len(l.NotNow) != 1 {
		t.Fatalf("the test proves nothing: %+v", l)
	}
	g.call(t, "logout", "")
	if l := g.lifeOnDisk(); len(l.NotNow) != 0 || l.HoldsOlder || !l.ExclusiveHold {
		t.Fatalf("still there: %+v", l)
	}
}
