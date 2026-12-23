package agent_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// gatewayConfig changes the server of the next gateway.
var gatewayConfig func(*server.Config)

type exclusiveGateway struct {
	server         *httptest.Server
	db             *store.Store
	sched          *scheduler.Coordinator
	core           *agent.Core
	app            *simulatedApp
	offset         *atomic.Int64
	tenant         string
	path, personal string
	dir            string
	ctx            context.Context
	hub            *hub.Hub
	openai         *oauth.Client // of the server
	// hold, when set, keeps new streams waiting until it is closed.
	hold    atomic.Pointer[chan struct{}]
	waiting atomic.Int64
}

// holdStreams keeps the computer in its connection attempt until release.
func (g *exclusiveGateway) holdStreams(t *testing.T) (release func()) {
	gate := make(chan struct{})
	release = sync.OnceFunc(func() { g.hold.Store(nil); close(gate) })
	g.waiting.Store(0)
	g.hold.Store(&gate)
	t.Cleanup(release)
	return release
}

func (g *exclusiveGateway) waitHeld(t *testing.T) {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); g.waiting.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("no connection attempt", g.core.Snapshot().ConnectionState)
		}
	}
}

func (g *exclusiveGateway) call(t *testing.T, method, body string) {
	t.Helper()
	if _, err := g.core.Call(g.ctx, method, json.RawMessage(body)); err != nil {
		t.Fatal(err)
	}
}

// signIn logs in and installs a card the way the desktop shell does. The
// login alone must leave this computer on its personal account.
func (g *exclusiveGateway) signIn(t *testing.T, id string) {
	t.Helper()
	g.call(t, "login", `{"username":"demo","password":"password-managed-1"}`)
	for range 3 {
		g.core.TriggerGrantsRefresh()
		time.Sleep(50 * time.Millisecond)
	}
	s := g.core.Snapshot()
	if data, _ := os.ReadFile(g.path); string(data) != g.personal || s.ConnectionState != "disconnected" || !s.View.ExclusivePaused || len(s.View.ExclusiveAccounts) == 0 {
		t.Fatalf("login installed a card by itself: state=%s disk=%s", s.ConnectionState, data)
	}
	g.call(t, "set_hosting_intent", `{"intent":"auto"}`)
	g.call(t, "set_exclusive_current", `{"id":"`+id+`"}`)
}

// wait for a card on disk, or for the personal login when account is "".
func (g *exclusiveGateway) wait(t *testing.T, account, content string) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for {
		s := g.core.Snapshot()
		data, _ := os.ReadFile(g.path)
		if strings.Contains(string(data), "secret-") {
			t.Fatal("real refresh token delivered")
		}
		if account == "" {
			if strings.Contains(string(data), "personal-at") && s.View.InstalledEmail == "" {
				return
			}
		} else if s.Grant.AccountID == account && s.View.InstalledEmail == content+"@example.test" && s.View.ExclusiveCurrentID == account && strings.Contains(string(data), "at-"+content) {
			codexIdentity(t, data, account, content+"@example.test")
			return
		}
		if time.Now().After(until) {
			t.Fatalf("missing %s state=%s phase=%s installed=%q error=%s disk=%s", content, s.ConnectionState, s.Lifecycle.DesktopPhase, s.View.InstalledEmail, s.LastError, data)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// codexIdentity reads id_token the way Codex does: three non-empty parts and
// a base64url JSON payload. Codex rejects auth.json when this fails.
func codexIdentity(t *testing.T, data []byte, account, email string) {
	t.Helper()
	var doc struct {
		Tokens struct {
			IDToken string `json:"id_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	p := strings.Split(doc.Tokens.IDToken, ".")
	if len(p) != 3 || p[0] == "" || p[1] == "" || p[2] == "" {
		t.Fatalf("Codex cannot read id_token %q", doc.Tokens.IDToken)
	}
	raw, err := base64.RawURLEncoding.DecodeString(p[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Email string `json:"email"`
		Auth  struct {
			Account string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil || claims.Email != email || claims.Auth.Account != account {
		t.Fatalf("id_token describes %+v, want %s %s: %v", claims, email, account, err)
	}
}

// waitAck waits until the server has recorded the device's ack for account.
// A later clock jump would otherwise let the ack expire the grant first, and
// that path leaves the wipe to the next heartbeat.
func (g *exclusiveGateway) waitAck(t *testing.T, account string) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for {
		devices, err := g.db.ListTenantActiveDevices(g.tenant)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range devices {
			if a, err := g.db.GetActiveGrantForDevice(id); err == nil && a != nil && a.AccountID == account && a.LastAckGeneration > 0 {
				return
			}
		}
		if time.Now().After(until) {
			t.Fatalf("server never recorded the ack for %s", account)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func newExclusiveGateway(t *testing.T, cards ...string) (*exclusiveGateway, []string) {
	t.Helper()
	g, ids := newIdleGateway(t, cards...)
	g.run(t)
	return g, ids
}

// newIdleGateway leaves the computer switched off, see run.
func newIdleGateway(t *testing.T, cards ...string) (*exclusiveGateway, []string) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	v, err := vault.New(make([]byte, 32))
	check(err)
	db, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"), v)
	check(err)
	t.Cleanup(func() { db.Close() })
	oa := oauth.NewClient()
	g := &exclusiveGateway{db: db, offset: new(atomic.Int64), openai: oa}
	db.SetClock(func() time.Time { return time.Now().Add(time.Duration(g.offset.Load())) })
	t.Cleanup(oa.CloseIdleConnections)
	h := hub.New()
	g.sched = scheduler.New(db, oa, h, scheduler.DefaultConfig())
	cfg := server.Config{AdminKey: "admin-fixture-12345678901234567"}
	if gatewayConfig != nil {
		gatewayConfig(&cfg)
	}
	srv := server.New(db, oa, g.sched, h, cfg)
	handler := srv.Handler()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate := g.hold.Load(); gate != nil && r.URL.Path == "/agent/v2/stream" {
			g.waiting.Add(1)
			select {
			case <-*gate:
			case <-r.Context().Done():
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	g.server = ts
	g.hub = h
	t.Cleanup(srv.Wait)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Shutdown)
	g.tenant, err = db.CreateTenant(store.TenantInput{Name: "demo", Username: "demo", Password: "password-managed-1", MaxDevices: 2, UserKind: "exclusive"}, "platform")
	check(err)
	var ids []string
	for i, name := range cards {
		email := name + "@example.test"
		id, err := db.CreateExclusive(store.ExclusiveInput{Email: email, Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", ValidDays: int64(i + 1)}, "platform")
		check(err)
		check(db.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: email, PlanType: "pro", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: time.Now().Add(72 * time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "at-" + name, RefreshToken: "secret-" + name, ChatGPTAccountID: id}, SourceKind: "login", Actor: "platform"}))
		a, err := db.Exclusive(id)
		check(err)
		_, err = db.SaveExclusiveQuota(a, "pro", store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 604800}, "", false)
		check(err)
		check(db.AssignExclusive(id, g.tenant, "platform"))
		ids = append(ids, id)
	}
	t.Setenv("OLIVER_ACCTS_SERVER_URL", ts.URL)
	t.Setenv("OLIVER_ACCTS_CA", writeCertPEM(t, ts))
	home, dir := t.TempDir(), t.TempDir()
	g.dir = dir
	g.path = filepath.Join(home, "auth.json")
	g.personal = `{"auth_mode":"chatgpt","tokens":{"access_token":"personal-at","refresh_token":"personal-rt","account_id":"personal"}}`
	check(os.WriteFile(g.path, []byte(g.personal), 0600))
	g.core, err = agent.NewCore(dir, []string{home})
	check(err)
	g.app = &simulatedApp{}
	g.core.DesktopRunning = g.app.running.Load
	g.core.Desktop = agent.NewDesktopManager(g.app)
	g.core.HostMode = "background"
	return g, ids
}

func (g *exclusiveGateway) run(t *testing.T) {
	t.Helper()
	go func() { _ = g.core.Run(t.Context()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	g.ctx = ctx
	if err := g.core.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	// t.Context() is canceled before cleanups run, so it would not wait for
	// Run to stop writing into the state directory TempDir removes.
	t.Cleanup(func() { g.core.ShutdownLocal(context.Background()) })
}

func TestExclusiveLifecycleGateway(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first", "second")
	a, b := ids[0], ids[1]
	g.signIn(t, a)
	g.wait(t, a, "first")
	g.call(t, "set_exclusive_auto_switch", `{"enabled":true}`)
	if !g.core.Snapshot().View.ExclusiveAutoSwitch {
		t.Fatal("missing auto switch")
	}
	g.call(t, "set_exclusive_current", `{"id":"`+b+`"}`)
	g.wait(t, b, "second")
	g.waitAck(t, b)
	g.offset.Store(int64(3 * 24 * time.Hour))
	if err := g.sched.ExpireGrants(); err != nil {
		t.Fatal(err)
	}
	g.wait(t, "", "personal")
}

// Nobody has to quit ChatGPT to sign in, change the account or sign out, not
// even where it cannot ask about running tasks, as on Windows.
func TestExclusiveClicksRestartDesktop(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first", "second")
	g.app.running.Store(true)
	g.app.cannotAsk.Store(true)
	restarted := func(times int32) {
		t.Helper()
		for until := time.Now().Add(5 * time.Second); g.app.opens.Load() != times || !g.app.running.Load(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(until) {
				t.Fatalf("quit %d and opened %d times, want %d: %+v", g.app.quits.Load(), g.app.opens.Load(), times, g.core.Snapshot().Lifecycle)
			}
		}
		if g.app.quits.Load() != times {
			t.Fatalf("quit %d times for %d changes", g.app.quits.Load(), times)
		}
	}
	g.signIn(t, ids[0])
	g.wait(t, ids[0], "first")
	restarted(1)
	g.call(t, "set_exclusive_current", `{"id":"`+ids[1]+`"}`)
	g.wait(t, ids[1], "second")
	restarted(2)
	g.call(t, "restore_personal", "")
	g.wait(t, "", "personal")
	restarted(3)
}

// The login on this computer need not be a ChatGPT account. Codex also keeps an
// API key in auth.json. The click has to install the card, and signing out has
// to bring back the same bytes.
func TestExclusiveTakesOverOtherLogins(t *testing.T) {
	jwt := makeFullJWT("x@example.test", "inner", "user", time.Now().Add(time.Hour).Unix())
	for name, auth := range map[string]string{
		"api key":            `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test"}`,
		"no tokens":          `{"OPENAI_API_KEY":null,"tokens":null,"last_refresh":null}`,
		"empty object":       `{}`,
		"ambiguous identity": `{"tokens":{"id_token":"` + jwt + `","access_token":"` + jwt + `","refresh_token":"rt","account_id":"outer"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			g, ids := newExclusiveGateway(t, "first")
			g.app.running.Store(true)
			g.personal = auth
			if err := os.WriteFile(g.path, []byte(auth), 0600); err != nil {
				t.Fatal(err)
			}
			g.signIn(t, ids[0])
			g.wait(t, ids[0], "first")
			g.call(t, "restore_personal", "")
			if data, err := os.ReadFile(g.path); err != nil || string(data) != auth {
				t.Fatalf("login not put back: %s %v", data, err)
			}
			if s := g.core.Snapshot(); len(s.Lifecycle.Conflicts) != 0 || s.View.InstalledEmail != "" {
				t.Fatalf("not signed out: %+v", s.Lifecycle)
			}
			g.call(t, "set_hosting_intent", `{"intent":"auto"}`)
			g.call(t, "set_exclusive_current", `{"id":"`+ids[0]+`"}`)
			g.wait(t, ids[0], "first")
		})
	}
}

// Adding a directory restarts hosting. That goes on by itself, also if hosting
// was only started for this session, and covers the new directory.
func TestAddedDirectoryKeepsHosting(t *testing.T) {
	for _, intent := range []string{"auto", "session"} {
		t.Run(intent, func(t *testing.T) {
			g, ids := newExclusiveGateway(t, "first")
			g.app.running.Store(true)
			g.signIn(t, ids[0])
			g.wait(t, ids[0], "first")
			if intent == "session" {
				// As on Windows, and on a Mac without the background service.
				g.core.ShutdownLocal(g.ctx)
				core, err := agent.NewCore(g.dir, []string{filepath.Dir(g.path)})
				if err != nil {
					t.Fatal(err)
				}
				core.DesktopRunning, core.Desktop, core.HostMode = g.app.running.Load, agent.NewDesktopManager(g.app), "session"
				agent.AttachSessionParent(core)
				go func() { _ = core.Run(t.Context()) }()
				t.Cleanup(func() { core.ShutdownLocal(context.Background()) })
				if err := core.WaitReady(g.ctx); err != nil {
					t.Fatal(err)
				}
				g.core = core
			}
			g.call(t, "set_hosting_intent", `{"intent":"`+intent+`"}`)
			g.call(t, "set_exclusive_current", `{"id":"`+ids[0]+`"}`)
			g.wait(t, ids[0], "first")

			const key = `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test"}`
			added := filepath.Join(t.TempDir(), "auth.json")
			if err := os.WriteFile(added, []byte(key), 0600); err != nil {
				t.Fatal(err)
			}
			homes, _ := json.Marshal(map[string][]string{"homes": {filepath.Dir(g.path), filepath.Dir(added)}})
			g.call(t, "update_codex_homes", string(homes))
			g.wait(t, ids[0], "first")
			for until := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if data, _ := os.ReadFile(added); strings.Contains(string(data), "at-first") {
					break
				}
				if time.Now().After(until) {
					t.Fatal("the new directory is not hosted")
				}
			}
			g.call(t, "restore_personal", "")
			for path, want := range map[string]string{g.path: g.personal, added: key} {
				if data, err := os.ReadFile(path); err != nil || string(data) != want {
					t.Fatalf("%s not put back: %s %v", path, data, err)
				}
			}
			// Without hosting it only changes the list.
			homes, _ = json.Marshal(map[string][]string{"homes": {filepath.Dir(g.path)}})
			g.call(t, "update_codex_homes", string(homes))
			if s := g.core.Snapshot(); s.ConnectionState != "disconnected" {
				t.Fatal("started hosting by itself:", s.ConnectionState)
			}
		})
	}
}

// The connection comes back so late that ChatGPT is already open again. The person
// has confirmed that it restarts, so nobody has to close it by hand.
func TestSlowConnectionAfterADirectoryChange(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first")
	g.app.running.Store(true)
	g.app.cannotAsk.Store(true) // Windows
	g.signIn(t, ids[0])
	g.wait(t, ids[0], "first")
	for until := time.Now().Add(5 * time.Second); !g.app.running.Load(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("ChatGPT is not opened again")
		}
	}
	opens := g.app.opens.Load()
	release := g.holdStreams(t)
	homes, _ := json.Marshal(map[string][]string{"homes": {filepath.Dir(g.path), t.TempDir()}})
	g.call(t, "update_codex_homes", string(homes))
	g.waitHeld(t)
	for until := time.Now().Add(15 * time.Second); g.app.opens.Load() == opens; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("ChatGPT stays closed while it connects")
		}
	}
	release()
	g.wait(t, ids[0], "first")
}

// The system refuses to start the background service, and the person tries again.
// Each attempt is a session of its own that hands its account over.
func TestRetriedBackgroundKeepsTheAccount(t *testing.T) {
	for _, attempts := range []int{1, 2, 3} {
		g, ids := newExclusiveGateway(t, "first", "second")
		boot := func(mode string) {
			t.Helper()
			g.core.ShutdownLocal(g.ctx)
			core, err := agent.NewCore(g.dir, []string{filepath.Dir(g.path)})
			if err != nil {
				t.Fatal(err)
			}
			core.DesktopRunning, core.Desktop, core.HostMode = g.app.running.Load, agent.NewDesktopManager(g.app), mode
			if mode == "session" {
				agent.AttachSessionParent(core)
			}
			go func() { _ = core.Run(t.Context()) }()
			t.Cleanup(func() { core.ShutdownLocal(context.Background()) })
			if err := core.WaitReady(g.ctx); err != nil {
				t.Fatal(err)
			}
			g.core = core
		}
		g.call(t, "login", `{"username":"demo","password":"password-managed-1"}`)
		boot("session")
		g.call(t, "set_hosting_intent", `{"intent":"session"}`)
		g.call(t, "set_exclusive_current", `{"id":"`+ids[1]+`"}`)
		g.wait(t, ids[1], "second")
		for i := range attempts {
			if i > 0 {
				boot("session")
			}
			g.call(t, "set_hosting_intent", `{"intent":"auto"}`)
		}
		boot("background")
		g.wait(t, ids[1], "second")
	}
}

// Such a login cannot be kept in the list of personal accounts. Switching to
// one of those is refused before it costs the user the running account.
func TestSwitchKeepsHostingOverALoginThatCannotBeSaved(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first")
	g.app.running.Store(true)
	// Sign in once with an ordinary login, which is then listed.
	g.signIn(t, ids[0])
	g.wait(t, ids[0], "first")
	g.call(t, "restore_personal", "")
	slots := g.core.Snapshot().PersonalAccounts
	if len(slots) != 1 {
		t.Fatalf("personal accounts: %+v", slots)
	}
	const key = `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test"}`
	g.personal = key
	if err := os.WriteFile(g.path, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	g.call(t, "set_hosting_intent", `{"intent":"auto"}`)
	g.call(t, "set_exclusive_current", `{"id":"`+ids[0]+`"}`)
	g.wait(t, ids[0], "first")
	hosted, err := os.ReadFile(g.path)
	if err != nil {
		t.Fatal(err)
	}
	quits := g.app.quits.Load()
	raw, _ := json.Marshal(map[string]string{"source": "personal", "id": slots[0].ID})
	if _, err := g.core.Call(t.Context(), "switch_account", raw); err == nil || !strings.Contains(err.Error(), "非 ChatGPT 登录格式") {
		t.Fatal(err)
	}
	if now, _ := os.ReadFile(g.path); string(now) != string(hosted) || g.app.quits.Load() != quits || g.core.Snapshot().ConnectionState != "online" {
		t.Fatal("a refused switch stopped hosting")
	}
	g.call(t, "restore_personal", "")
	if data, err := os.ReadFile(g.path); err != nil || string(data) != key {
		t.Fatalf("login not put back: %s %v", data, err)
	}
}

// A login from the server without its marker, or a file nobody can read, is
// still never replaced, nor is ChatGPT asked to quit for it. The reason has to
// reach the log, which is all that a report has.
func TestExclusiveRefusesUnownedLogin(t *testing.T) {
	for name, auth := range map[string]string{
		"managed":  `{"tokens":{"access_token":"at","refresh_token":"` + vault.PlaceholderRefreshToken + `"}}`,
		"unusable": `{"tokens":`,
	} {
		t.Run(name, func(t *testing.T) {
			g, ids := newExclusiveGateway(t, "first")
			g.app.running.Store(true)
			release := g.holdStreams(t)
			g.signIn(t, ids[0])
			g.waitHeld(t)
			// Written after the click, so only the check on the stream sees it.
			if err := os.WriteFile(g.path, []byte(auth), 0600); err != nil {
				t.Fatal(err)
			}
			release()
			for until := time.Now().Add(5 * time.Second); len(g.core.Snapshot().Lifecycle.Conflicts) == 0 || g.core.Snapshot().ConnectionState != "disconnected"; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(until) {
					t.Fatalf("not refused: %+v", g.core.Snapshot().Lifecycle)
				}
			}
			if data, _ := os.ReadFile(g.path); string(data) != auth || g.app.quits.Load() != 0 {
				t.Fatalf("quit %d times, disk=%s", g.app.quits.Load(), data)
			}
			if data, _ := os.ReadFile(filepath.Join(g.dir, "logs", "agent.log")); !strings.Contains(string(data), "WARN connection disconnected ") {
				t.Fatalf("reason not logged: %s", data)
			}
		})
	}
}

// A user who switches this computer to a personal login keeps it, even
// when the card changes elsewhere, until they select the cloud account.
func TestExclusivePersonalSwitchHoldsDevice(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first", "second")
	a, b := ids[0], ids[1]
	g.signIn(t, a)
	g.wait(t, a, "first")
	slots := g.core.Snapshot().PersonalAccounts
	if len(slots) != 1 {
		t.Fatal("personal login not kept", slots)
	}
	g.call(t, "switch_account", `{"source":"personal","id":"`+slots[0].ID+`"}`)
	g.wait(t, "", "personal")
	if !g.core.Snapshot().View.ExclusivePaused {
		t.Fatal("paused device not shown as paused")
	}
	device := g.core.Snapshot().Config.DeviceID
	// The portal selects another card, and the scheduler keeps evaluating.
	if err := g.db.SetExclusiveCurrent(g.tenant, device, b, "tenant"); err != nil {
		t.Fatal(err)
	}
	if err := g.db.SetExclusiveAutoSwitch(g.tenant, true, "tenant"); err != nil {
		t.Fatal(err)
	}
	var standby string
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		g.core.TriggerGrantsRefresh()
		if err := g.sched.ExpireGrants(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		if data, _ := os.ReadFile(g.path); !strings.Contains(string(data), "personal-at") {
			t.Fatal("personal login replaced", string(data))
		}
		for _, cg := range g.core.Snapshot().CloudGrants {
			if cg.AccountID == b && cg.Status == store.GrantStatusStandby {
				standby = cg.ID
			}
		}
	}
	if standby == "" {
		t.Fatal("new card not listed as paused", g.core.Snapshot().CloudGrants)
	}
	g.call(t, "set_exclusive_current", `{"id":"`+b+`"}`)
	g.wait(t, b, "second")
	if g.core.Snapshot().View.ExclusivePaused {
		t.Fatal("hosting device still shown as paused")
	}
}

// Selecting a card on an idle device starts it before the call returns,
// not at the next state poll about 15 seconds later.
func TestExclusiveSelectionStartsIdleDevice(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first", "second")
	a, b := ids[0], ids[1]
	if err := g.db.SetExclusiveAutoSwitch(g.tenant, false, "tenant"); err != nil {
		t.Fatal(err)
	}
	g.signIn(t, a)
	g.wait(t, a, "first")
	g.waitAck(t, a)
	// Without automatic switching, an expired card leaves the device idle.
	g.offset.Store(int64(25 * time.Hour))
	if err := g.sched.ExpireGrants(); err != nil {
		t.Fatal(err)
	}
	g.wait(t, "", "personal")
	until := time.Now().Add(5 * time.Second)
	for s := g.core.Snapshot(); s.ConnectionState != "disconnected"; s = g.core.Snapshot() {
		if time.Now().After(until) {
			t.Fatal("device not idle after expiry", s.ConnectionState)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if g.core.Snapshot().View.ExclusivePaused {
		t.Fatal("an expired card shown as a paused device")
	}
	g.call(t, "set_exclusive_current", `{"id":"`+b+`"}`)
	if s := g.core.Snapshot(); s.ConnectionState == "disconnected" {
		t.Fatalf("selection waits for the next poll: state=%s error=%s", s.ConnectionState, s.LastError)
	}
	g.wait(t, b, "second")
	g.call(t, "stop_hosting", `{}`)
	g.wait(t, "", "personal")
	if !g.core.Snapshot().View.ExclusivePaused {
		t.Fatal("stopped device not shown as paused")
	}
	// Signing in again after a stop needs only one selection.
	g.call(t, "set_hosting_intent", `{"intent":"auto"}`)
	g.call(t, "set_exclusive_current", `{"id":"`+b+`"}`)
	g.wait(t, b, "second")
}

// A second choice made while the first is still connecting must win. The
// server has already withdrawn the grant that the connection asks for, and a
// computer that was stopped gets a standby grant, which nothing else starts.
func TestExclusiveSelectionReplacesPendingConnection(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first", "second")
	a, b := ids[0], ids[1]
	g.signIn(t, a)
	g.wait(t, a, "first")
	g.waitAck(t, a)
	g.call(t, "stop_hosting", `{}`)
	g.wait(t, "", "personal")
	g.call(t, "set_hosting_intent", `{"intent":"auto"}`)
	release := g.holdStreams(t)
	g.call(t, "set_exclusive_current", `{"id":"`+a+`"}`)
	g.waitHeld(t)
	if s := g.core.Snapshot(); s.ConnectionState != "connecting" {
		t.Fatal("not connecting", s.ConnectionState)
	}
	g.call(t, "set_exclusive_current", `{"id":"`+b+`"}`)
	release()
	g.wait(t, b, "second")
}

// The same choice made while an installed card reconnects.
func TestExclusiveSelectionWhileReconnecting(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first", "second")
	a, b := ids[0], ids[1]
	g.signIn(t, a)
	g.wait(t, a, "first")
	g.waitAck(t, a)
	release := g.holdStreams(t)
	g.hub.CloseAll(websocket.StatusServiceRestart, "restart")
	g.waitHeld(t)
	g.call(t, "set_exclusive_current", `{"id":"`+b+`"}`)
	release()
	g.wait(t, b, "second")
}

// While macOS waits for the user to allow the background helper, the window
// may start a session process only to read card details. The "auto" intent on
// disk belongs to the background helper, so that process must not host.
func TestExclusiveSessionLeavesBackgroundIntent(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first")
	g.signIn(t, ids[0])
	g.wait(t, ids[0], "first")
	g.waitAck(t, ids[0])
	release := g.holdStreams(t)
	g.call(t, "set_hosting_intent", `{"intent":"auto"}`)
	g.core.ShutdownLocal(g.ctx)

	core, err := agent.NewCore(g.dir, []string{filepath.Dir(g.path)})
	if err != nil {
		t.Fatal(err)
	}
	core.DesktopRunning = func() bool { return false }
	core.HostMode = "session"
	agent.AttachSessionParent(core)
	go func() { _ = core.Run(t.Context()) }()
	t.Cleanup(func() { core.ShutdownLocal(context.Background()) })
	if err := core.WaitReady(g.ctx); err != nil {
		t.Fatal(err)
	}
	g.core = core
	g.waiting.Store(0)
	release()
	active := false
	for until := time.Now().Add(time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
		g.call(t, "exclusive_secret", `{"id":"`+ids[0]+`","field":"code"}`)
		core.TriggerGrantsRefresh()
		s := core.Snapshot()
		for _, cg := range s.CloudGrants {
			active = active || cg.AccountID == ids[0] && cg.Status == store.GrantStatusActive
		}
		if s.ConnectionState != "disconnected" {
			t.Fatal("reading card details started hosting:", s.ConnectionState)
		}
	}
	if !active {
		t.Fatal("the server no longer offers this card; the test proves nothing")
	}
	// The user's own choice still starts this session.
	g.call(t, "set_hosting_intent", `{"intent":"session"}`)
	g.call(t, "set_exclusive_current", `{"id":"`+ids[0]+`"}`)
	g.wait(t, ids[0], "first")
}

// The window gets one field at a time; nothing private enters a snapshot,
// the logs or the state directory.
func TestExclusiveSecretStaysInMemory(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first")
	g.signIn(t, ids[0])
	g.wait(t, ids[0], "first")
	read := func(field string) store.ExclusiveSecret {
		t.Helper()
		out, err := g.core.Call(g.ctx, "exclusive_secret", json.RawMessage(`{"id":"`+ids[0]+`","field":"`+field+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		return out.(store.ExclusiveSecret)
	}
	if p := read("password"); p.Value != "fake-password" {
		t.Fatal("wrong password")
	}
	if c := read("code"); len(c.Value) != 6 || c.ExpiresInMs <= 0 {
		t.Fatal("wrong code")
	}
	for _, bad := range []string{`{}`, `{"id":"` + ids[0] + `"}`, `{"id":"` + ids[0] + `","field":"totpSecret"}`, `{"id":"other","field":"code"}`} {
		if _, err := g.core.Call(g.ctx, "exclusive_secret", json.RawMessage(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	g.call(t, "refresh_exclusive", `{"id":"`+ids[0]+`"}`)
	snap, _ := json.Marshal(g.core.Snapshot())
	files := string(snap)
	err := filepath.WalkDir(g.dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			data, _ := os.ReadFile(path)
			files += string(data)
		}
		return nil
	})
	if err != nil || strings.Contains(files, "fake-password") || strings.Contains(files, "JBSWY3DPEHPK3PXP") {
		t.Fatal("private field kept on this computer", err)
	}
}

func TestExclusiveDeletionRestoresPersonalLogin(t *testing.T) {
	g, ids := newExclusiveGateway(t, "closing", "idle")
	id := ids[0]
	g.signIn(t, id)
	g.wait(t, id, "closing")
	g.waitAck(t, id)
	p, err := g.db.PreviewAccountDeletion(id)
	if err != nil {
		t.Fatal(err)
	}
	post := cleanupAdmin(t, g.server)
	post("/api/accounts/"+id+"/deletion", `{"impactVersion":"`+p.ImpactVersion+`","revokeUpstream":false}`)
	g.wait(t, "", "personal")
	raw, err := os.ReadFile(g.path)
	if err != nil || string(raw) != g.personal {
		t.Fatal("personal backup was changed", err)
	}
	s := g.core.Snapshot()
	d, err := g.db.DispatchState(s.Config.DeviceID)
	if err != nil || d.Enabled {
		t.Fatal("previously active card is still enabled", err)
	}
	if _, err := g.db.Exclusive(ids[1]); err != nil {
		t.Fatal("unrelated card deleted", err)
	}
}
