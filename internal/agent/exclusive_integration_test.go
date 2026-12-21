package agent_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

type exclusiveGateway struct {
	db             *store.Store
	sched          *scheduler.Coordinator
	core           *agent.Core
	offset         *atomic.Int64
	tenant         string
	path, personal string
	ctx            context.Context
}

func (g *exclusiveGateway) call(t *testing.T, method, body string) {
	t.Helper()
	if _, err := g.core.Call(g.ctx, method, json.RawMessage(body)); err != nil {
		t.Fatal(err)
	}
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
	g := &exclusiveGateway{db: db, offset: new(atomic.Int64)}
	db.SetClock(func() time.Time { return time.Now().Add(time.Duration(g.offset.Load())) })
	oa := oauth.NewClient()
	t.Cleanup(oa.CloseIdleConnections)
	h := hub.New()
	g.sched = scheduler.New(db, oa, h, scheduler.DefaultConfig())
	srv := server.New(db, oa, g.sched, h, server.Config{AdminKey: "admin-fixture-12345678901234567"})
	ts := httptest.NewTLSServer(srv.Handler())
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
		a, err = db.Exclusive(id)
		check(err)
		check(db.AssignExclusive(id, g.tenant, a.SampleID, "platform"))
		ids = append(ids, id)
	}
	t.Setenv("OLIVER_ACCTS_SERVER_URL", ts.URL)
	t.Setenv("OLIVER_ACCTS_CA", writeCertPEM(t, ts))
	home, dir := t.TempDir(), t.TempDir()
	g.path = filepath.Join(home, "auth.json")
	g.personal = `{"auth_mode":"chatgpt","tokens":{"access_token":"personal-at","refresh_token":"personal-rt","account_id":"personal"}}`
	check(os.WriteFile(g.path, []byte(g.personal), 0600))
	g.core, err = agent.NewCore(dir, "", []string{home})
	check(err)
	app := &simulatedApp{}
	g.core.DesktopRunning = app.running.Load
	g.core.Desktop = agent.NewDesktopManager(app)
	g.core.HostMode = "background"
	go func() { _ = g.core.Run(t.Context()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	g.ctx = ctx
	check(g.core.WaitReady(ctx))
	// t.Context() is canceled before cleanups run, so it would not wait for
	// Run to stop writing into the state directory TempDir removes.
	t.Cleanup(func() { g.core.ShutdownLocal(context.Background()) })
	return g, ids
}

func TestExclusiveLifecycleGateway(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first", "second")
	a, b := ids[0], ids[1]
	g.call(t, "login", `{"username":"demo","password":"password-managed-1"}`)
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

// A user who switches this computer to a personal login keeps it, even
// when the card changes elsewhere, until they select the cloud account.
func TestExclusivePersonalSwitchHoldsDevice(t *testing.T) {
	g, ids := newExclusiveGateway(t, "first", "second")
	a, b := ids[0], ids[1]
	g.call(t, "login", `{"username":"demo","password":"password-managed-1"}`)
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
	// The portal selects another card, and the scheduler keeps evaluating.
	if err := g.db.SetExclusiveCurrent(g.tenant, b, "tenant"); err != nil {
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
	g.call(t, "switch_account", `{"source":"cloud","id":"`+standby+`"}`)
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
	g.call(t, "login", `{"username":"demo","password":"password-managed-1"}`)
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
}
