package agent_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/ninjaz0/oliver-helper-accts/internal/codexlogin"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// fakeOpenAI issues, renews and revokes logins. A refresh token works once,
// and the end of a login ends its access tokens as well.
type fakeOpenAI struct {
	*httptest.Server
	mu      sync.Mutex
	n       int
	logins  map[string]*fakeLogin // by refresh token
	access  map[string]*fakeLogin
	used    map[string]int // percent of the 5 hour limit, by address
	valid   time.Duration  // of new access tokens
	reads   map[string]int
	renewed atomic.Int32
	now     func() time.Time
	down    atomic.Bool
	between atomic.Pointer[func(http.ResponseWriter, *http.Request, http.Handler)] // takes the requests first
}

type fakeLogin struct {
	email string
	ended bool
}

func newFakeOpenAI(t *testing.T, now func() time.Time) *fakeOpenAI {
	f := &fakeOpenAI{logins: map[string]*fakeLogin{}, access: map[string]*fakeLogin{}, used: map[string]int{}, reads: map[string]int{}, valid: 240 * time.Hour, now: now}
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		switch r.URL.Path {
		case "/oauth/token":
			old := r.FormValue("refresh_token")
			l := f.logins[old]
			if l == nil || l.ended {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"invalid_grant"}`)
				return
			}
			delete(f.logins, old)
			f.renewed.Add(1)
			b := f.issue(l)
			json.NewEncoder(w).Encode(map[string]any{"access_token": b.AccessToken, "refresh_token": b.RefreshToken, "id_token": b.IDToken, "expires_in": 3600})
		case "/oauth/revoke":
			if l := f.logins[r.FormValue("token")]; l != nil {
				l.ended = true
			}
		case "/backend-api/wham/usage":
			l := f.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
			if l == nil || l.ended {
				w.WriteHeader(401)
				return
			}
			f.reads[l.email]++
			fmt.Fprintf(w, `{"plan_type":"plus","rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":%d},"secondary_window":{"limit_window_seconds":604800,"used_percent":3}}}`, f.used[l.email])
		default:
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(500)
		}
	})
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if between := f.between.Load(); between != nil {
			(*between)(w, r, inner)
			return
		}
		inner(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

// issue is called with mu held.
func (f *fakeOpenAI) issue(l *fakeLogin) vault.TokenBundle {
	f.n++
	name, _, _ := strings.Cut(l.email, "@")
	claims, _ := json.Marshal(map[string]any{"email": l.email, "jti": f.n, "exp": f.now().Add(f.valid).Unix(),
		"https://api.openai.com/auth": map[string]string{"chatgpt_account_id": "ws-" + name, "chatgpt_user_id": "user-" + name, "chatgpt_plan_type": "plus"}})
	jwt := "h." + base64.RawURLEncoding.EncodeToString(claims) + ".s"
	b := vault.TokenBundle{AccessToken: "at" + jwt, RefreshToken: fmt.Sprintf("real-rt-%s-%d", name, f.n), IDToken: jwt, ChatGPTAccountID: "ws-" + name}
	f.logins[b.RefreshToken], f.access[b.AccessToken] = l, l
	return b
}

func (f *fakeOpenAI) signIn(email string) vault.TokenBundle {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.issue(&fakeLogin{email: email})
}

// open counts the logins that still work.
func (f *fakeOpenAI) open() (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.logins {
		if !l.ended {
			n++
		}
	}
	return n
}

func (f *fakeOpenAI) count(email string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[email]
}

func (f *fakeOpenAI) use(email string, percent int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.used[email] = percent
}

// signinGateway is a computer that signs in to its cards itself.
type signinGateway struct {
	*exclusiveGateway
	t       *testing.T
	openai  *fakeOpenAI
	person  chan vault.TokenBundle // what somebody did on OpenAI's page
	skew    atomic.Int64           // of the computer's clock
	cut     atomic.Bool            // no way to the server
	busy    atomic.Int32           // requests that the server works on
	begun   atomic.Int32
	ended   atomic.Int32
	asked   atomic.Pointer[func(*http.Request)]                           // hears of every request to the server
	instead atomic.Pointer[func(http.ResponseWriter, *http.Request) bool] // may answer in its place
}

func newSigninGateway(t *testing.T) *signinGateway {
	g := &signinGateway{t: t, person: make(chan vault.TokenBundle, 1)}
	g.exclusiveGateway, _ = newIdleGateway(t)
	clock := func() time.Time { return time.Now().Add(time.Duration(g.skew.Load())) }
	g.openai = newFakeOpenAI(t, clock)
	g.exclusiveGateway.openai.AuthBaseURL, g.exclusiveGateway.openai.ChatGPTBaseURL = g.openai.URL, g.openai.URL
	g.core.OpenAI.AuthBaseURL, g.core.OpenAI.ChatGPTBaseURL = g.openai.URL, g.openai.URL
	g.core.Now, g.core.NowMono, g.core.Steady = clock, clock, clock
	g.core.AskFirst = time.Second
	t.Cleanup(agent.SignsIn(g.core, g.page))
	inner := g.server.Config.Handler
	g.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.busy.Add(1)
		defer g.busy.Add(-1)
		if g.cut.Load() {
			panic(http.ErrAbortHandler)
		}
		if f := g.asked.Load(); f != nil {
			(*f)(r)
		}
		if f := g.instead.Load(); f != nil && (*f)(w, r) {
			return
		}
		inner.ServeHTTP(w, r)
	})
	g.must(g.db.SetClientLogin(store.ClientLoginOn, "platform"))
	return g
}

// unplug takes the way to the server away. A stream that is open already goes as
// well: the test server does not close those by itself.
func (g *signinGateway) unplug() {
	g.cut.Store(true)
	g.server.CloseClientConnections()
	for _, id := range g.hub.Hosting() {
		g.hub.DisconnectWithCode(id, hub.CloseCodeServerClosing, "unplugged", nil)
	}
}

// page stands in for the page of OpenAI.
func (g *signinGateway) page() (*codexlogin.Attempt, error) {
	g.begun.Add(1)
	return &codexlogin.Attempt{Link: "https://auth.openai.com/practice", End: func() { g.ended.Add(1) }, Wait: func(ctx context.Context) (vault.TokenBundle, error) {
		select {
		case <-ctx.Done():
			return vault.TokenBundle{}, ctx.Err()
		case b := <-g.person:
			return b, nil
		}
	}}, nil
}

func (g *signinGateway) must(err error) {
	g.t.Helper()
	if err != nil {
		g.t.Fatal(err)
	}
}

func (g *signinGateway) sell(name string, days int64) string {
	g.t.Helper()
	id := g.stock(name, days)
	g.must(g.db.AssignExclusive(id, g.tenant, "platform"))
	return id
}

func (g *signinGateway) stock(name string, days int64) string {
	g.t.Helper()
	id, err := g.db.CreateExclusive(store.ExclusiveInput{Email: name + "@example.test", Password: "card-password", TOTPSecret: "JBSWY3DPEHPK3PXP", Plan: "plus", ValidDays: days}, "platform")
	g.must(err)
	return id
}

func (g *signinGateway) ask(method string, body any) (agent.CardSignin, error) {
	raw, _ := json.Marshal(body)
	out, err := g.core.Call(g.ctx, method, raw)
	s, _ := out.(agent.CardSignin)
	return s, err
}

// phase waits until the sign-in has got that far.
func (g *signinGateway) phase(flow, want string) agent.CardSignin {
	g.t.Helper()
	for until := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		s, err := g.ask("exclusive_login_status", map[string]string{"flow": flow})
		g.must(err)
		if s.Phase == want {
			return s
		}
		if time.Now().After(until) || s.Phase == agent.SigninFailed {
			g.t.Fatalf("want %s, got %+v", want, s)
		}
	}
}

func (g *signinGateway) start(id string) agent.CardSignin {
	g.t.Helper()
	s, err := g.ask("exclusive_login_start", map[string]string{"id": id})
	g.must(err)
	return g.phase(s.Flow, agent.SigninOpen)
}

// signIn goes the whole way for one card, like the shell with its window.
func (g *signinGateway) signIn(id, name string) {
	g.t.Helper()
	s := g.start(id)
	g.person <- g.openai.signIn(name + "@example.test")
	g.phase(s.Flow, agent.SigninDone)
}

func (g *signinGateway) host(id string) {
	g.t.Helper()
	g.call(g.t, "set_hosting_intent", `{"intent":"auto"}`)
	g.call(g.t, "set_exclusive_current", `{"id":"`+id+`"}`)
}

func (g *signinGateway) until(what string, ok func() bool) {
	g.t.Helper()
	for until := time.Now().Add(8 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			s := g.core.Snapshot()
			disk, err := readLive(g.path)
			g.t.Fatalf("%s: state=%s error=%s cards=%+v disk=%.300s %v", what, s.ConnectionState, s.LastError, s.ExclusiveState, disk, err)
		}
		g.core.TriggerGrantsRefresh()
	}
}

// installed reports whether Codex has the access token of an address, and
// checks that it never gets more.
func (g *signinGateway) installed(name string) bool {
	g.t.Helper()
	data, _ := readLive(g.path)
	if strings.Contains(string(data), "real-rt-") {
		g.t.Fatal("Codex got the refresh token")
	}
	var doc struct{ Tokens agent.CodexAuthTokens }
	if json.Unmarshal(data, &doc) != nil || !strings.HasPrefix(doc.Tokens.AccessToken, "ath.") {
		return false
	}
	return doc.Tokens.RefreshToken == vault.PlaceholderRefreshToken && strings.Contains(claims(doc.Tokens.IDToken), name+"@") && doc.Tokens.AccountID == "ws-"+name
}

func claims(jwt string) string {
	_, rest, _ := strings.Cut(jwt, ".")
	body, _, _ := strings.Cut(rest, ".")
	raw, _ := base64.RawURLEncoding.DecodeString(body)
	return string(raw)
}

func (g *signinGateway) file(id string) (version int, text string) {
	raw, err := readLive(filepath.Join(g.dir, "logins", id+".json"))
	if err != nil {
		return 0, ""
	}
	var doc struct{ Version int }
	g.must(json.Unmarshal(raw, &doc))
	return doc.Version, string(raw)
}

func (g *signinGateway) login() {
	g.t.Helper()
	g.call(g.t, "login", `{"username":"demo","password":"password-managed-1"}`)
	g.until("no cards", func() bool { s := g.core.Snapshot(); return s.ExclusiveState != nil && s.ExclusiveClientLogin })
}

func (g *signinGateway) card(id string) store.ExclusiveCard {
	s := g.core.Snapshot()
	if s.ExclusiveState != nil {
		for _, a := range s.ExclusiveAccounts {
			if a.ID == id {
				return a
			}
		}
	}
	return store.ExclusiveCard{}
}

func TestOwnLoginFromTheClickToTheEnd(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	g.run(t)
	g.login()
	if a := g.card(id); a.Login != store.LoginRequired {
		t.Fatalf("%+v", a)
	}

	s := g.start(id)
	if s.Link != "https://auth.openai.com/practice" || s.Email != "one@example.test" || s.Rules != "" || !s.Mail || s.Mailbox {
		t.Fatalf("%+v", s)
	}
	secret := func(field string) string {
		t.Helper()
		out, err := g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":%q}`, s.Flow, field)))
		g.must(err)
		return out.(store.ExclusiveSecret).Value
	}
	if secret("password") != "card-password" || len(secret("code")) != 6 {
		t.Fatal("wrong secrets")
	}
	g.person <- g.openai.signIn("one@example.test")
	if s = g.phase(s.Flow, agent.SigninDone); s.Link != "" || g.ended.Load() != 1 {
		t.Fatalf("still open: %+v", s)
	}
	if _, err := g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(`{"flow":"`+s.Flow+`","field":"password"}`)); err == nil {
		t.Fatal("gives secrets after the end")
	}
	file := filepath.Join(g.dir, "logins", id+".json")
	info, err := os.Stat(file)
	g.must(err)
	if dir, _ := os.Stat(filepath.Dir(file)); !agent.PrivateFileForTest(file, info) || runtime.GOOS != "windows" && dir.Mode().Perm() != 0700 {
		t.Fatal("readable for others", info.Mode())
	}
	if data, _ := readLive(g.path); string(data) != g.personal {
		t.Fatal("signing in changed the login of this computer")
	}

	g.host(id)
	g.until("not installed", func() bool { return g.installed("one") })
	g.until("no reading", func() bool { return len(g.card(id).Quota) == 2 })
	if raw, _ := json.Marshal(g.core.Snapshot()); strings.Contains(string(raw), "real-rt") || strings.Contains(string(raw), "h.ey") {
		t.Fatal("a snapshot shows tokens")
	}

	// Three days before the access token ends, the computer renews it.
	before, _ := readLive(g.path)
	g.skew.Store(int64(7*24*time.Hour + time.Hour))
	g.until("not renewed", func() bool {
		v, _ := g.file(id)
		now, _ := readLive(g.path)
		return v == 2 && g.installed("one") && string(now) != string(before)
	})
	g.until("the server does not know", func() bool {
		own, err := g.db.OwnLogins(id)
		return err == nil && len(own) == 1 && own[0].Version == 2
	})
	if g.openai.renewed.Load() != 1 || g.openai.open() != 1 {
		t.Fatal("renewed", g.openai.renewed.Load(), "times")
	}

	// The end of the service takes everything back. See waitAck.
	g.until("not confirmed", func() bool {
		a, err := g.db.GetActiveGrantForDevice(g.device())
		return err == nil && a != nil && a.LastAckGeneration == 2
	})
	g.offset.Store(int64(6 * 24 * time.Hour))
	g.sched.RunTick(t.Context())
	g.until("still installed", func() bool {
		v, _ := g.file(id)
		data, _ := readLive(g.path)
		return v == 0 && string(data) == g.personal
	})
	g.revoke()
	if g.openai.open() != 0 {
		t.Fatal("not revoked")
	}
}

// Without the server the computer goes on with its own login, but only a day.
func TestOwnLoginWithoutContact(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	g.run(t)
	g.login()
	g.signIn(id, "one")
	g.host(id)
	g.until("not installed", func() bool { return g.installed("one") })
	g.unplug()
	g.skew.Store(int64(23 * time.Hour))
	time.Sleep(700 * time.Millisecond)
	if !g.installed("one") {
		t.Fatal("stopped too early")
	}
	g.skew.Store(int64(25 * time.Hour))
	g.until("still installed after a day", func() bool {
		data, err := readLive(g.path)
		if errors.Is(err, os.ErrNotExist) || err == nil && string(data) != g.personal && !g.installed("one") {
			t.Fatalf("neither the login of the card nor the personal one: %.300s %v", data, err)
		}
		return err == nil && string(data) == g.personal
	})
	g.cut.Store(false)
	g.until("does not come back", func() bool { return g.installed("one") })
}

// The administrator renewed the login while the computer was away. Its refresh
// token is used up, so it must take the new one from the server.
func TestOwnLoginRenewedByTheServer(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 20)
	g.run(t)
	g.login()
	g.signIn(id, "one")
	g.host(id)
	g.until("not installed", func() bool { return g.installed("one") })
	g.unplug()
	away := int64(11 * 24 * time.Hour)
	g.skew.Store(away)
	// A request that came in before the cut still counts as contact, at the time
	// when the server is done with it.
	g.until("still installed", func() bool { g.unplug(); return !g.installed("one") && g.busy.Load() == 0 })
	g.offset.Store(away) // the server heard from it 11 days ago
	own, err := g.db.OwnLogins(id)
	g.must(err)
	g.must(g.sched.RenewOwnLogin(t.Context(), id, own[0].ID, "platform"))
	g.cut.Store(false)
	g.until("not back", func() bool { v, _ := g.file(id); return v == 2 && g.installed("one") })
	if g.openai.renewed.Load() != 1 || g.openai.open() != 1 {
		t.Fatal("used up a refresh token", g.openai.renewed.Load(), g.openai.open())
	}
}

// revoke does what the server's worker for this does all the time.
func (g *signinGateway) revoke() {
	g.t.Helper()
	for {
		did, err := g.db.ProcessLoginRevocation(g.t.Context(), func(ctx context.Context, token string) error { return g.exclusiveGateway.openai.Revoke(ctx, token, "") })
		g.must(err)
		if !did {
			return
		}
	}
}

func (g *signinGateway) device() string {
	ids, err := g.db.ListTenantActiveDevices(g.tenant)
	g.must(err)
	return ids[0]
}

// OpenAI ended the login, say because its owner signed out everywhere.
func TestOwnLoginEndedByOpenAI(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	g.run(t)
	g.login()
	g.signIn(id, "one")
	g.host(id)
	g.until("not installed", func() bool { return g.installed("one") })
	g.openai.mu.Lock()
	for _, l := range g.openai.logins {
		l.ended = true
	}
	g.openai.mu.Unlock()
	g.skew.Store(int64(20 * time.Second))
	_, _ = g.core.Call(g.ctx, "refresh_exclusive", json.RawMessage(`{"id":"`+id+`"}`))
	g.until("goes on with a dead login", func() bool {
		v, _ := g.file(id)
		return v == 0 && g.card(id).Login == store.LoginBroken && !g.installed("one")
	})
	g.signIn(id, "one")
	g.host(id)
	g.until("no way back", func() bool { return g.installed("one") })
}

func TestSignInWithTheWrongAccount(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	g.run(t)
	g.login()
	s := g.start(id)
	g.person <- g.openai.signIn("somebody@example.test")
	g.until("accepted", func() bool {
		s, _ = g.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
		return s.Phase == agent.SigninFailed
	})
	if v, _ := g.file(id); v != 0 || !strings.Contains(s.Error, "one@example.test") || g.openai.open() != 0 {
		t.Fatal("kept somebody else's login", v, s.Error, g.openai.open())
	}
}

// A sign-in is not lost because the server cannot be reached for a while.
func TestSignInWaitsForTheServer(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	g.run(t)
	g.login()
	s := g.start(id)
	g.cut.Store(true)
	g.person <- g.openai.signIn("one@example.test")
	g.until("no answer", func() bool {
		s, _ = g.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
		return s.Phase == agent.SigninFailed
	})
	if v, _ := g.file(id); v != 1 || !strings.Contains(s.Error, "登录成功") || g.openai.open() != 1 {
		t.Fatal("lost", v, s.Error)
	}
	g.cut.Store(false)
	g.until("not sent later", func() bool { return g.card(id).Login == store.LoginDevice })
	g.host(id)
	g.until("not installed", func() bool { return g.installed("one") })
}

func TestRefusedAccountIsReplaced(t *testing.T) {
	g := newSigninGateway(t)
	g.run(t)
	p, err := g.db.SaveProduct(store.Product{Name: "Plus", Effect: store.EffectExclusive, Plan: "plus", Days: 28, Price: 100, RebateBP: -1, AllowQueue: true, Listed: true}, false, "platform")
	g.must(err)
	_, err = g.db.AdjustWallet(g.tenant, 1000, 0, "test", "fund", "platform")
	g.must(err)
	bad, good := g.stock("bad", 28), g.stock("good", 28)
	o, err := g.db.PlaceOrder(g.tenant, store.OrderRequest{ProductID: p, Price: 100, Idem: "one"})
	g.must(err)
	if o.CardID != bad {
		t.Fatal("not the first card")
	}
	g.login()
	s := g.start(bad)
	s, err = g.ask("exclusive_login_fail", map[string]string{"flow": s.Flow, "fault": "password"})
	g.must(err)
	if s.Phase != agent.SigninFailed || s.Outcome != store.FaultReplaced || s.NewID != good || !strings.Contains(s.Error, "换了一个新账号") {
		t.Fatalf("%+v", s)
	}
	g.until("no new card", func() bool { return g.card(good).Login == store.LoginRequired && g.card(bad).ID == "" })
	g.signIn(good, "good")
	g.host(good)
	g.until("not installed", func() bool { return g.installed("good") })
}

func TestCancelAndStartAgain(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	g.run(t)
	g.login()
	first := g.start(id)
	second := g.start(id) // the first one ends
	if _, err := g.ask("exclusive_login_status", map[string]string{"flow": first.Flow}); err == nil {
		t.Fatal("two at once")
	}
	s, err := g.ask("exclusive_login_cancel", map[string]string{"flow": second.Flow})
	g.must(err)
	if s.Phase != agent.SigninFailed || s.Error == "" {
		t.Fatalf("%+v", s)
	}
	g.until("left open", func() bool { return g.ended.Load() == 2 })
	if _, err = g.ask("exclusive_login_start", map[string]string{"id": "../../etc"}); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(filepath.Join(g.dir, "logins")); len(entries) != 0 {
		t.Fatal("files without a login", entries)
	}
}

func TestSigningOutEndsOwnLogins(t *testing.T) {
	for _, reachable := range []bool{true, false} {
		t.Run(fmt.Sprint(reachable), func(t *testing.T) {
			g := newSigninGateway(t)
			id := g.sell("one", 5)
			g.run(t)
			g.login()
			g.signIn(id, "one")
			g.host(id)
			g.until("not installed", func() bool { return g.installed("one") })
			g.call(t, "stop_hosting", `{}`)
			g.cut.Store(!reachable)
			g.call(t, "logout", `{}`)
			if entries, _ := os.ReadDir(filepath.Join(g.dir, "logins")); len(entries) != 0 {
				t.Fatal("left behind", entries)
			}
			if reachable {
				g.sched.RunTick(t.Context())
				g.revoke()
			}
			if g.openai.open() != 0 {
				t.Fatal("nobody revoked the login")
			}
		})
	}
}

// The server sees that the current card runs out and has it read sooner. Once it
// is used up, the next one that this computer is signed in to is read at once
// and takes over.
func TestOwnLoginsSwitchByThemselves(t *testing.T) {
	g := newSigninGateway(t)
	one, two, three := g.sell("one", 5), g.sell("two", 7), g.sell("three", 6)
	g.run(t)
	g.login()
	g.signIn(one, "one")
	g.signIn(two, "two")
	g.host(one)
	g.call(t, "set_exclusive_auto_switch", `{"enabled":true}`)
	g.until("not installed", func() bool { return g.installed("one") && g.openai.count("two@example.test") == 1 })
	g.waitAck(t, one)
	// reads lets the clocks go on and counts the readings of both cards.
	first := g.openai.count("one@example.test")
	reads := func(at time.Duration, ones, twos int) {
		t.Helper()
		agent.FinishCards(g.core)
		g.skew.Store(int64(at))
		g.offset.Store(int64(at))
		g.until(fmt.Sprintf("no reading at %v", at), func() bool {
			return g.openai.count("one@example.test") >= first+ones && g.openai.count("two@example.test") >= twos
		})
		for range 5 {
			g.core.TriggerGrantsRefresh()
			time.Sleep(30 * time.Millisecond)
		}
		if n, m := g.openai.count("one@example.test"), g.openai.count("two@example.test"); n != first+ones || m != twos {
			t.Fatalf("at %v: read %d and %d times, want %d and %d", at, n, m, first+ones, twos)
		}
	}
	reads(5*time.Minute, 0, 1) // was once a minute
	g.openai.use("one@example.test", 60)
	reads(10*time.Minute+5*time.Second, 1, 1) // gone in 7 minutes
	reads(12*time.Minute, 1, 1)
	g.openai.use("one@example.test", 100)
	reads(14*time.Minute, 2, 2)
	g.until("did not switch", func() bool { return g.installed("two") })
	if a := g.card(three); a.Login != store.LoginRequired {
		t.Fatalf("%+v", a)
	}
}

// The computer sleeps while one card is read. What the server said is too old then
// to go on with the next one, but that one is read as soon as the server is heard
// again, and not only after the wait for a reading that failed.
func TestReadingGoesOnAfterSleep(t *testing.T) {
	g := newSigninGateway(t)
	one, two := g.sell("one", 5), g.sell("two", 7)
	g.run(t)
	g.login()
	g.signIn(one, "one")
	g.signIn(two, "two")
	count := func() (int, int) { return g.openai.count("one@example.test"), g.openai.count("two@example.test") }
	g.until("not read at first", func() bool { a, b := count(); return a == 1 && b == 1 })
	agent.FinishCards(g.core)
	at := func(d time.Duration) {
		g.skew.Store(int64(d))
		g.offset.Store(int64(d))
	}
	var slept atomic.Bool
	sleep := func(w http.ResponseWriter, r *http.Request, inner http.Handler) {
		if r.URL.Path == "/backend-api/wham/usage" && !slept.Swap(true) {
			at(42 * time.Minute)
		}
		inner.ServeHTTP(w, r)
	}
	g.openai.between.Store(&sleep)
	at(40 * time.Minute)
	g.until("the other card has to wait", func() bool { a, b := count(); return a == 2 && b == 2 })
}

// A single card is not read more often, however fast it is used up.
func TestSingleOwnLoginIsReadAsUsual(t *testing.T) {
	g := newSigninGateway(t)
	one := g.sell("one", 5)
	g.run(t)
	g.login()
	g.signIn(one, "one")
	g.host(one)
	g.call(t, "set_exclusive_auto_switch", `{"enabled":true}`)
	g.until("not installed", func() bool { return g.installed("one") && g.openai.count("one@example.test") > 0 })
	g.waitAck(t, one)
	first := g.openai.count("one@example.test")
	for _, minute := range []int{1, 3, 5, 7, 9, 11, 13, 15, 17, 19, 20, 24} {
		want := minute / 11
		g.openai.use("one@example.test", min(100, 8*minute))
		agent.FinishCards(g.core)
		g.skew.Store(int64(time.Duration(minute) * time.Minute))
		g.offset.Store(int64(time.Duration(minute) * time.Minute))
		g.until(fmt.Sprint("too few readings in minute ", minute), func() bool {
			// The clocks must not move on before the server has the reading.
			a, err := g.db.Exclusive(one)
			g.must(err)
			at, _ := time.Parse(time.RFC3339, a.QuotaUpdatedAt)
			return g.openai.count("one@example.test") >= first+want && (minute != 11 && minute != 24 || g.db.Now().Sub(at) < time.Minute)
		})
		time.Sleep(100 * time.Millisecond)
		if n := g.openai.count("one@example.test"); n != first+want {
			t.Fatalf("minute %d: read %d times, want %d", minute, n-first, want)
		}
	}
}

// While the computer is paused for its address, OpenAI must not see its logins
// from there. They are kept, and go on when the address is good again.
func TestOwnLoginRestsWhilePaused(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 28)
	rules, err := g.db.IPRules()
	g.must(err)
	rules.Score = store.IPPause
	rules, _, err = g.db.SetIPRules(rules, nil, "platform")
	g.must(err)
	g.run(t)
	g.ctx = t.Context()
	g.login()
	g.signIn(id, "one")
	g.host(id)
	g.until("not installed", func() bool { return g.installed("one") && g.openai.count("one@example.test") > 0 })
	g.waitAck(t, id)

	device := g.core.Snapshot().Config.DeviceID
	pause := store.IPPauseRequest{DeviceID: device, TenantID: g.tenant, Rule: store.IPScore, Score: 41, Mark: "m", Version: rules.Version, Limit: -1}
	if got, err := g.db.PauseIP(pause); err != nil || got != store.IPPaused {
		t.Fatal("a client that can rest is not paused", got, err)
	}
	slow := func(what string, ok func() bool) {
		t.Helper()
		for until := time.Now().Add(45 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(until) {
				s := g.core.Snapshot()
				t.Fatalf("%s: status=%s notices=%+v", what, s.View.StatusText, s.View.Notices)
			}
		}
	}
	slow("the own login of the user is not back", func() bool { data, _ := readLive(g.path); return string(data) == g.personal })
	slow("the pause does not show", func() bool { return g.core.Snapshot().View.StatusText == "已暂停" })
	v := g.core.Snapshot().View
	if v.Pause == nil || !v.Pause.CanContinue || v.Pause.CardID != id || v.PillTone != "warn" || v.ExclusiveSwitching || len(v.PrimaryActions) != 0 ||
		len(v.Notices) != 1 || v.Notices[0].Text != "停用时 IP 评分 41，低于 60。换 IP 后自动恢复。" {
		t.Fatalf("%+v %+v", v.Pause, v)
	}
	// Days go by: the login is due for a renewal, and its quota for a reading.
	version, _ := g.file(id)
	renewed, read := g.openai.renewed.Load(), g.openai.count("one@example.test")
	g.skew.Store(int64(236 * time.Hour))
	g.offset.Store(int64(236 * time.Hour))
	for range 20 {
		g.core.TriggerGrantsRefresh()
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := g.core.Call(g.ctx, "refresh_exclusive", json.RawMessage(`{"id":"`+id+`"}`)); err == nil || !strings.Contains(err.Error(), "评分 41") {
		t.Fatal("a click reads the quota", err)
	}
	if now, _ := g.file(id); now != version || g.openai.renewed.Load() != renewed || g.openai.count("one@example.test") != read || g.openai.open() != 1 {
		t.Fatal("the login was used", now, version, g.openai.renewed.Load(), g.openai.count("one@example.test"), g.openai.open())
	}
	// The user goes on. What was on the screen is what counts.
	if _, err := g.core.Call(g.ctx, "ip_continue", json.RawMessage(`{"cardId":"`+id+`","heldAt":1}`)); err == nil {
		t.Fatal("went on with an outdated question")
	}
	raw, _ := json.Marshal(map[string]any{"cardId": id, "heldAt": v.Pause.HeldAt})
	_, err = g.core.Call(g.ctx, "ip_continue", raw)
	g.must(err)
	// Installation can finish first: the old login still has four hours left.
	slow("the account is not back and renewed", func() bool {
		return g.installed("one") && g.openai.renewed.Load() > renewed
	})
	if g.core.Snapshot().View.Pause != nil || g.openai.renewed.Load() != renewed+1 || g.openai.open() != 1 {
		t.Fatal("not as before", g.core.Snapshot().View.Pause, g.openai.renewed.Load())
	}
}

func TestOnlyDesktopsSignIn(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first")
	if _, err := g.core.Call(g.ctx, "exclusive_login_start", json.RawMessage(`{"id":"`+ids[0]+`"}`)); err == nil {
		t.Fatal("signs in without a window")
	}
}

// The shell has one connection for all its requests, and a look into the
// mailbox can take seconds. It must not hold up the rest.
func TestMailCodeIsReadOnTheSide(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	var looks atomic.Int32
	inner := g.server.Config.Handler
	g.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/exclusive/secret" {
			inner.ServeHTTP(w, r)
			return
		}
		value := ""
		if looks.Add(1) == 2 {
			value = "123456"
		}
		time.Sleep(300 * time.Millisecond)
		fmt.Fprintf(w, `{"value":%q}`, value)
	})
	g.run(t)
	g.login()
	s := g.start(id)
	var got []string
	for until := time.Now().Add(8 * time.Second); len(got) == 0 && time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
		begin := time.Now()
		out, err := g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":"mail"}`, s.Flow)))
		g.must(err)
		if took := time.Since(begin); took > 200*time.Millisecond {
			t.Fatal("waited for the mailbox", took)
		}
		if v := out.(store.ExclusiveSecret).Value; v != "" {
			got = append(got, v)
		}
	}
	if len(got) != 1 || got[0] != "123456" {
		t.Fatal(got, looks.Load())
	}
	// It is handed out once.
	out, err := g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":"mail"}`, s.Flow)))
	g.must(err)
	if out.(store.ExclusiveSecret).Value != "" {
		t.Fatal("handed out twice")
	}
}

// A code belongs to the latest mail. What was found, or is on its way, when
// OpenAI sends another one is over.
func TestMailCodeOfAnOlderMail(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	inner := g.server.Config.Handler
	hold, begun := make(chan struct{}), make(chan struct{}, 9)
	open := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(open)
	g.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/exclusive/secret" {
			inner.ServeHTTP(w, r)
			return
		}
		var body struct{ Resent int }
		_ = json.NewDecoder(r.Body).Decode(&body)
		begun <- struct{}{}
		switch body.Resent {
		case 0:
			fmt.Fprint(w, `{"value":"111111","waitMs":90000}`)
		case 1:
			<-hold
			fmt.Fprint(w, `{"value":"222222","waitMs":90000}`)
		case 2:
			fmt.Fprint(w, `{"value":"333333","waitMs":90000}`)
		default: // nothing came, and the time is over
			fmt.Fprint(w, `{"value":"","waitMs":0}`)
		}
	})
	g.run(t)
	g.login()
	s := g.start(id)
	ask := func(resent int) store.ExclusiveSecret {
		t.Helper()
		out, err := g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":"mail","resent":%d}`, s.Flow, resent)))
		g.must(err)
		return out.(store.ExclusiveSecret)
	}
	ask(0)
	<-begun
	time.Sleep(500 * time.Millisecond) // it is found by now
	if v := ask(1).Value; v != "" {
		t.Fatal("found for the first mail", v)
	}
	<-begun
	ask(2) // the look for the second one is still under way
	open()
	var got store.ExclusiveSecret
	for until := time.Now().Add(5 * time.Second); got.Value == "" && time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		got = ask(2)
	}
	if got.Value != "333333" {
		t.Fatal(got.Value)
	}
	for until := time.Now().Add(5 * time.Second); got.ExpiresInMs >= 0 && time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		if got = ask(3); got.Value != "" {
			t.Fatal(got.Value)
		}
	}
	if got.ExpiresInMs != -1 {
		t.Fatal("does not say that the time is over")
	}
}

// The server says how long to wait for a code. One from before that question
// refuses it, and gets the older one.
func TestMailCodeAsksAsTheServerUnderstands(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprint(old), func(t *testing.T) {
			g := newSigninGateway(t)
			id := g.sell("one", 5)
			inner := g.server.Config.Handler
			var asked []map[string]any
			var mu sync.Mutex
			g.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/agent/v1/exclusive/secret" {
					inner.ServeHTTP(w, r)
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				defer mu.Unlock()
				asked = append(asked, body)
				if _, known := body["waits"]; old && known {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":"?"}`)
					return
				}
				fmt.Fprint(w, `{"value":"","waitMs":90000}`)
			})
			g.run(t)
			g.login()
			s := g.start(id)
			var left int64
			for until := time.Now().Add(8 * time.Second); left == 0 && time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
				out, err := g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":"mail","resent":2,"passwordRefused":true}`, s.Flow)))
				if err != nil {
					t.Fatal("tells the person about it", err)
				}
				left = out.(store.ExclusiveSecret).ExpiresInMs
			}
			mu.Lock()
			defer mu.Unlock()
			if left != 90000 || asked[0]["waits"] != true || asked[0]["resent"] != 2.0 || asked[0]["passwordRefused"] != true {
				t.Fatal(left, asked)
			}
			if old && (len(asked) < 2 || asked[1]["waits"] != nil) {
				t.Fatal(asked)
			}
		})
	}
}

// A server that does not know the website still says how long to wait.
func TestMailCodeWithoutTheWebsite(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	inner := g.server.Config.Handler
	var known atomic.Bool
	g.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/exclusive/secret" {
			inner.ServeHTTP(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, asks := body["visit"]; asks && !known.Load() {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"value":"","waitMs":90000,"visit":%t}`, body["visit"] == "able" && body["waits"] == true)
	})
	g.run(t)
	g.login()
	for _, knows := range []bool{false, true} {
		known.Store(knows)
		s := g.start(id)
		var got store.ExclusiveSecret
		for until := time.Now().Add(8 * time.Second); got.ExpiresInMs == 0 && time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
			out, err := g.core.Call(g.ctx, "exclusive_login_secret", json.RawMessage(fmt.Sprintf(`{"flow":%q,"field":"mail","visit":"able"}`, s.Flow)))
			g.must(err)
			got = out.(store.ExclusiveSecret)
		}
		if got.ExpiresInMs != 90000 || got.Visit != knows {
			t.Fatal(knows, got.ExpiresInMs, got.Visit)
		}
	}
}

func TestHiddenCardSignInAndExistingGrant(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	g.run(t)
	g.login()
	g.signIn(id, "one")
	g.host(id)
	g.until("installed", func() bool { return g.installed("one") })
	hide := true
	g.must(g.db.EditExclusive(id, store.ExclusiveEdit{HideInfo: &hide}, "platform"))
	g.until("hidden", func() bool { return g.card(id).HideInfo })
	snap := g.core.Snapshot()
	view := agent.BuildSnapshotView(snap, time.Now())
	raw, _ := json.Marshal([]any{snap, view})
	if strings.Contains(string(raw), "one@example.test") || view.InstalledEmail != store.ExclusiveAlias(id) || view.ExclusiveSwitching {
		t.Fatal("stale identity after hiding")
	}
	for method, params := range map[string]any{
		"checkup_state":      snap.Config,
		"export_diagnostics": nil,
		"preview_report":     agent.ReportParams{Kind: "manual", Category: "other", Title: "反馈", Description: "账号切换", IncludeLogs: true},
	} {
		data, err := json.Marshal(params)
		g.must(err)
		reply, err := g.core.Call(g.ctx, method, data)
		g.must(err)
		text, err := json.Marshal(reply)
		g.must(err)
		for _, v := range []string{"one@example.test", "card-password", "JBSWY3DPEHPK3PXP"} {
			if strings.Contains(string(text), v) {
				t.Fatal("private field in", method)
			}
		}
	}
	if _, err := g.ask("exclusive_secret", map[string]string{"id": id, "field": "password"}); err == nil {
		t.Fatal("password view allowed")
	}
	s, err := g.ask("exclusive_login_start", map[string]any{"id": id, "private": true})
	g.must(err)
	s = g.phase(s.Flow, agent.SigninOpen)
	if !s.HideInfo || s.Email != "one@example.test" {
		t.Fatal("missing private window state")
	}
	if _, err = g.ask("exclusive_login_secret", map[string]string{"flow": s.Flow, "field": "password"}); err != nil {
		t.Fatal(err)
	}
	g.person <- g.openai.signIn("somebody@example.test")
	g.until("mismatch", func() bool {
		s, _ = g.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
		return s.Phase == agent.SigninFailed
	})
	if strings.Contains(s.Error, "@") || s.Email != "" {
		t.Fatal("email in sign-in error")
	}
}

func TestHiddenSignInAndSwitch(t *testing.T) {
	g := newSigninGateway(t)
	first, second := g.sell("one", 5), g.sell("two", 5)
	hidden := true
	for _, id := range []string{first, second} {
		g.must(g.db.EditExclusive(id, store.ExclusiveEdit{HideInfo: &hidden}, "platform"))
	}
	g.run(t)
	g.login()
	for i, id := range []string{first, second} {
		name := []string{"one", "two"}[i]
		s, err := g.ask("exclusive_login_start", map[string]any{"id": id, "private": true})
		g.must(err)
		s = g.phase(s.Flow, agent.SigninOpen)
		if _, err = g.ask("exclusive_login_secret", map[string]any{"flow": s.Flow, "field": "password", "copy": true}); err == nil {
			t.Fatal("copy allowed")
		}
		g.person <- g.openai.signIn(name + "@example.test")
		if end := g.phase(s.Flow, agent.SigninDone); end.Email != "" {
			t.Fatal("retained email")
		}
		g.host(id)
		g.until("switched", func() bool {
			v := g.core.Snapshot().View
			return g.installed(name) && v.InstalledEmail == store.ExclusiveAlias(id) && !v.ExclusiveSwitching
		})
	}
	if g.card(first).Email == g.card(second).Email {
		t.Fatal("indistinguishable cards")
	}
}

func TestHiddenFeatureWithOldServer(t *testing.T) {
	g := newSigninGateway(t)
	id := g.sell("one", 5)
	// The previous server ignores unknown features and accepts only id in
	// the strict start body. It has no close endpoint.
	legacy := func(r *http.Request) {
		r.Header.Del("X-ACCTS-Features")
		if strings.HasSuffix(r.URL.Path, "/state") {
			r.Header.Set("X-ACCTS-Features", "client-login,ip-pause")
		}
		if strings.HasSuffix(r.URL.Path, "/login/close") {
			t.Error("called a new route on the old server")
		}
	}
	g.asked.Store(&legacy)
	g.run(t)
	g.login()
	s, err := g.ask("exclusive_login_start", map[string]any{"id": id, "private": true})
	g.must(err)
	s = g.phase(s.Flow, agent.SigninOpen)
	if s.HideInfo || s.Email != "one@example.test" {
		t.Fatal("incorrect fallback")
	}
	_, err = g.ask("exclusive_login_secret", map[string]any{"field": "password", "copy": true, "flow": s.Flow})
	g.must(err)
	g.person <- g.openai.signIn(s.Email)
	g.phase(s.Flow, agent.SigninDone)
}
