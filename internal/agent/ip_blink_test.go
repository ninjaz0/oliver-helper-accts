package agent_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// keepsBreaking pauses a computer whose connection never lasts as long as the
// seconds that it is given.
func (p *ipTrial) keepsBreaking(t *testing.T) {
	t.Helper()
	p.app.running.Store(true)
	p.signIn(t, p.ids[0])
	p.until(t, "start", "hosted", 15*time.Second)
	p.entry.source.Store(badExit)
	p.waitHold(t, true)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(1700 * time.Millisecond):
				p.hub.DisconnectWithCode(p.device(), 1013, "trial", nil)
			}
		}
	}()
	p.until(t, "paused", "own", 25*time.Second)
	close(stop)
	<-done
	p.says(t, "已暂停", "当前 IP 在中国大陆。换到支持的地区后自动恢复。")
	p.entry.source.Store(goodExit)
	p.until(t, "good address", "hosted", 30*time.Second)
}

// signinTrial is a computer that has not signed in to its card yet.
func signinTrial(t *testing.T) (*ipTrial, *signinGateway, string) {
	t.Helper()
	p, g, id := newSigninTrial(t)
	p.judging(t)
	g.login()
	return p, g, id
}

// newSigninTrial leaves out what takes some seconds, and may happen next to others.
func newSigninTrial(t *testing.T) (*ipTrial, *signinGateway, string) {
	t.Helper()
	var g *signinGateway
	p := ipTrialOn(t, nil, func() (*exclusiveGateway, []string) {
		g = newSigninGateway(t)
		return g.exclusiveGateway, nil
	})
	g.personal, g.ctx = p.personal, t.Context()
	return p, g, g.sell("one", 28)
}

func (g *signinGateway) signinNow(flow string) agent.CardSignin {
	g.t.Helper()
	out, err := g.ask("exclusive_login_status", map[string]string{"flow": flow})
	g.must(err)
	return out
}

func TestSigninAndTheAddress(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about a minute")
	}
	runs := map[string]func(*testing.T, *ipTrial, *signinGateway, string){
		"through a blink": throughABlink, "ends after a blink": endsAfterABlink, "goes on in the client": goesOnInTheClient,
	}
	for name, run := range runs {
		p, g, id := signinTrial(t)
		defer func() {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				p.ctx, g.ctx, g.t = t.Context(), t.Context(), t
				run(t, p, g, id)
			})
		}()
	}
}

// The proxy changes its node while the page of OpenAI is open, and once more
// when OpenAI has agreed. After half a minute the sign-in ends, and hears by
// itself that the address is good again.
func throughABlink(t *testing.T, p *ipTrial, g *signinGateway, id string) {
	s := g.start(id)
	secret := func(want string) error {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"flow": s.Flow, "field": "password"})
		for until := time.Now().Add(20 * time.Second); ; time.Sleep(time.Second) {
			_, err := g.core.Call(g.ctx, "exclusive_login_secret", raw)
			if want == "" && err == nil || err != nil && want != "" && strings.Contains(err.Error(), want) {
				return err
			}
			if time.Now().After(until) {
				t.Fatalf("got %v, want %q", err, want)
			}
		}
	}
	secret("")
	p.entry.source.Store(badExit)
	secret("当前 IP 在中国大陆，换到支持的地区后自动继续登录")
	begun := time.Now()
	for time.Since(begun) < 8*time.Second {
		if now := g.signinNow(s.Flow); now.Paused != "" || now.Phase != agent.SigninOpen {
			t.Fatalf("does not wait: %+v", now)
		}
		secret("后自动继续登录")
	}
	p.entry.source.Store(goodExit)
	secret("")

	// OpenAI agrees while the address is bad. The login is kept, but not used.
	p.entry.source.Store(badExit)
	secret("后自动继续登录")
	g.person <- g.openai.signIn("one@example.test")
	g.phase(s.Flow, agent.SigninDone)
	p.call(t, "set_hosting_intent", `{"intent":"auto"}`)
	_, err := g.core.Call(g.ctx, "set_exclusive_current", json.RawMessage(`{"id":"`+id+`"}`))
	why := g.core.Snapshot().SigninPause
	if err == nil || why == nil || why.Rule != "region" || !strings.HasPrefix(err.Error(), why.Text) || g.core.Snapshot().View.SigninPause != nil {
		t.Fatalf("%v %+v", err, why)
	}
	p.stays(t, "a bad address", "own", 3*time.Second)
	p.entry.source.Store(goodExit)
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(time.Second) {
		if _, err = g.core.Call(g.ctx, "set_exclusive_current", json.RawMessage(`{"id":"`+id+`"}`)); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal(err)
		}
	}
	g.until("is not used", func() bool { return g.installed("one") })
}

func endsAfterABlink(t *testing.T, p *ipTrial, g *signinGateway, id string) {
	s := g.start(id)
	p.entry.source.Store(badExit)
	paused := func(want bool, limit time.Duration) time.Duration {
		t.Helper()
		begun := time.Now()
		for {
			_, _ = g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":"password"}`, s.Flow)))
			if now := g.signinNow(s.Flow); (now.Paused != "") == want {
				return time.Since(begun)
			}
			if time.Since(begun) > limit {
				t.Fatalf("after %v: %+v", limit, g.signinNow(s.Flow))
			}
			time.Sleep(time.Second)
		}
	}
	if took := paused(true, 50*time.Second); took < 25*time.Second {
		t.Fatal("ends too soon", took)
	}
	if now := g.signinNow(s.Flow); now.Paused != "当前 IP 在中国大陆，换到支持的地区后再试。" {
		t.Fatal(now.Paused)
	}
	// The shell gives the sign-in up and only looks from then on.
	_, err := g.ask("exclusive_login_cancel", map[string]string{"flow": s.Flow})
	g.must(err)
	time.Sleep(8 * time.Second)
	if g.signinNow(s.Flow).Paused == "" {
		t.Fatal("forgets why, though nothing has changed")
	}
	p.entry.source.Store(goodExit)
	for begun := time.Now(); g.signinNow(s.Flow).Paused != ""; time.Sleep(500 * time.Millisecond) {
		if time.Since(begun) > 20*time.Second {
			t.Fatal("does not hear that the address is good")
		}
	}
}

// The user may go on with a low score in the client itself.
func goesOnInTheClient(t *testing.T, p *ipTrial, g *signinGateway, id string) {
	p.scores(t, 41)
	refused := func() *agent.AddressPause {
		t.Helper()
		out, err := g.ask("exclusive_login_start", map[string]string{"id": id})
		g.must(err)
		for until := time.Now().Add(15 * time.Second); out.Phase != agent.SigninFailed; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(until) || out.Phase == agent.SigninOpen {
				t.Fatalf("%+v", out)
			}
			out = g.signinNow(out.Flow)
		}
		v := g.core.Snapshot().View
		q := v.SigninPause
		if out.Error != "当前 IP 评分 41，低于 60。换 IP 后再上号。" || q == nil || !q.CanContinue || q.CardID != id || q.Line != 60 || v.Pause != nil || v.SecretsPaused {
			t.Fatalf("%+v %+v", out, q)
		}
		return q
	}
	q := refused()
	answer := func(line int) error {
		raw, _ := json.Marshal(map[string]any{"cardId": id, "heldAt": q.HeldAt, "line": line, "signin": true})
		_, err := g.core.Call(g.ctx, "ip_continue", raw)
		return err
	}
	if err := answer(50); err == nil || g.waived(id) {
		t.Fatal("another line than on screen", err)
	}
	g.must(answer(60))
	if !g.waived(id) || g.core.Snapshot().View.SigninPause != nil {
		t.Fatal("still asks", g.core.Snapshot().View.SigninPause)
	}
	g.start(id)
}

func (g *signinGateway) waived(card string) bool {
	g.t.Helper()
	ok, err := g.db.IPWaived(g.tenant, g.device(), card)
	g.must(err)
	return ok
}

// olderServer answers like 0.7.2: it refuses in words, and its state has nothing
// about sign-ins.
func olderServer(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/v1/exclusive/secret":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"code":"ip_paused","error":"当前 IP 在中国大陆，换到支持的地区后再试"}`)
		case "/agent/v1/state":
			got := httptest.NewRecorder()
			inner.ServeHTTP(got, r)
			var body map[string]json.RawMessage
			if json.Unmarshal(got.Body.Bytes(), &body) == nil {
				delete(body, "ipSignin")
			}
			maps.Copy(w.Header(), got.Header())
			w.Header().Del("Content-Length")
			w.WriteHeader(got.Code)
			_ = json.NewEncoder(w).Encode(body)
		default:
			inner.ServeHTTP(w, r)
		}
	})
}

// A server that does not say whether a sign-in is refused changes nothing.
func TestSigninPauseWithAnOlderServer(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	inner := g.server.Config.Handler
	g.server.Config.Handler = olderServer(inner)
	g.run(t)
	g.login()
	s := g.start(id)
	g.until("does not say why", func() bool {
		_, _ = g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":"password"}`, s.Flow)))
		return g.signinNow(s.Flow).Paused != ""
	})
	for range 5 {
		g.core.TriggerGrantsRefresh()
		time.Sleep(100 * time.Millisecond)
	}
	if g.signinNow(s.Flow).Paused == "" || g.core.Snapshot().SigninPause != nil {
		t.Fatal("takes silence for an answer")
	}
	if g.card(id).Login != store.LoginRequired {
		t.Fatal(g.card(id))
	}
}
