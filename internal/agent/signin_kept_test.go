package agent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// keptSignIn is a computer whose sign-in the server has not heard of.
func keptSignIn(t *testing.T) (*signinGateway, string) {
	t.Helper()
	g := newSigninGateway(t)
	id := g.sell("one", 28)
	g.run(t)
	g.ctx = t.Context()
	g.login()
	s := g.start(id)
	g.cut.Store(true)
	g.person <- g.openai.signIn("one@example.test")
	g.until("no answer", func() bool {
		s, _ = g.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
		return s.Phase == agent.SigninFailed
	})
	if v, _ := g.file(id); v != 1 || !s.Kept || !strings.Contains(s.Error, "不用重新登录") || g.openai.open() != 1 {
		t.Fatalf("%d %+v", v, s)
	}
	return g, id
}

func (g *signinGateway) finds(what string, ok func() bool) {
	g.t.Helper()
	for until := time.Now().Add(30 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(until) {
			v, _ := g.file(g.card("").ID)
			g.t.Fatal(what, g.core.Snapshot().ExclusiveState, v, g.openai.open())
		}
		g.core.TriggerGrantsRefresh()
	}
}

// A gateway or a proxy on the way refuses in words of its own. OpenAI has given
// the login by then, and nobody should have to sign in again.
func TestSignInOutlivesAGateway(t *testing.T) {
	for name, tc := range map[string]struct {
		status     int
		kind, body string
	}{
		"blocked":   {403, "text/html", "<html>blocked</html>"},
		"too large": {413, "", ""},
		"its own":   {400, "application/json", `{"code":"policy","error":"no"}`},
	} {
		t.Run(name, func(t *testing.T) {
			g := newSigninGateway(t)
			id := g.sell("one", 5)
			var refused atomic.Int32
			var open atomic.Bool
			inner := g.server.Config.Handler
			g.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if open.Load() || !strings.HasSuffix(r.URL.Path, "/exclusive/login/result") {
					inner.ServeHTTP(w, r)
					return
				}
				refused.Add(1)
				w.Header().Set("Content-Type", tc.kind)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			g.run(t)
			g.login()
			s := g.start(id)
			g.person <- g.openai.signIn("one@example.test")
			g.until("no answer", func() bool {
				s, _ = g.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
				return s.Phase == agent.SigninFailed
			})
			if v, _ := g.file(id); v != 1 || !s.Kept || g.openai.open() != 1 || refused.Load() < 3 {
				t.Fatalf("threw the login away: %d %+v", v, s)
			}
			open.Store(true)
			g.finds("not sent later", func() bool { return g.card(id).Login == store.LoginDevice })
			g.host(id)
			g.until("not installed", func() bool { return g.installed("one") })
			if g.openai.open() != 1 || g.begun.Load() != 1 {
				t.Fatal(g.openai.open(), g.begun.Load())
			}
		})
	}
}

// However long the computer was without a network, also after the access token
// has ended.
func TestSignInReportedLate(t *testing.T) {
	if testing.Short() {
		t.Skip("takes half a minute")
	}
	for name, away := range map[string]time.Duration{"hours": 3 * time.Hour, "until the token has ended": 11 * 24 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			g, id := keptSignIn(t)
			g.server.CloseClientConnections()
			g.skew.Store(int64(away))
			g.offset.Store(int64(away))
			g.cut.Store(false)
			g.finds("not sent later", func() bool { return g.card(id).Login == store.LoginDevice })
			own, err := g.db.OwnLogins(id)
			g.must(err)
			if ended := away > 10*24*time.Hour; g.openai.renewed.Load() != map[bool]int32{true: 1}[ended] {
				t.Fatal("renewed", g.openai.renewed.Load())
			}
			if len(own) != 1 || g.openai.open() != 1 || g.begun.Load() != 1 {
				t.Fatal(own, g.openai.open(), g.begun.Load())
			}
			g.host(id)
			g.until("not installed", func() bool { return g.installed("one") })
		})
	}
}

// Somebody clicks once more before the server has heard of it.
func TestSignInAgainFinishesTheEarlierOne(t *testing.T) {
	g, id := keptSignIn(t)
	s, err := g.ask("exclusive_login_start", map[string]string{"id": id})
	g.must(err)
	g.until("does not answer", func() bool {
		s, _ = g.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
		return s.Phase == agent.SigninFailed
	})
	if !s.Kept || g.openai.open() != 1 || g.begun.Load() != 1 {
		t.Fatalf("without a network: %+v", s)
	}
	g.cut.Store(false)
	s, err = g.ask("exclusive_login_start", map[string]string{"id": id})
	g.must(err)
	g.phase(s.Flow, agent.SigninDone)
	if g.openai.open() != 1 || g.begun.Load() != 1 || g.card(id).Login != store.LoginDevice {
		t.Fatal("signs in twice", g.openai.open(), g.begun.Load())
	}
}

// What was settled in between counts more than a login that comes late. Then
// nobody has it any more.
func TestSignInThatIsOverStaysOver(t *testing.T) {
	for name, settle := range map[string]func(g *signinGateway, id string) error{
		"other data": func(g *signinGateway, id string) error {
			return g.db.EditExclusive(id, store.ExclusiveEdit{Password: "another-password"}, "platform")
		},
		"the service has ended": func(g *signinGateway, _ string) error {
			g.server.CloseClientConnections()
			g.skew.Store(int64(29 * 24 * time.Hour))
			g.offset.Store(int64(29 * 24 * time.Hour))
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, id := keptSignIn(t)
			g.must(settle(g, id))
			g.cut.Store(false)
			g.finds("is kept", func() bool { v, _ := g.file(id); return v == 0 && g.openai.open() == 0 })
			if own, err := g.db.OwnLogins(id); err != nil || len(own) != 0 {
				t.Fatal("came back", own, err)
			}
		})
	}
}

// answerLost is a computer whose sign-in the server has taken, without the
// answer getting through. used counts the refresh tokens that OpenAI gets.
func answerLost(t *testing.T) (g *signinGateway, id string, used *atomic.Int32) {
	t.Helper()
	g, used = newSigninGateway(t), new(atomic.Int32)
	id = g.sell("one", 28)
	openai := g.openai.Config.Handler
	g.openai.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			used.Add(1)
		}
		openai.ServeHTTP(w, r)
	})
	server := g.server.Config.Handler
	g.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.cut.Load() || !strings.HasSuffix(r.URL.Path, "/exclusive/login/result") {
			server.ServeHTTP(w, r)
			return
		}
		server.ServeHTTP(httptest.NewRecorder(), r)
		g.cut.Store(true)
		panic(http.ErrAbortHandler)
	})
	g.run(t)
	g.ctx = t.Context()
	g.login()
	s := g.start(id)
	g.person <- g.openai.signIn("one@example.test")
	g.until("no answer", func() bool {
		s, _ = g.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
		return s.Phase == agent.SigninFailed
	})
	own, err := g.db.OwnLogins(id)
	g.must(err)
	if v, _ := g.file(id); v != 1 || !s.Kept || len(own) != 1 || own[0].Version != 1 {
		t.Fatalf("%d %+v %v", v, s, own)
	}
	if waits := g.core.Snapshot().View.SigninWaits; len(waits) != 1 || waits[0] != id {
		t.Fatal("the pages do not hear that it waits", waits)
	}
	return g, id, used
}

func (g *signinGateway) later(d time.Duration) {
	g.server.CloseClientConnections()
	g.skew.Store(int64(d))
	g.offset.Store(int64(d))
}

// The administrator has renewed the login since. What this computer has is used
// up by then, and OpenAI must not see it again.
func TestSignInAnswerLostAndRenewedByTheServer(t *testing.T) {
	g, id, used := answerLost(t)
	g.later(11 * 24 * time.Hour)
	own, err := g.db.OwnLogins(id)
	g.must(err)
	g.must(g.sched.RenewOwnLogin(t.Context(), id, own[0].ID, "platform"))
	g.cut.Store(false)
	g.finds("does not get the newer one", func() bool { v, text := g.file(id); return v == 2 && !strings.Contains(text, `"owed"`) })
	if used.Load() != 1 || g.openai.open() != 1 || g.begun.Load() != 1 {
		t.Fatal("used up a refresh token", used.Load(), g.openai.open(), g.begun.Load())
	}
	if waits := g.core.Snapshot().View.SigninWaits; len(waits) != 0 {
		t.Fatal("still waits", waits)
	}
	g.host(id)
	g.until("not installed", func() bool { return g.installed("one") })
}

// Nobody has renewed it, and the way to the server is bad when somebody clicks.
// The login is there, so nothing says that the account is no good.
func TestSignInAnswerLostAndClickedAgain(t *testing.T) {
	g, id, used := answerLost(t)
	g.later(11 * 24 * time.Hour)
	refuse := func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
			return false
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	g.instead.Store(&refuse)
	g.cut.Store(false)
	s, err := g.ask("exclusive_login_start", map[string]string{"id": id})
	g.must(err)
	g.phase(s.Flow, agent.SigninDone)
	if v, _ := g.file(id); v != 2 || used.Load() != 1 || g.openai.open() != 1 || g.begun.Load() != 1 {
		t.Fatal(v, used.Load(), g.openai.open(), g.begun.Load())
	}
	g.instead.Store(nil)
	g.finds("the server does not get it", func() bool {
		own, err := g.db.OwnLogins(id)
		return err == nil && len(own) == 1 && own[0].Version == 2
	})
	g.host(id)
	g.until("not installed", func() bool { return g.installed("one") })
}

// OpenAI gives the login while a slow request for another card is under way. The
// end of the program does not cost it, but whoever cancels does not get it.
func TestSignInAtTheLastMoment(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(*signinGateway, agent.CardSignin) error
		kept int
	}{
		"the program ends": {func(g *signinGateway, _ agent.CardSignin) error {
			go func() { _ = g.core.ShutdownLocal(context.Background()) }()
			return nil
		}, 1},
		"cancelled": {func(g *signinGateway, s agent.CardSignin) error {
			_, err := g.ask("exclusive_login_cancel", map[string]string{"flow": s.Flow})
			return err
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			g := newSigninGateway(t)
			id := g.sell("one", 28)
			g.run(t)
			g.ctx = t.Context()
			g.login()
			s := g.start(id)
			release := agent.HoldLogins(g.core)
			g.person <- g.openai.signIn("one@example.test")
			g.phase(s.Flow, agent.SigninSaving)
			g.must(tc.end(g, s))
			time.Sleep(300 * time.Millisecond)
			release()
			for until := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				v, _ := g.file(id)
				if v == tc.kept && g.openai.open() == tc.kept && g.ended.Load() == 1 {
					break
				}
				if time.Now().After(until) {
					t.Fatal("file", v, "open", g.openai.open())
				}
			}
		})
	}
}

// renewsUnreported is a computer that comes back after days with a login that
// the server has not heard of. OpenAI has replaced the refresh token already,
// and its answer waits.
func renewsUnreported(t *testing.T) (g *signinGateway, id string, answer func()) {
	t.Helper()
	g, id = keptSignIn(t)
	used, open := (&restingGateway{signinGateway: g}).holdRenewal()
	answer = sync.OnceFunc(open)
	t.Cleanup(answer) // or OpenAI's server never closes
	g.later(11 * 24 * time.Hour)
	g.cut.Store(false)
	g.core.TriggerGrantsRefresh()
	for until := time.After(20 * time.Second); ; g.core.TriggerGrantsRefresh() {
		select {
		case <-used:
			if !g.core.Renewing() {
				t.Fatal("nobody knows that it is being renewed")
			}
			return g, id, answer
		case <-until:
			t.Fatal("no renewal")
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// An update or the end of the program waits for such a renewal too.
func TestProgramEndsWhileAnUnreportedSignInIsRenewed(t *testing.T) {
	ends := func(g *signinGateway, done <-chan error, answer func()) {
		g.t.Helper()
		time.Sleep(300 * time.Millisecond)
		select {
		case err := <-done:
			g.t.Fatal("did not wait", err)
		default:
		}
		g.cut.Store(true) // it cannot tell the server any more
		answer()
		g.must(<-done)
	}
	kept := func(g *signinGateway, id string) {
		g.t.Helper()
		if v, text := g.file(id); v != 2 || !strings.Contains(text, `"owed":"result"`) || g.openai.open() != 1 || g.openai.renewed.Load() != 1 {
			g.t.Fatal("lost the renewed login", v, g.openai.open(), g.openai.renewed.Load())
		}
	}
	t.Run("the program ends", func(t *testing.T) {
		g, id, answer := renewsUnreported(t)
		done := make(chan error, 1)
		go func() { done <- g.core.ShutdownLocal(context.Background()) }()
		ends(g, done, answer)
		kept(g, id)
	})
	t.Run("an update", func(t *testing.T) {
		old := agent.Build
		t.Cleanup(func() { agent.Build = old })
		agent.Build = "730"
		g, id, answer := renewsUnreported(t)
		app := filepath.Join(g.dir, "Test.app")
		update := func(force bool) error {
			raw, _ := json.Marshal(map[string]any{"force": force, "record": agent.UpdateRecord{HostPID: os.Getpid(), HelperPID: os.Getpid(), App: app, Stage: agent.StagePath(app, 740),
				Kept: agent.StagePath(app, 740), FromBuild: 730, Build: 740, FromVersion: "0.7.3", Version: "0.7.4", Nonce: "nonce", Phase: agent.UpdatePrepared}})
			_, err := g.core.Call(t.Context(), "prepare_update", raw)
			return err
		}
		if err := update(false); err == nil || err.Error() != agent.ErrUpdateBusy.Error() {
			t.Fatal("does not wait", err)
		}
		done := make(chan error, 1)
		go func() { done <- update(true) }()
		ends(g, done, answer)
		kept(g, id)
		// Nothing is renewed any more once the update has begun.
		g.later(22 * 24 * time.Hour) // the renewed access token has ended as well
		g.cut.Store(false)
		for range 10 {
			g.core.TriggerGrantsRefresh()
			time.Sleep(100 * time.Millisecond)
		}
		kept(g, id)
		g.must(g.core.ShutdownLocal(context.Background()))
	})
}

// The disk does not take the renewed login. Then the server has it, or nobody.
func TestUnreportedSignInWithAFullDisk(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("nothing keeps this user from writing")
	}
	for name, refused := range map[string]bool{"the server takes it": false, "nor does the server take it": true} {
		t.Run(name, func(t *testing.T) {
			g, id, answer := renewsUnreported(t)
			var asked atomic.Int32
			refuse := func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, "/exclusive/login/result") {
					return false
				}
				asked.Add(1)
				if refused {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				return refused
			}
			g.instead.Store(&refuse)
			dir := filepath.Join(g.dir, "logins")
			full := func(yes bool) { g.must(os.Chmod(dir, map[bool]os.FileMode{true: 0o500, false: 0o700}[yes])) }
			full(true)
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			answer()
			if refused {
				g.until("nobody revokes it", func() bool { return g.openai.open() == 0 })
				full(false)
				return
			}
			g.until("not reported", func() bool { own, err := g.db.OwnLogins(id); return err == nil && len(own) == 1 && own[0].Version == 2 })
			full(false)
			g.finds("does not get it back", func() bool { v, _ := g.file(id); return v == 2 })
			if g.openai.open() != 1 || g.openai.renewed.Load() != 1 {
				t.Fatal(g.openai.open(), g.openai.renewed.Load())
			}
		})
	}
}
