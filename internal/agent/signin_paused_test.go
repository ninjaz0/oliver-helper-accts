package agent_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// The computer is paused while the window for another account is open. From then
// on it gets nothing to fill in. What OpenAI has agreed to is kept, and used only
// once the pause is over.
func TestSignInWhilePaused(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about half a minute")
	}
	g := newRestingGateway(t)
	two := g.sell("two", 28)
	g.until("no second card", func() bool { return g.card(two).ID != "" })
	s := g.start(two)
	secret := func(field string) error {
		_, err := g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":%q}`, s.Flow, field)))
		return err
	}
	for _, field := range []string{"password", "code", "mail"} {
		g.must(secret(field))
	}
	g.pause()
	now := func() agent.CardSignin {
		t.Helper()
		out, err := g.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
		g.must(err)
		return out
	}
	g.slow("does not say why", func(agent.LocalSnapshot) bool { return now().Paused != "" })
	g.rests()
	if n := g.core.Snapshot().View.Notices; len(n) == 0 || n[0].Text != now().Paused || now().Phase != agent.SigninOpen {
		t.Fatalf("%+v %+v", n, now())
	}
	for _, field := range []string{"password", "code", "mail", "visit"} {
		if err := secret(field); err == nil || err.Error() != now().Paused {
			t.Fatal(field, err)
		}
	}
	// Another one does not begin.
	three := g.sell("three", 28)
	if a, err := g.ask("exclusive_login_start", map[string]string{"id": three}); err == nil {
		for until := time.Now().Add(8 * time.Second); a.Phase != agent.SigninFailed; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(until) {
				t.Fatalf("%+v", a)
			}
			a, err = g.ask("exclusive_login_status", map[string]string{"flow": a.Flow})
			g.must(err)
		}
		if !strings.Contains(a.Error, "评分") || a.Fault != "" {
			t.Fatalf("%+v", a)
		}
	}
	if a, err := g.db.Exclusive(two); err != nil || a.Fault != "" || a.LoginNote != "" || a.TenantID != g.tenant {
		t.Fatalf("%+v %v", a, err)
	}
	g.over()
	g.slow("does not come back", func(agent.LocalSnapshot) bool { return g.installed("one") })

	// OpenAI has agreed when the pause begins.
	s = g.start(two)
	g.pause()
	g.rests()
	g.person <- g.openai.signIn("two@example.test")
	g.phase(s.Flow, agent.SigninDone)
	if v, _ := g.file(two); v != 1 || g.openai.open() != 2 {
		t.Fatal("lost the login", v, g.openai.open())
	}
	g.stays(g.personal, 2*time.Second)
	if _, err := g.core.Call(g.ctx, "set_exclusive_current", json.RawMessage(`{"id":"`+two+`"}`)); err == nil || !strings.Contains(err.Error(), "评分") {
		t.Fatal("used while paused", err)
	}
	g.over()
	g.slow("does not come back", func(agent.LocalSnapshot) bool { return g.installed("one") })
	g.host(two)
	g.slow("needs another sign-in", func(agent.LocalSnapshot) bool { return g.installed("two") })
	if g.card(two).Login != store.LoginDevice {
		t.Fatalf("%+v", g.card(two))
	}
}

// A computer that used no account before is not paused. It hears of a wrong
// address only from the answer.
func TestSignInRefusedForTheAddress(t *testing.T) {
	for _, field := range []string{"password", "mail"} {
		g := newSigninGateway(t)
		id := g.sell("one", 5)
		inner := g.server.Config.Handler
		g.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/agent/v1/exclusive/secret" {
				inner.ServeHTTP(w, r)
				return
			}
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"code":"ip_paused","error":"当前 IP 在中国大陆，换到支持的地区后再试"}`)
		})
		g.run(t)
		g.login()
		s := g.start(id)
		g.until("does not say why", func() bool {
			_, _ = g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":%q}`, s.Flow, field)))
			out, err := g.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
			g.must(err)
			return out.Paused == "当前 IP 在中国大陆，换到支持的地区后再试。" && out.Phase == agent.SigninOpen
		})
	}
}
