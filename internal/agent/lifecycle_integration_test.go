package agent_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestLifecycleGatewayInteractiveRestartStop(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	v, _ := vault.New(key)
	db, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	h := hub.New()
	sched := scheduler.New(db, oa, h, scheduler.DefaultConfig())
	srv := server.New(db, oa, sched, h, server.Config{AdminKey: "admin-fixture-12345678901234567"})
	ts := httptest.NewTLSServer(srv.Handler())
	defer ts.Close()
	defer srv.Shutdown()
	aid, _, _, err := db.UpsertAccount(store.AccountUpsertInput{Label: "fixture", ChatGPTAccountID: "cg", ChatGPTUserID: "user", ATExpiresAt: time.Now().Add(time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "fixture-at", RefreshToken: "fixture-rt", ChatGPTAccountID: "cg"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.CreateTenant(store.TenantInput{Name: "Fixture", Username: "manual", Password: "password-managed-1", MaxDevices: 2, Mode: &store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: aid}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OLIVER_ACCTS_SERVER_URL", ts.URL)
	t.Setenv("OLIVER_ACCTS_CA", writeCertPEM(t, ts))
	home, dir := t.TempDir(), t.TempDir()
	auth := filepath.Join(home, "auth.json")
	var core *agent.Core
	start := func() {
		core, err = agent.NewCore(dir, "", []string{home})
		if err != nil {
			t.Fatal(err)
		}
		core.DesktopRunning = func() bool { return false }
		core.HostMode = "background"
		go func(c *agent.Core) { _ = c.Run(t.Context()) }(core)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := core.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
	}
	call := func(method, body string) any {
		t.Helper()
		value, err := core.Call(t.Context(), method, json.RawMessage(body))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	start()
	defer func() { _ = core.ShutdownLocal(t.Context()) }()
	s := call("login", `{"username":"manual","password":"password-managed-1"}`).(agent.LocalSnapshot)
	id := s.Config.DeviceID
	if g, err := db.GetActiveGrantForDevice(id); err != nil || g != nil || h.IsOnline(id) {
		t.Fatal("login allocated without user action")
	}
	call("set_hosting_intent", `{"intent":"auto"}`)
	if _, err := os.Stat(auth); !os.IsNotExist(err) {
		t.Fatal("intent alone wrote a login")
	}
	call("connect", "")
	wait := func() {
		limit := time.Now().Add(5 * time.Second)
		for !time.Now().After(limit) {
			s = core.Snapshot()
			if h.IsOnline(id) && s.ActiveAccount.Source == "cloud" {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("not activated: %s, %s", s.ConnectionState, s.LastError)
	}
	wait()
	grant := s.Grant.GrantID
	if err := core.ShutdownLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(auth); !os.IsNotExist(err) {
		t.Fatal("shutdown retained share")
	}
	start()
	wait()
	if s.Grant.GrantID != grant {
		t.Fatal("restart adopted another grant")
	}
	stop := call("stop_hosting", `{"opId":"stop1"}`).(agent.StopResult)
	if !stop.LocalCleaned || !stop.CloudReturned || stop.PendingReturn != nil || h.IsOnline(id) {
		t.Fatal("incomplete stop")
	}
	if _, err := os.Stat(auth); !os.IsNotExist(err) {
		t.Fatal("stop retained share")
	}
	replay := call("stop_hosting", `{"opId":"stop1"}`).(agent.StopResult)
	if replay.Snapshot.Lifecycle.Epoch != stop.Snapshot.Lifecycle.Epoch {
		t.Fatal("duplicate stop changed epoch")
	}
}
