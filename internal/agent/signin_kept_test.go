package agent_test

import (
	"context"
	"encoding/json"
	"io"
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

// back brings the network back after a time without it. A report from before is
// over by then, and the computer knows what time it is. No other begins until
// release is called.
func (g *signinGateway) back(d time.Duration) (release func()) {
	g.t.Helper()
	release = sync.OnceFunc(agent.HoldLogins(g.core))
	g.t.Cleanup(release)
	g.later(d)
	g.cut.Store(false)
	for until := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if at, err := time.Parse(time.RFC3339Nano, g.core.Snapshot().View.ServerTime); err == nil && at.After(time.Now().Add(d-time.Hour)) {
			return release
		}
		if time.Now().After(until) {
			g.t.Fatal("does not hear what time it is")
		}
		g.core.TriggerGrantsRefresh()
	}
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
	const away = 11 * 24 * time.Hour
	g.offset.Store(int64(away))
	g.skew.Store(int64(away))
	own, err := g.db.OwnLogins(id)
	g.must(err)
	g.must(g.sched.RenewOwnLogin(t.Context(), id, own[0].ID, "platform"))
	g.back(away)()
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
	refuse := func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
			return false
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	g.instead.Store(&refuse)
	release := g.back(11 * 24 * time.Hour)
	s, err := g.ask("exclusive_login_start", map[string]string{"id": id})
	g.must(err)
	time.Sleep(300 * time.Millisecond) // it has seen that the login still waits
	release()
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

// Somebody clicks just while an earlier report is still under way. The list that
// counts is one from after that.
func TestSignInClickedDuringAReport(t *testing.T) {
	g, id, used := answerLost(t)
	begun, gate := make(chan struct{}, 9), make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	slow := func(_ http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/exclusive/login/result") {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body)
		begun <- struct{}{}
		<-gate
		panic(http.ErrAbortHandler) // again without an answer
	}
	g.instead.Store(&slow)
	g.cut.Store(false)
	for reported := false; !reported; {
		g.core.TriggerGrantsRefresh()
		select {
		case <-begun:
			reported = true
		case <-time.After(200 * time.Millisecond):
		}
	}
	g.skew.Store(int64(11 * 24 * time.Hour)) // the access token ends meanwhile
	g.offset.Store(int64(11 * 24 * time.Hour))
	s, err := g.ask("exclusive_login_start", map[string]string{"id": id})
	g.must(err)
	time.Sleep(500 * time.Millisecond)
	open()
	g.phase(s.Flow, agent.SigninDone)
	if v, _ := g.file(id); v != 2 || used.Load() != 1 || g.openai.open() != 1 || g.begun.Load() != 1 {
		t.Fatal(v, used.Load(), g.openai.open(), g.begun.Load())
	}
}

// OpenAI gives the login while a slow request for another card is under way. The
// end of the program or an update does not cost it, although the shell takes its
// window away first. Whoever cancels or signs out does not get it.
func TestSignInAtTheLastMoment(t *testing.T) {
	old := agent.Build
	t.Cleanup(func() { agent.Build = old })
	agent.Build = "730"
	cancel := func(g *signinGateway, s agent.CardSignin, params string) {
		// What the shell sends, see TestSigninIsNotCancelledByTheEnd there.
		_, err := g.core.Call(g.ctx, "exclusive_login_cancel", json.RawMessage(`{"flow":"`+s.Flow+`"`+params+`}`))
		g.must(err)
	}
	const leaving = `,"leaving":true`
	for name, tc := range map[string]struct {
		end  func(*signinGateway, agent.CardSignin) // before the login can be saved
		ends func(*signinGateway) error             // then, and has to wait for that
		kept int
	}{
		"the program ends": {nil, func(g *signinGateway) error { return g.core.ShutdownLocal(context.Background()) }, 1},
		"the shell and the program end": {func(g *signinGateway, s agent.CardSignin) { cancel(g, s, leaving) },
			func(g *signinGateway) error { return g.core.ShutdownLocal(context.Background()) }, 1},
		"only the shell ends": {func(g *signinGateway, s agent.CardSignin) { cancel(g, s, leaving) }, nil, 1},
		"an update that cannot wait": {func(g *signinGateway, s agent.CardSignin) { cancel(g, s, leaving) }, func(g *signinGateway) error {
			app := filepath.Join(g.dir, "Test.app")
			raw, _ := json.Marshal(map[string]any{"force": true, "record": agent.UpdateRecord{HostPID: os.Getpid(), HelperPID: os.Getpid(), App: app, Stage: agent.StagePath(app, 740),
				Kept: agent.StagePath(app, 740), FromBuild: 730, Build: 740, FromVersion: "0.7.3", Version: "0.7.4", Nonce: "nonce", Phase: agent.UpdatePrepared}})
			_, err := g.core.Call(context.Background(), "prepare_update", raw)
			return err
		}, 1},
		"cancelled": {func(g *signinGateway, s agent.CardSignin) { cancel(g, s, "") }, nil, 0},
		"cancelled, then the program ends": {func(g *signinGateway, s agent.CardSignin) { cancel(g, s, ""); cancel(g, s, leaving) },
			func(g *signinGateway) error { return g.core.ShutdownLocal(context.Background()) }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			g := newSigninGateway(t)
			id := g.sell("one", 28)
			g.run(t)
			g.ctx = t.Context()
			g.login()
			s := g.start(id)
			release := sync.OnceFunc(agent.HoldLogins(g.core))
			t.Cleanup(release)
			g.person <- g.openai.signIn("one@example.test")
			g.phase(s.Flow, agent.SigninSaving)
			if !g.core.Renewing() {
				t.Fatal("the program could end now")
			}
			if tc.end != nil {
				tc.end(g, s)
			}
			done := make(chan error, 1)
			if tc.ends != nil {
				go func() { done <- tc.ends(g) }()
			}
			// Longer than the end of a program usually takes.
			time.Sleep(map[bool]time.Duration{true: agent.EndPatience + time.Second, false: 300 * time.Millisecond}[tc.ends != nil])
			select {
			case err := <-done:
				t.Fatal("did not wait for the login", err)
			default:
			}
			release()
			if tc.ends != nil {
				g.must(<-done)
			}
			for until := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				v, _ := g.file(id)
				if v == tc.kept && g.openai.open() == tc.kept && g.ended.Load() == 1 && !g.core.Renewing() {
					break
				}
				if time.Now().After(until) {
					t.Fatal("file", v, "open", g.openai.open())
				}
			}
		})
	}
}

// A renewed login is saved, and the server does not answer the report. That must
// not hold up a new login for another card until the program has ended.
func TestSignInIsSavedBehindASlowReport(t *testing.T) {
	g := newRestingGateway(t)
	two := g.sell("two", 28)
	g.until("no second card", func() bool { return g.card(two).ID != "" })
	s := g.start(two)
	reported, over := make(chan struct{}, 9), make(chan struct{})
	t.Cleanup(func() { close(over) })
	silent := func(_ http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/exclusive/login/tokens") {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body) // or the server does not see that nobody waits
		reported <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-over:
		}
		return true
	}
	g.instead.Store(&silent)
	answer := g.halfway()
	answer()
	select {
	case <-reported:
	case <-time.After(8 * time.Second):
		t.Fatal("not reported")
	}
	g.person <- g.openai.signIn("two@example.test")
	g.phase(s.Flow, agent.SigninSaving)
	from := time.Now()
	g.must(g.core.ShutdownLocal(context.Background()))
	if took := time.Since(from); took > agent.EndPatience {
		t.Fatal("ended after", took)
	}
	one, _ := g.file(g.id)
	if v, _ := g.file(two); v != 1 || one != 2 || g.openai.open() != 2 {
		t.Fatal("lost a login", v, one, g.openai.open())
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

// The disk does not take the renewed login, so only the server can save it. As
// long as nobody knows whether it has, this computer revokes nothing.
func TestUnreportedSignInWithAFullDisk(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("nothing keeps this user from writing")
	}
	if testing.Short() {
		t.Skip("takes half a minute")
	}
	begin := func(t *testing.T, result func(http.ResponseWriter, *http.Request) bool) (g *signinGateway, id string, answer func(), room func(bool)) {
		g, id, answer = renewsUnreported(t)
		f := func(w http.ResponseWriter, r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/exclusive/login/result") && result(w, r)
		}
		g.instead.Store(&f)
		dir := filepath.Join(g.dir, "logins")
		room = func(yes bool) { _ = os.Chmod(dir, map[bool]os.FileMode{false: 0o500, true: 0o700}[yes]) }
		t.Cleanup(func() { room(true) })
		room(false)
		return g, id, answer, room
	}
	server := func(g *signinGateway, id string) bool {
		own, err := g.db.OwnLogins(id)
		return err == nil && len(own) == 1 && own[0].Version == 2
	}
	t.Run("the server takes it", func(t *testing.T) {
		g, id, answer, room := begin(t, func(http.ResponseWriter, *http.Request) bool { return false })
		answer()
		g.until("not reported", func() bool { return server(g, id) })
		room(true)
		g.finds("does not get it back", func() bool { v, _ := g.file(id); return v == 2 })
		if g.openai.open() != 1 || g.openai.renewed.Load() != 1 {
			t.Fatal(g.openai.open(), g.openai.renewed.Load())
		}
	})
	t.Run("the server takes it and nobody hears", func(t *testing.T) {
		var g *signinGateway
		var asked atomic.Int32
		g, id, answer, room := begin(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.Header.Get("X-Lost") != "" {
				return false
			}
			asked.Add(1)
			r.Header.Set("X-Lost", "1")
			g.server.Config.Handler.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		})
		done := make(chan error, 1)
		answer()
		g.until("not asked", func() bool { return asked.Load() > 0 })
		if !g.core.Renewing() {
			t.Fatal("the program could end now")
		}
		go func() { done <- g.core.ShutdownLocal(context.Background()) }()
		time.Sleep(time.Second)
		select {
		case <-done:
			t.Fatal("the program ends before it is settled")
		default:
		}
		if !server(g, id) || g.openai.open() != 1 {
			t.Fatal("revoked what the server has", g.openai.open())
		}
		room(true) // and it is saved here too with the next attempt
		g.must(<-done)
		if v, _ := g.file(id); v != 2 || g.openai.open() != 1 {
			t.Fatal(v, g.openai.open())
		}
	})
	t.Run("no answer at all", func(t *testing.T) {
		g, _, answer, _ := begin(t, func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		})
		answer()
		time.Sleep(4 * time.Second)
		if g.openai.open() != 1 || !g.core.Renewing() {
			t.Fatal("revoked on a guess", g.openai.open(), g.core.Renewing())
		}
	})
	t.Run("the server does not want it", func(t *testing.T) {
		g, _, answer, _ := begin(t, func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"x","code":"flow_missing"}`))
			return true
		})
		answer()
		g.until("nobody revokes it", func() bool { return g.openai.open() == 0 })
	})
}

// Whoever signs out, or whose computer is revoked, leaves no login behind that
// only this computer knows of. It does not wait for the thirty days.
func TestUnreportedSignInIsRevoked(t *testing.T) {
	for name, leave := range map[string]func(*signinGateway){
		"signs out":              func(g *signinGateway) { g.call(g.t, "logout", "") },
		"signs out, no contact":  func(g *signinGateway) { g.unplug(); g.call(g.t, "logout", "") },
		"revoked by the console": func(g *signinGateway) { (&restingGateway{signinGateway: g}).revokeDevice(true) },
		"revoked, finds out":     func(g *signinGateway) { (&restingGateway{signinGateway: g}).revokeDevice(false) },
	} {
		t.Run(name, func(t *testing.T) {
			g, id := keptSignIn(t)
			f := func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, "/exclusive/login/result") {
					return false
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			g.instead.Store(&f)
			g.cut.Store(false)
			g.until("not connected", func() bool { return g.card(id).ID != "" })
			if v, _ := g.file(id); v != 1 || g.openai.open() != 1 {
				t.Fatal("not kept", v, g.openai.open())
			}
			leave(g)
			g.finds("still open", func() bool { v, _ := g.file(id); return v == 0 && g.openai.open() == 0 })
		})
	}
}
