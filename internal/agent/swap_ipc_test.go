//go:build darwin || linux

package agent_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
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

func TestLocalIPCRequestSwapManagedPool(t *testing.T) {
	var banned atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			if banned.Load() {
				w.WriteHeader(402)
				fmt.Fprint(w, `{"detail":{"code":"deactivated_workspace"}}`)
				return
			}
			fmt.Fprint(w, `{"plan_type":"plus","rate_limit":{"allowed":true}}`)
		case "/backend-api/codex/responses":
			fmt.Fprint(w, "data: {\"type\":\"response.created\"}\n\n")
		default:
			w.WriteHeader(404)
		}
	}))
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
		Name: "Managed", Username: "managed", Password: "password-managed-1", MaxDevices: 2, PoolIDs: []string{pool},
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
	ipcSrv.LegacyV1 = true // This fixture exercises the legacy auto-dispatch protocol.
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
	devID := snap.Config.DeviceID
	waitUntil(t, 5*time.Second, "managed snapshot", func() bool {
		ok, raw, _ := cl.call(t, "pull_now", nil)
		_ = json.Unmarshal(raw, &snap)
		return ok && snap.TenantAccessMode == store.AccessPoolManaged && snap.CanRequestSwap && !snap.PendingSwap
	})

	// Healthy account under an auto policy -> pending review.
	ok, raw, errMsg = cl.call(t, "request_swap", map[string]any{"reason": "响应慢"})
	if !ok {
		t.Fatalf("request_swap: %s", errMsg)
	}
	var res agent.SwapIPCResult
	_ = json.Unmarshal(raw, &res)
	if res.Status != store.SwapPending || res.AutoSwapped || !res.Snapshot.PendingSwap || res.Message != "已提交换号申请，等待管理员审批" {
		t.Fatalf("pending swap result: %+v", res)
	}
	if countLogs(res.Snapshot, "等待管理员审批") == 0 {
		t.Fatal("missing pending log entry")
	}
	if strings.Contains(string(raw), "rt-") || strings.Contains(string(raw), "at-a") {
		t.Fatalf("token leaked through IPC: %s", raw)
	}
	pending, _ := st.FindPendingSwapRequest(tenantID)
	if pending == nil || pending.TriggerSource != store.SwapSourceClient || pending.DeviceID != devID {
		t.Fatalf("pending record: %+v", pending)
	}
	if err := coord.RejectSwap(pending.ID, "", "platform"); err != nil {
		t.Fatal(err)
	}

	// Banned account -> automatic swap.
	ta, _ := st.GetTenantAccess(tenantID)
	before := ta.CurrentAccountID
	banned.Store(true)
	ok, raw, errMsg = cl.call(t, "request_swap", map[string]any{})
	if !ok {
		t.Fatalf("request_swap auto: %s", errMsg)
	}
	_ = json.Unmarshal(raw, &res)
	ta, _ = st.GetTenantAccess(tenantID)
	if !res.AutoSwapped || res.Status != store.SwapAutoApproved || ta.CurrentAccountID == before || !strings.HasPrefix(res.Message, "已自动换号") {
		t.Fatalf("auto swap result: %+v current=%s", res, ta.CurrentAccountID)
	}
	if res.Snapshot.PendingSwap {
		t.Fatal("no request should be pending after an automatic swap")
	}
}
