package agent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// holdRenewal has the next renewal wait after OpenAI has replaced the refresh
// token, and before the computer hears of the new one.
func (g *restingGateway) holdRenewal() (used <-chan struct{}, answer func()) {
	inner := g.openai.Config.Handler
	begun, gate := make(chan struct{}, 9), make(chan struct{})
	g.openai.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			inner.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		inner.ServeHTTP(rec, r)
		begun <- struct{}{}
		<-gate
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
	return begun, func() { close(gate) }
}

func (g *restingGateway) later(d time.Duration) {
	g.skew.Store(int64(d))
	g.offset.Store(int64(d))
}

// issued counts what OpenAI has given out: the sign-ins and the renewals.
func (g *restingGateway) issued() int {
	g.openai.mu.Lock()
	defer g.openai.mu.Unlock()
	return g.openai.n
}

func (g *restingGateway) version2() bool {
	v, _ := g.file(g.id)
	own, err := g.db.OwnLogins(g.id)
	return v == 2 && err == nil && len(own) == 1 && own[0].Version == 2
}

// restart begins again with what is on the disk.
func (g *restingGateway) restart() {
	g.t.Helper()
	core, err := agent.NewCore(g.dir, []string{filepath.Dir(g.path)})
	g.must(err)
	core.DesktopRunning, core.Desktop, core.HostMode = g.app.running.Load, agent.NewDesktopManager(g.app), "background"
	core.OpenAI.AuthBaseURL, core.OpenAI.ChatGPTBaseURL = g.openai.URL, g.openai.URL
	core.Now, core.NowMono, core.Steady = g.core.Now, g.core.NowMono, g.core.Steady
	agent.ShowsPage(core, g.page)
	g.core = core
	g.run(g.t)
	g.ctx = g.t.Context()
}

// over ends the pause the way the server does, which also delivers again.
func (g *restingGateway) over() {
	g.t.Helper()
	g.resume()
	g.sched.SyncGrantTerms([]string{g.device()})
}

const renewalDue = 7*24*time.Hour + time.Hour

// halfway begins a renewal and stops it halfway.
func (g *restingGateway) halfway() (answer func()) {
	g.t.Helper()
	used, answer := g.holdRenewal()
	g.later(renewalDue)
	g.core.TriggerGrantsRefresh()
	select {
	case <-used:
	case <-time.After(8 * time.Second):
		g.t.Fatal("no renewal")
	}
	return answer
}

// A renewal uses the old refresh token up. Whatever happens meanwhile, the new
// one must end up on this computer and on the server.
func TestRenewalUnderWay(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about half a minute")
	}
	t.Run("paused", func(t *testing.T) {
		g := newRestingGateway(t)
		answer := g.halfway()
		g.pause()
		g.until("the pause does not arrive", func() bool { return g.core.Snapshot().Pause != nil })
		answer()
		g.until("lost the renewed login", g.version2)
		g.rests()
		g.over()
		g.slow("does not come back", func(agent.LocalSnapshot) bool { return g.installed("one") })
		if g.issued() != 2 || g.openai.open() != 1 {
			t.Fatal("issued", g.issued(), "open", g.openai.open())
		}
	})
	t.Run("the program ends", func(t *testing.T) {
		g := newRestingGateway(t)
		answer := g.halfway()
		ended := make(chan error, 1)
		go func() { ended <- g.core.ShutdownLocal(context.Background()) }()
		time.Sleep(300 * time.Millisecond)
		select {
		case <-ended:
			t.Fatal("ended without the renewed login")
		default:
		}
		g.cut.Store(true) // it cannot tell the server any more
		answer()
		g.must(<-ended)
		if v, _ := g.file(g.id); v != 2 {
			t.Fatal("lost the renewed login", v)
		}
		g.cut.Store(false)
		g.restart()
		g.until("the server does not get it", g.version2)
		g.until("does not come back", func() bool { return g.installed("one") })
		if g.issued() != 2 || g.openai.open() != 1 {
			t.Fatal("issued", g.issued(), "open", g.openai.open())
		}
	})
	t.Run("revoked", func(t *testing.T) {
		g := newRestingGateway(t)
		answer := g.halfway()
		g.revokeDevice(true)
		g.slow("the own login is not back", func(agent.LocalSnapshot) bool { return g.disk() == g.personal })
		answer()
		g.stays(g.personal, 2*time.Second)
		g.login()
		g.until("keeps the login of the revoked computer", func() bool { v, _ := g.file(g.id); return v == 0 })
		g.signIn(g.id, "one")
		g.host(g.id)
		g.slow("does not host again", func(agent.LocalSnapshot) bool { return g.installed("one") })
		if v, _ := g.file(g.id); v != 1 || g.issued() != 3 {
			t.Fatal("not the new login", v, g.issued())
		}
	})
}

// The computer renewed its login, could not tell the server, and was off until
// the new access token had ended as well.
func TestRenewalReportedTooLate(t *testing.T) {
	g := newRestingGateway(t)
	answer := g.halfway()
	g.unplug()
	answer()
	g.until("not kept", func() bool { g.unplug(); v, _ := g.file(g.id); return v == 2 && g.busy.Load() == 0 })
	g.later(renewalDue + 11*24*time.Hour)
	g.cut.Store(false)
	g.slow("lost the login", func(agent.LocalSnapshot) bool {
		g.core.TriggerGrantsRefresh()
		v, _ := g.file(g.id)
		if v == 0 {
			t.Fatal("threw the login away")
		}
		// It has the new login first and tells the server right afterwards.
		own, err := g.db.OwnLogins(g.id)
		return v == 3 && g.installed("one") && err == nil && len(own) == 1 && own[0].Version == 3
	})
	own, err := g.db.OwnLogins(g.id)
	g.must(err)
	if len(own) != 1 || own[0].Version != 3 || g.issued() != 3 || g.openai.open() != 1 {
		t.Fatal("not one good login", len(own), g.issued(), g.openai.open())
	}
}

// The computer falls asleep while it reports the renewed login, and the report
// arrives when the access token in it has ended.
func TestRenewalReportSleeps(t *testing.T) {
	g := newRestingGateway(t)
	var once sync.Once
	sleep := func(r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
			once.Do(func() { g.later(renewalDue + 11*24*time.Hour) })
		}
	}
	g.asked.Store(&sleep)
	answer := g.halfway()
	answer()
	g.slow("lost the login", func(agent.LocalSnapshot) bool {
		g.core.TriggerGrantsRefresh()
		v, _ := g.file(g.id)
		if v == 0 {
			t.Fatal("threw the login away")
		}
		// It has the new login first and tells the server right afterwards.
		own, err := g.db.OwnLogins(g.id)
		return v == 3 && g.installed("one") && err == nil && len(own) == 1 && own[0].Version == 3
	})
	if own, err := g.db.OwnLogins(g.id); err != nil || len(own) != 1 || own[0].Version != 3 || g.openai.open() != 1 {
		t.Fatal("not one good login", own, err, g.openai.open())
	}
}

// The login changes on the server while the computer rests.
func TestLoginChangesWhilePaused(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about half a minute")
	}
	g := newRestingGateway(t)
	g.pause()
	g.rests()
	// The access token ends, and nobody renews it from here.
	g.unplug()
	away := 11 * 24 * time.Hour
	g.skew.Store(int64(away))
	g.slow("still connected", func(agent.LocalSnapshot) bool { g.unplug(); return g.busy.Load() == 0 && !g.hub.IsOnline(g.device()) })
	g.offset.Store(int64(away))
	own, err := g.db.OwnLogins(g.id)
	g.must(err)
	g.must(g.sched.RenewOwnLogin(t.Context(), g.id, own[0].ID, "platform"))
	g.cut.Store(false)
	g.slow("does not take over the newer version", func(agent.LocalSnapshot) bool { g.core.TriggerGrantsRefresh(); return g.version2() })
	g.stays(g.personal, 2*time.Second)
	if g.issued() != 2 {
		t.Fatal("renewed from here", g.issued())
	}
	g.over()
	g.slow("does not come back", func(agent.LocalSnapshot) bool { g.core.TriggerGrantsRefresh(); return g.installed("one") })
	if !g.version2() || g.issued() != 2 || g.openai.open() != 1 {
		t.Fatal("not the version of the server", g.issued(), g.openai.open())
	}
	_, file := g.file(g.id)
	var kept, installed struct{ Tokens agent.CodexAuthTokens }
	g.must(json.Unmarshal([]byte(file), &kept))
	g.must(json.Unmarshal([]byte(g.disk()), &installed))
	if kept.Tokens.AccessToken == "" || installed.Tokens.AccessToken != kept.Tokens.AccessToken {
		t.Fatal("installed an older version")
	}
	if a := g.card(g.id); a.Login != store.LoginDevice {
		t.Fatalf("%+v", a)
	}
}

// A pause outlives the access token. The login is renewed once it is over.
func TestPauseOutlivesTheAccessToken(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about half a minute")
	}
	g := newRestingGateway(t)
	g.pause()
	g.rests()
	g.later(12 * 24 * time.Hour)
	g.stays(g.personal, 3*time.Second)
	if v, _ := g.file(g.id); v != 1 || g.issued() != 1 {
		t.Fatal("used while paused", v, g.issued())
	}
	g.over()
	g.slow("does not come back", func(agent.LocalSnapshot) bool {
		g.core.TriggerGrantsRefresh()
		return g.installed("one") && g.version2()
	})
	if g.issued() != 2 || g.openai.open() != 1 {
		t.Fatal("issued", g.issued(), "open", g.openai.open())
	}
}
