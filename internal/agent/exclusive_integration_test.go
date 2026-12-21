package agent_test

import (
	"context"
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

func TestExclusiveLifecycleGateway(t *testing.T) {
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
	defer db.Close()
	var offset atomic.Int64
	db.SetClock(func() time.Time { return time.Now().Add(time.Duration(offset.Load())) })
	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	h := hub.New()
	sched := scheduler.New(db, oa, h, scheduler.DefaultConfig())
	srv := server.New(db, oa, sched, h, server.Config{AdminKey: "admin-fixture-12345678901234567"})
	ts := httptest.NewTLSServer(srv.Handler())
	defer ts.Close()
	defer srv.Shutdown()
	u, err := db.CreateTenant(store.TenantInput{Name: "demo", Username: "demo", Password: "password-managed-1", MaxDevices: 2, UserKind: "exclusive"}, "platform")
	check(err)
	add := func(name string, days int64) string {
		email := name + "@example.test"
		id, err := db.CreateExclusive(store.ExclusiveInput{Email: email, Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", ValidDays: days}, "platform")
		check(err)
		check(db.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: email, PlanType: "pro", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: time.Now().Add(72 * time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "at-" + name, RefreshToken: "secret-" + name, ChatGPTAccountID: id}, SourceKind: "login", Actor: "platform"}))
		a, err := db.Exclusive(id)
		check(err)
		_, err = db.SaveExclusiveQuota(a, "pro", store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 604800}, "", false)
		check(err)
		a, err = db.Exclusive(id)
		check(err)
		check(db.AssignExclusive(id, u, a.SampleID, "platform"))
		return id
	}
	a, b := add("first", 1), add("second", 2)
	t.Setenv("OLIVER_ACCTS_SERVER_URL", ts.URL)
	t.Setenv("OLIVER_ACCTS_CA", writeCertPEM(t, ts))
	home, dir := t.TempDir(), t.TempDir()
	path := filepath.Join(home, "auth.json")
	personal := `{"auth_mode":"chatgpt","tokens":{"access_token":"personal-at","refresh_token":"personal-rt","account_id":"personal"}}`
	check(os.WriteFile(path, []byte(personal), 0600))
	core, err := agent.NewCore(dir, "", []string{home})
	check(err)
	app := &simulatedApp{}
	core.DesktopRunning = app.running.Load
	core.Desktop = agent.NewDesktopManager(app)
	core.HostMode = "background"
	go func() { _ = core.Run(t.Context()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	check(core.WaitReady(ctx))
	defer core.ShutdownLocal(t.Context())
	call := func(method, body string) {
		t.Helper()
		_, err := core.Call(ctx, method, json.RawMessage(body))
		check(err)
	}
	wait := func(account, content string) {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for {
			s := core.Snapshot()
			data, _ := os.ReadFile(path)
			if strings.Contains(string(data), "secret-") {
				t.Fatal("real refresh token delivered")
			}
			if account == "" {
				if string(data) == personal && s.View.InstalledEmail == "" {
					return
				}
			} else if s.Grant.AccountID == account && s.View.InstalledEmail == content+"@example.test" && s.View.ExclusiveCurrentID == account && strings.Contains(string(data), "at-"+content) {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("missing %s state=%s phase=%s error=%s", content, s.ConnectionState, s.Lifecycle.DesktopPhase, s.LastError)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	call("login", `{"username":"demo","password":"password-managed-1"}`)
	wait(a, "first")
	call("set_exclusive_auto_switch", `{"enabled":true}`)
	if !core.Snapshot().View.ExclusiveAutoSwitch {
		t.Fatal("missing auto switch")
	}
	call("set_exclusive_current", `{"id":"`+b+`"}`)
	wait(b, "second")
	offset.Store(int64(3 * 24 * time.Hour))
	check(sched.ExpireGrants())
	wait("", "personal")
}
