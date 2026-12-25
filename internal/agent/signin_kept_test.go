package agent_test

import (
	"net/http"
	"strings"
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
