//go:build darwin || linux

package agent_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

func TestLocalIPCManagedPoolWaitsForSelection(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "swap.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	oa := oauth.NewClient()
	oa.AuthBaseURL, oa.ChatGPTBaseURL = upstream.URL, upstream.URL
	defer oa.CloseIdleConnections()
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	srv := server.New(st, oa, coord, h, server.Config{AdminKey: "admin-key-swap-1234567890123456789"})
	mainTS := httptest.NewTLSServer(srv.Handler())
	defer mainTS.Close()
	caPath := writeCertPEM(t, mainTS)

	var accounts []string
	for _, l := range []string{"a", "b"} {
		id, _, _, err := st.UpsertAccount(store.AccountUpsertInput{
			Label: "acc-" + l, ChatGPTAccountID: "cg-" + l, ChatGPTUserID: "u-" + l, PlanType: "plus",
			ATExpiresAt: time.Now().Add(6 * time.Hour).Unix(),
			Bundle:      vault.TokenBundle{AccessToken: "at-" + l, RefreshToken: "rt-" + l, ChatGPTAccountID: "cg-" + l},
		})
		if err != nil {
			t.Fatal(err)
		}
		accounts = append(accounts, id)
	}
	pool, _ := st.CreatePool("managed", "", accounts, "platform")
	tenantID, err := st.CreateTenant(store.TenantInput{
		Name: "Managed", Username: "managed", Password: "password-managed-1", MaxDevices: 2, Pools: []store.TenantPoolInput{{PoolID: pool}},
		Mode: &store.TenantModeConfig{AccessMode: store.AccessPoolManaged, SwapPolicy: store.SwapPolicyAuto, SwapDailyLimit: 3,
			SwapAutoTriggers: []string{store.HealthBanned, store.HealthAuthInvalid}},
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("OLIVER_ACCTS_SERVER_URL", mainTS.URL)
	t.Setenv("OLIVER_ACCTS_CA", caPath)
	baseDir, err := os.MkdirTemp("/tmp", "accts-swap-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(baseDir) })
	stateDir := filepath.Join(baseDir, "st")
	codexHome := filepath.Join(baseDir, "cx")
	_ = os.MkdirAll(codexHome, 0700)
	sockPath := filepath.Join(stateDir, "agent.sock")
	ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipcSrv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	cl := dialIPC(t, sockPath)

	ok, raw, errMsg := cl.call(t, "login", map[string]any{"username": "managed", "password": "password-managed-1"})
	if !ok {
		t.Fatalf("login: %s", errMsg)
	}
	var snap agent.LocalSnapshot
	_ = json.Unmarshal(raw, &snap)
	if !snap.Enrolled || snap.Config.DeviceID == "" {
		t.Fatal("missing device after login")
	}
	ok, raw, errMsg = cl.call(t, "pull_now", nil)
	if !ok {
		t.Fatal(errMsg)
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.TenantAccessMode != store.AccessPoolManaged || snap.CanRequestSwap || snap.PendingSwap || snap.Grant.GrantID != "" {
		t.Fatal("managed login should wait for selection before offering a swap")
	}
	if strings.Contains(string(raw), "rt-") || strings.Contains(string(raw), "at-a") {
		t.Fatal("token leaked through IPC")
	}
	if pending, err := st.FindPendingSwapRequest(tenantID); err != nil || pending != nil {
		t.Fatal("unexpected swap request", err)
	}
}
