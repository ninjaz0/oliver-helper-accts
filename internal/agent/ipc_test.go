//go:build darwin || linux

package agent_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

type ipcTestClient struct {
	conn    net.Conn
	scanner *bufio.Scanner
	enc     *json.Encoder
	seq     int
}

func dialIPC(t *testing.T, sock string) *ipcTestClient {
	t.Helper()
	var conn net.Conn
	var err error
	dl := time.Now().Add(4 * time.Second)
	for time.Now().Before(dl) {
		conn, err = net.DialTimeout("unix", sock, 200*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("failed to dial IPC socket %s: %v", sock, err)
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
	t.Cleanup(func() { conn.Close() })
	return &ipcTestClient{conn: conn, scanner: sc, enc: json.NewEncoder(conn)}
}

func (c *ipcTestClient) call(t *testing.T, method string, params any) (bool, json.RawMessage, string) {
	t.Helper()
	c.seq++
	id := fmt.Sprintf("req-%d", c.seq)
	if err := c.enc.Encode(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		t.Fatalf("ipc encode %s: %v", method, err)
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	for c.scanner.Scan() {
		var frame struct {
			ID    string          `json:"id"`
			OK    bool            `json:"ok"`
			Data  json.RawMessage `json:"data"`
			Error string          `json:"error"`
			Event string          `json:"event"`
		}
		if err := json.Unmarshal(c.scanner.Bytes(), &frame); err != nil {
			t.Fatalf("ipc decode: %v", err)
		}
		if frame.ID == id {
			return frame.OK, frame.Data, frame.Error
		}
	}
	t.Fatalf("ipc connection closed waiting for %s: %v", method, c.scanner.Err())
	return false, nil, ""
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	dl := time.Now().Add(timeout)
	for time.Now().Before(dl) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestLocalIPCServerEndToEndAndZeroTokenLeakage(t *testing.T) {
	now := time.Now().UTC()
	var seq atomic.Int32
	secretRT := "rt_ultra_secret_never_leak_to_ui_999"
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := seq.Add(1)
		tok := makeFullJWT("ipc@example.com", "cg-ipc", "usr-ipc", now.Add(6*time.Hour).Unix())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  tok,
			"refresh_token": fmt.Sprintf("%s_%d", secretRT, n),
			"id_token":      tok,
			"expires_in":    21600,
		})
	}))
	defer fakeOAuth.Close()

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "ipc.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	oa.AuthBaseURL = fakeOAuth.URL
	oa.ChatGPTBaseURL = fakeOAuth.URL
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	srv := server.New(st, oa, coord, h, server.Config{AdminKey: "admin-key-ipc-12345678901234567890"})

	agentTS := httptest.NewUnstartedServer(srv.AgentHandler())
	agentTS.TLS = server.AgentTLSConfig()
	agentTS.StartTLS()
	defer agentTS.Close()

	caPath := writeCertPEM(t, agentTS)

	tenID, _ := st.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "IPC租户", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 2}, "platform")
	seedTok := makeFullJWT("ipc@example.com", "cg-ipc", "usr-ipc", now.Add(4*time.Hour).Unix())
	accID, _, _, _ := st.UpsertAccount(store.AccountUpsertInput{
		Label: "IPC测试号", Email: "ipc@example.com", ChatGPTAccountID: "cg-ipc", ChatGPTUserID: "usr-ipc", PlanType: "plus",
		DispatchMode: store.GrantLease,
		ATExpiresAt:  now.Add(4 * time.Hour).Unix(),
		Bundle:       vault.TokenBundle{AccessToken: seedTok, RefreshToken: secretRT, IDToken: seedTok, ChatGPTAccountID: "cg-ipc"},
		Actor:        "platform",
	})
	code, _, _ := st.CreateEnrollmentCode(tenID, "", "platform")

	// Keep socket path short (macOS sun_path max 104 bytes).
	baseDir, err := os.MkdirTemp("/tmp", "accts-ipc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(baseDir) })

	stateDir := filepath.Join(baseDir, "st")
	codexHome := filepath.Join(baseDir, "cx")
	if err := os.MkdirAll(codexHome, 0700); err != nil {
		t.Fatal(err)
	}
	personalAuth := `{"auth_mode":"chatgpt","tokens":{"access_token":"personal_at_001","refresh_token":"personal_rt_001","account_id":"cg-personal"}}`
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(personalAuth), 0600); err != nil {
		t.Fatal(err)
	}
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

	// 1. Verify 0600 socket permissions.
	info, err := os.Stat(sockPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("expected 0600 socket perms, got err=%v perm=%04o", err, info.Mode().Perm())
	}

	// 2. Reject plaintext http:// during enroll.
	ok, _, errMsg := cl.call(t, "enroll", map[string]any{
		"serverUrl": "http://example.com:8788",
		"name":      "BadURL",
		"code":      code,
	})
	if ok || errMsg == "" {
		t.Fatalf("expected enroll to reject plaintext http://, got ok=%v err=%q", ok, errMsg)
	}

	// 3. Real mTLS enroll over IPC.
	ok, data, errMsg := cl.call(t, "enroll", map[string]any{
		"serverUrl": agentTS.URL,
		"caPath":    caPath,
		"name":      "IPC-MacBook",
		"code":      code,
	})
	if !ok {
		t.Fatalf("enroll failed: %s", errMsg)
	}
	var snap agent.LocalSnapshot
	if err := json.Unmarshal(data, &snap); err != nil || !snap.Enrolled || snap.Config.DeviceID == "" {
		t.Fatalf("unexpected enroll snapshot: %+v err=%v", snap, err)
	}
	devID := snap.Config.DeviceID

	// Wait for daemon online over mTLS WS.
	dl := time.Now().Add(5 * time.Second)
	for time.Now().Before(dl) && !h.IsOnline(devID) {
		time.Sleep(25 * time.Millisecond)
	}
	if !h.IsOnline(devID) {
		t.Fatal("device did not come online after IPC enroll")
	}

	// 4. Issue Mode B lease, verify snapshot & diagnostics NEVER leak any raw token or RT hash!
	_, _, _, err = coord.IssueGrant(context.Background(), accID, devID, store.GrantLease, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "Mode B lease active in snapshot", func() bool {
		ok, raw, _ := cl.call(t, "get_snapshot", nil)
		if !ok {
			return false
		}
		var s agent.LocalSnapshot
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("unmarshal snapshot: %v", err)
		}
		if s.Grant.Mode == store.GrantLease && s.Grant.GrantID != "" {
			if strings.Contains(string(raw), secretRT) || strings.Contains(string(raw), "personal_rt_001") || strings.Contains(string(raw), "PRIVATE KEY") || strings.Contains(string(raw), "lastRtHash") {
				t.Fatalf("CRITICAL: IPC snapshot leaked sensitive credential or hash: %s", string(raw))
			}
			return true
		}
		return false
	})

	// reset_identity / logout MUST be blocked while a Mode B lease is active (P0-1 / Opus P1-3).
	if ok, _, _ := cl.call(t, "reset_identity", nil); ok {
		t.Fatal("CRITICAL: reset_identity must fail while Mode B lease is active")
	}

	ok, diagRaw, errMsg := cl.call(t, "export_diagnostics", nil)
	if !ok {
		t.Fatalf("export_diagnostics failed: %s", errMsg)
	}
	if strings.Contains(string(diagRaw), secretRT) || strings.Contains(string(diagRaw), "PRIVATE KEY") || strings.Contains(string(diagRaw), "lastRtHash") {
		t.Fatalf("CRITICAL: export_diagnostics leaked sensitive credential or hash: %s", string(diagRaw))
	}

	// 5. Two-phase voluntary return via IPC -> restores personal auth.json byte-for-byte & server returns IDLE!
	ok, _, errMsg = cl.call(t, "voluntary_return", nil)
	if !ok {
		t.Fatalf("voluntary_return failed: %s", errMsg)
	}
	gotAuth, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if err != nil || string(gotAuth) != personalAuth {
		t.Fatalf("personal auth.json not restored after IPC voluntary_return: %q err=%v", string(gotAuth), err)
	}
	accAfter, _, _ := st.GetAccountTokens(accID)
	if accAfter.Mode != store.ModeIdle || accAfter.RefreshOwner != store.RefreshOwnerServer {
		t.Fatalf("expected account IDLE/server after IPC return, got %+v", accAfter)
	}

	// 6. Renew cert via IPC -> fingerprint changes and daemon reconnects with new cert!
	oldFP := snap.Identity.Fingerprint
	ok, renewRaw, errMsg := cl.call(t, "renew_cert", nil)
	if !ok {
		t.Fatalf("renew_cert failed: %s", errMsg)
	}
	var renewResp struct {
		Fingerprint string `json:"fingerprint"`
	}
	_ = json.Unmarshal(renewRaw, &renewResp)
	if renewResp.Fingerprint == "" || renewResp.Fingerprint == oldFP {
		t.Fatalf("expected new fingerprint after renew_cert, got %q (old %q)", renewResp.Fingerprint, oldFP)
	}

	// 7. Restore without active managed grant is a safe no-op preserving personal auth.json.
	ok, restoreRaw, errMsg := cl.call(t, "restore_personal", nil)
	if !ok {
		t.Fatalf("restore_personal failed: %s", errMsg)
	}
	var restoreResp struct {
		Restored bool `json:"restored"`
	}
	_ = json.Unmarshal(restoreRaw, &restoreResp)
	if restoreResp.Restored {
		t.Fatal("expected restored=false when no managed marker exists")
	}
	gotAuth2, _ := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if string(gotAuth2) != personalAuth {
		t.Fatalf("personal auth.json modified on markerless restore: %q", string(gotAuth2))
	}

	// 8. Reset identity archives device.pem and transitions to unenrolled.
	ok, resetRaw, errMsg := cl.call(t, "reset_identity", nil)
	if !ok {
		t.Fatalf("reset_identity failed: %s", errMsg)
	}
	var resetSnap agent.LocalSnapshot
	_ = json.Unmarshal(resetRaw, &resetSnap)
	if resetSnap.Enrolled || resetSnap.ConnectionState != "unenrolled" {
		t.Fatalf("expected unenrolled after reset_identity, got %+v", resetSnap)
	}
}

func TestLocalIPCUnifiedMultiAccountSwitching(t *testing.T) {
	now := time.Now().UTC()
	var seq atomic.Int32
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := seq.Add(1)
		tok := makeFullJWT("lease@example.com", "cg-lease", "usr-lease", now.Add(6*time.Hour).Unix())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  tok,
			"refresh_token": fmt.Sprintf("rt_cloud_lease_rot_%d", n),
			"id_token":      tok,
			"expires_in":    21600,
		})
	}))
	defer fakeOAuth.Close()

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "multi.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	oa.AuthBaseURL = fakeOAuth.URL
	oa.ChatGPTBaseURL = fakeOAuth.URL
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	srv := server.New(st, oa, coord, h, server.Config{AdminKey: "admin-key-multi-12345678901234567890"})

	agentTS := httptest.NewUnstartedServer(srv.AgentHandler())
	agentTS.TLS = server.AgentTLSConfig()
	agentTS.StartTLS()
	defer agentTS.Close()
	caPath := writeCertPEM(t, agentTS)

	tenID, _ := st.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "多号租户", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 2}, "platform")
	tokA := makeFullJWT("cloud-a@example.com", "cg-cloud-a", "usr-cloud-a", now.Add(4*time.Hour).Unix())
	accA, _, _, _ := st.UpsertAccount(store.AccountUpsertInput{
		Label: "云端A", Email: "cloud-a@example.com", ChatGPTAccountID: "cg-cloud-a", ChatGPTUserID: "usr-cloud-a", PlanType: "plus",
		ATExpiresAt: now.Add(4 * time.Hour).Unix(),
		Bundle:      vault.TokenBundle{AccessToken: tokA, RefreshToken: "rt_cloud_a_secret", IDToken: tokA, ChatGPTAccountID: "cg-cloud-a"},
		Actor:       "platform",
	})
	tokB := makeFullJWT("cloud-b@example.com", "cg-cloud-b", "usr-cloud-b", now.Add(4*time.Hour).Unix())
	accB, _, _, _ := st.UpsertAccount(store.AccountUpsertInput{
		Label: "云端B", Email: "cloud-b@example.com", ChatGPTAccountID: "cg-cloud-b", ChatGPTUserID: "usr-cloud-b", PlanType: "team",
		ATExpiresAt: now.Add(4 * time.Hour).Unix(),
		Bundle:      vault.TokenBundle{AccessToken: tokB, RefreshToken: "rt_cloud_b_secret", IDToken: tokB, ChatGPTAccountID: "cg-cloud-b"},
		Actor:       "platform",
	})
	tokL := makeFullJWT("lease@example.com", "cg-lease", "usr-lease", now.Add(4*time.Hour).Unix())
	accL, _, _, _ := st.UpsertAccount(store.AccountUpsertInput{
		Label: "独占C", Email: "lease@example.com", ChatGPTAccountID: "cg-lease", ChatGPTUserID: "usr-lease", PlanType: "pro",
		DispatchMode: store.GrantLease,
		ATExpiresAt:  now.Add(4 * time.Hour).Unix(),
		Bundle:       vault.TokenBundle{AccessToken: tokL, RefreshToken: "rt_cloud_lease_seed", IDToken: tokL, ChatGPTAccountID: "cg-lease"},
		Actor:        "platform",
	})
	code, _, _ := st.CreateEnrollmentCode(tenID, "", "platform")

	baseDir, err := os.MkdirTemp("/tmp", "accts-multi-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(baseDir) })
	stateDir := filepath.Join(baseDir, "st")
	codexHome := filepath.Join(baseDir, "cx")
	if err := os.MkdirAll(codexHome, 0700); err != nil {
		t.Fatal(err)
	}

	// Pre-populate personal workspace 1 (Plus) before enrolling.
	personalPlusJWT := makeFullJWT("me@example.com", "ws-plus", "usr-me", now.Add(4*time.Hour).Unix())
	personalPlusAuth := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"id_token":%q,"access_token":%q,"refresh_token":"personal_rt_plus_v1","account_id":"ws-plus"}}`, personalPlusJWT, personalPlusJWT)
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(personalPlusAuth), 0600); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(stateDir, "agent.sock")
	ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
	if err != nil {
		t.Fatal(err)
	}
	ipcSrv.LegacyV1 = true // This fixture exercises the legacy auto-dispatch protocol.
	ipcSrv.PersonalWatchInterval = 25 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipcSrv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	cl := dialIPC(t, sockPath)

	// Enroll device.
	ok, data, errMsg := cl.call(t, "enroll", map[string]any{
		"serverUrl": agentTS.URL, "caPath": caPath, "name": "Multi-Mac", "code": code,
	})
	if !ok {
		t.Fatalf("enroll failed: %s", errMsg)
	}
	var snap agent.LocalSnapshot
	_ = json.Unmarshal(data, &snap)
	devID := snap.Config.DeviceID
	dl := time.Now().Add(5 * time.Second)
	for time.Now().Before(dl) && !h.IsOnline(devID) {
		time.Sleep(25 * time.Millisecond)
	}

	// Assign TWO cloud Mode A shares (gA active, gB standby).
	gA, _, _, err := coord.IssueGrant(context.Background(), accA, devID, store.GrantShare, "", 60, "platform")
	if err != nil || gA.Status != store.GrantStatusActive {
		t.Fatalf("issue gA: %+v %v", gA, err)
	}
	gB, _, _, err := coord.IssueGrant(context.Background(), accB, devID, store.GrantShare, "", 60, "platform")
	if err != nil || gB.Status != store.GrantStatusStandby {
		t.Fatalf("issue gB: %+v %v", gB, err)
	}

	// Wait for gA active and both cloud grants + personal slot visible.
	waitUntil(t, 5*time.Second, "gA active with 2 cloud grants and 1 personal slot", func() bool {
		ok, raw, _ := cl.call(t, "get_snapshot", nil)
		if !ok {
			return false
		}
		var s agent.LocalSnapshot
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("unmarshal snapshot: %v", err)
		}
		return s.Grant.GrantID == gA.ID && len(s.CloudGrants) == 2 && len(s.PersonalAccounts) == 1
	})

	// 1. Switch Cloud A -> Cloud B instantaneously!
	ok, raw, errMsg := cl.call(t, "switch_account", map[string]any{"source": "cloud", "id": gB.ID})
	if !ok {
		t.Fatalf("switch to gB failed: %s", errMsg)
	}
	var sB agent.LocalSnapshot
	_ = json.Unmarshal(raw, &sB)
	if sB.ActiveAccount.Source != "cloud" || sB.ActiveAccount.ID != gB.ID {
		t.Fatalf("expected cloud gB active, got %+v", sB.ActiveAccount)
	}
	authDisk, _ := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if !strings.Contains(string(authDisk), "cg-cloud-b") {
		t.Fatalf("expected cg-cloud-b on disk, got %s", string(authDisk))
	}

	// 2. Switch Cloud B -> Personal Plus slot (pauses Cloud B to standby cleanly).
	plusSlotID := "usr-me|account:ws-plus"
	ok, raw, errMsg = cl.call(t, "switch_account", map[string]any{"source": "personal", "id": plusSlotID})
	if !ok {
		t.Fatalf("switch to personal plus failed: %s", errMsg)
	}
	var sP1 agent.LocalSnapshot
	_ = json.Unmarshal(raw, &sP1)
	if sP1.ActiveAccount.Source != "personal" || sP1.ActiveAccount.ID != plusSlotID {
		t.Fatalf("expected personal plus active, got %+v", sP1.ActiveAccount)
	}
	// Simulate Codex rotating personal Plus RT on disk!
	personalPlusRotated := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"id_token":%q,"access_token":%q,"refresh_token":"personal_rt_plus_v2_rotated","account_id":"ws-plus"}}`, personalPlusJWT, personalPlusJWT)
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(personalPlusRotated), 0600); err != nil {
		t.Fatal(err)
	}
	// The watcher automatically saves the rotated personal Plus RT.
	stashPath := filepath.Join(stateDir, "personal-stash.json")
	waitUntil(t, 4*time.Second, "rotated plus RT auto-saved", func() bool {
		raw, err := os.ReadFile(stashPath)
		return err == nil && strings.Contains(string(raw), "personal_rt_plus_v2_rotated")
	})

	// User logs into SECOND workspace under the SAME email/user (ws-team) -> composite key keeps both distinct!
	personalTeamJWT := makeFullJWT("me@example.com", "ws-team", "usr-me", now.Add(4*time.Hour).Unix())
	personalTeamAuth := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"id_token":%q,"access_token":%q,"refresh_token":"personal_rt_team_v1","account_id":"ws-team"}}`, personalTeamJWT, personalTeamJWT)
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(personalTeamAuth), 0600); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 4*time.Second, "team workspace auto-detected", func() bool {
		raw, err := os.ReadFile(stashPath)
		return err == nil && strings.Contains(string(raw), "personal_rt_team_v1")
	})

	// Switch back from Personal Team -> Personal Plus: verifies rotated v2 RT was preserved & both workspaces coexist!
	ok, raw, errMsg = cl.call(t, "switch_account", map[string]any{"source": "personal", "id": plusSlotID})
	if !ok {
		t.Fatalf("switch team->plus failed: %s", errMsg)
	}
	var sP2 agent.LocalSnapshot
	_ = json.Unmarshal(raw, &sP2)
	if len(sP2.PersonalAccounts) != 2 {
		t.Fatalf("expected 2 distinct workspaces for same email/user, got %+v", sP2.PersonalAccounts)
	}
	authDisk, _ = os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if !strings.Contains(string(authDisk), "personal_rt_plus_v2_rotated") {
		t.Fatalf("rotated personal RT lost on workspace switch: %s", string(authDisk))
	}

	// 3. Issue Mode B Lease (accL), let Codex rotate its RT, then switch_account to Cloud A -> MUST execute two-phase return first!
	gL, _, _, err := coord.IssueGrant(context.Background(), accL, devID, store.GrantLease, "", 60, "platform")
	if err != nil {
		t.Fatalf("issue lease failed: %v", err)
	}
	waitUntil(t, 5*time.Second, "Mode B lease active on disk", func() bool {
		ok, raw, _ := cl.call(t, "get_snapshot", nil)
		if !ok {
			return false
		}
		var s agent.LocalSnapshot
		_ = json.Unmarshal(raw, &s)
		return s.Grant.GrantID == gL.ID && s.Grant.Mode == store.GrantLease
	})
	// Simulate Codex rotating Mode B lease RT locally before user switches away!
	leaseRotAuth := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"id_token":%q,"access_token":%q,"refresh_token":"rt_lease_codex_final_999","account_id":"cg-lease"}}`, tokL, tokL)
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(leaseRotAuth), 0600); err != nil {
		t.Fatal(err)
	}

	// Pre-validation check: switching to a non-existent personal slot MUST fail WITHOUT returning the active Mode B lease!
	if ok, _, _ := cl.call(t, "switch_account", map[string]any{"source": "personal", "id": "does-not-exist"}); ok {
		t.Fatal("expected invalid personal target rejected")
	}
	if accStill, _ := st.GetAccount(accL); accStill.Mode != store.ModeLeased {
		t.Fatalf("CRITICAL: Mode B lease was returned despite invalid switch target: %s", accStill.Mode)
	}

	ok, raw, errMsg = cl.call(t, "switch_account", map[string]any{"source": "cloud", "id": gA.ID})
	if !ok {
		t.Fatalf("switch from Mode B lease -> Cloud A failed: %s", errMsg)
	}
	// Verify zero leakage in IPC payload!
	for _, secret := range []string{"personal_rt_plus", "personal_rt_team", "rt_cloud_a_secret", "rt_cloud_b_secret", "rt_lease_codex_final_999", "lastRtHash"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("CRITICAL: IPC leaked secret %q in snapshot: %s", secret, string(raw))
		}
	}
	// Verify Mode B lease returned safely to IDLE/server WITH the rotated final RT preserved!
	accLAfter, bundleLAfter, err := st.GetAccountTokens(accL)
	if err != nil || accLAfter.Mode != store.ModeIdle || accLAfter.RefreshOwner != store.RefreshOwnerServer || bundleLAfter.RefreshToken != "rt_lease_codex_final_999" {
		t.Fatalf("Mode B lease did not return safely before switch: acc=%+v rt=%q err=%v", accLAfter, bundleLAfter.RefreshToken, err)
	}
	// Verify stale pre-rotation backup P1 (personal_rt_plus_v1) did NOT replace rotated v2 after re-takeover + restore!
	ok, _, errMsg = cl.call(t, "restore_personal", nil)
	if !ok {
		t.Fatalf("restore_personal failed: %s", errMsg)
	}
	authDisk, _ = os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if !strings.Contains(string(authDisk), "personal_rt_plus_v2_rotated") {
		t.Fatalf("CRITICAL: stale legacy backup overwrote rotated personal RT v2: %s", string(authDisk))
	}

	// 4. Removing the currently active personal slot MUST fail; removing inactive slot succeeds and stays deleted!
	if ok, _, _ := cl.call(t, "remove_personal_slot", map[string]any{"id": plusSlotID}); ok {
		t.Fatal("expected removing active personal slot to be blocked")
	}
	teamSlotID := "usr-me|account:ws-team"
	ok, raw, errMsg = cl.call(t, "remove_personal_slot", map[string]any{"id": teamSlotID})
	if !ok {
		t.Fatalf("remove inactive personal slot failed: %s", errMsg)
	}
	var sAfterRm agent.LocalSnapshot
	_ = json.Unmarshal(raw, &sAfterRm)
	if len(sAfterRm.PersonalAccounts) != 1 {
		t.Fatalf("expected 1 personal slot remaining, got %+v", sAfterRm.PersonalAccounts)
	}
	// Verify removed slot does not resurrect on subsequent get_snapshot.
	ok, raw, _ = cl.call(t, "get_snapshot", nil)
	_ = json.Unmarshal(raw, &sAfterRm)
	if !ok || len(sAfterRm.PersonalAccounts) != 1 {
		t.Fatalf("removed personal slot resurrected: %+v", sAfterRm.PersonalAccounts)
	}
}

func TestLocalIPCPasswordLoginAndLogout(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "pw.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	srv := server.New(st, oa, coord, h, server.Config{AdminKey: "admin-key-pw-12345678901234567890"})

	mainTS := httptest.NewTLSServer(srv.Handler())
	defer mainTS.Close()
	caPath := writeCertPEM(t, mainTS)

	_, err = st.CreateTenant(store.TenantInput{
		Name: "NevasTest", Username: "oliver", Password: "password-nevas-123",
		MaxDevices: 1, MaxSharedGrants: 3, MaxLeases: 1,
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("OLIVER_ACCTS_SERVER_URL", mainTS.URL)
	t.Setenv("OLIVER_ACCTS_CA", caPath)

	baseDir, err := os.MkdirTemp("/tmp", "accts-pw-*")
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

	// Login with username + password (no serverUrl, no cert picker, no code!).
	ok, raw, errMsg := cl.call(t, "login", map[string]any{"username": "oliver", "password": "password-nevas-123"})
	if !ok {
		t.Fatalf("password login failed: %s", errMsg)
	}
	if strings.Contains(string(raw), "accts_d_") {
		t.Fatalf("CRITICAL: device token leaked in IPC response: %s", string(raw))
	}
	var snap agent.LocalSnapshot
	_ = json.Unmarshal(raw, &snap)
	if !snap.Enrolled || snap.AuthMode != "password" || snap.Config.DeviceID == "" {
		t.Fatalf("unexpected login snapshot: %+v", snap)
	}
	waitUntil(t, 5*time.Second, "Bearer WS device online", func() bool {
		return h.IsOnline(snap.Config.DeviceID)
	})

	// Second IPC server on same stateDir MUST be blocked by cross-process flock (Opus P1-7).
	if _, err := agent.AcquireStateLock(stateDir); err == nil {
		t.Fatal("expected AcquireStateLock to reject concurrent process on same stateDir")
	}

	// Logout frees server quota and returns to unenrolled state cleanly.
	ok, raw, errMsg = cl.call(t, "logout", nil)
	if !ok {
		t.Fatalf("logout failed: %s", errMsg)
	}
	_ = json.Unmarshal(raw, &snap)
	if snap.Enrolled || snap.ConnectionState != "unenrolled" {
		t.Fatalf("expected unenrolled after logout, got %+v", snap)
	}
}

// pushIPCClient reads all frames on a goroutine so tests can assert on (and on the absence of) pushed snapshots.
type pushIPCClient struct {
	conn  net.Conn
	enc   *json.Encoder
	seq   int
	resps chan ipcFrame
	snaps chan ipcFrame
}

type ipcFrame struct {
	ID    string          `json:"id"`
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
	Event string          `json:"event"`
}

func dialPushIPC(t *testing.T, sock string) *pushIPCClient {
	t.Helper()
	base := dialIPC(t, sock)
	c := &pushIPCClient{conn: base.conn, enc: base.enc, resps: make(chan ipcFrame, 16), snaps: make(chan ipcFrame, 256)}
	go func() {
		for base.scanner.Scan() {
			var f ipcFrame
			if json.Unmarshal(base.scanner.Bytes(), &f) != nil {
				continue
			}
			f.Data = append(json.RawMessage(nil), f.Data...)
			switch {
			case f.ID != "":
				c.resps <- f
			case f.Event == "snapshot":
				c.snaps <- f
			}
		}
	}()
	return c
}

func (c *pushIPCClient) call(t *testing.T, method string, params any) (bool, json.RawMessage, string) {
	t.Helper()
	c.seq++
	id := fmt.Sprintf("push-req-%d", c.seq)
	if err := c.enc.Encode(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		t.Fatalf("ipc encode %s: %v", method, err)
	}
	for {
		select {
		case f := <-c.resps:
			if f.ID == id {
				return f.OK, f.Data, f.Error
			}
		case <-time.After(8 * time.Second):
			t.Fatalf("timed out waiting for %s", method)
		}
	}
}

// nextSnapshot waits for a pushed snapshot matching pred (skipping older ones) and returns it with its raw JSON.
func (c *pushIPCClient) nextSnapshot(t *testing.T, desc string, pred func(agent.LocalSnapshot) bool) (agent.LocalSnapshot, string) {
	t.Helper()
	timeout := time.After(4 * time.Second)
	for {
		select {
		case f := <-c.snaps:
			var s agent.LocalSnapshot
			if err := json.Unmarshal(f.Data, &s); err != nil {
				t.Fatalf("decode pushed snapshot: %v", err)
			}
			if pred(s) {
				return s, string(f.Data)
			}
		case <-timeout:
			t.Fatalf("timed out waiting for pushed snapshot: %s", desc)
		}
	}
}

func (c *pushIPCClient) drainSnapshots() {
	for {
		select {
		case <-c.snaps:
		default:
			return
		}
	}
}

func (c *pushIPCClient) expectNoSnapshot(t *testing.T, d time.Duration, desc string) {
	t.Helper()
	select {
	case f := <-c.snaps:
		t.Fatalf("unexpected snapshot broadcast (%s): %s", desc, string(f.Data))
	case <-time.After(d):
	}
}

func personalSlotByID(s agent.LocalSnapshot, id string) (agent.PersonalSlotMeta, bool) {
	for _, slot := range s.PersonalAccounts {
		if slot.ID == id {
			return slot, true
		}
	}
	return agent.PersonalSlotMeta{}, false
}

func countLogs(s agent.LocalSnapshot, needle string) int {
	n := 0
	for _, l := range s.Logs {
		if strings.Contains(l.Detail, needle) {
			n++
		}
	}
	return n
}

func TestLocalIPCAutomaticPersonalDetection(t *testing.T) {
	baseDir, err := os.MkdirTemp("/tmp", "accts-auto-*")
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(baseDir); err == nil {
		baseDir = resolved
	}
	t.Cleanup(func() { os.RemoveAll(baseDir) })
	stateDir := filepath.Join(baseDir, "st")
	codexHome := filepath.Join(baseDir, "cx")
	authPath := filepath.Join(codexHome, "auth.json")
	stashPath := filepath.Join(stateDir, "personal-stash.json")
	sockPath := filepath.Join(stateDir, "agent.sock")

	const meID, workID, oldID = "usr-me|account:ws-me", "usr-work|account:ws-work", "usr-old|account:ws-old"
	writeFile0600(t, authPath, personalAuthJSON("me@example.com", "ws-me", "usr-me", "personal_rt_me_v1"))
	// Legacy single-slot backup left over from an earlier takeover cycle.
	bakPath := legacyBakPath(stateDir, codexHome)
	writeFile0600(t, bakPath, personalAuthJSON("old@example.com", "ws-old", "usr-old", "personal_rt_old_v1"))

	ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
	if err != nil {
		t.Fatal(err)
	}
	ipcSrv.LegacyV1 = true // This fixture exercises the legacy auto-dispatch protocol.
	ipcSrv.PersonalWatchInterval = 25 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipcSrv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	// 1. Startup: the pre-existing login is saved to disk without any IPC call.
	waitUntil(t, 4*time.Second, "startup auto-save of pre-existing auth.json", func() bool {
		raw, err := os.ReadFile(stashPath)
		return err == nil && strings.Contains(string(raw), "personal_rt_me_v1") && strings.Contains(string(raw), "personal_rt_old_v1")
	})
	if info, err := os.Stat(stashPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("personal stash must be 0600: %v %v", info, err)
	}

	cl := dialPushIPC(t, sockPath)
	snap, raw := cl.nextSnapshot(t, "initial snapshot", func(agent.LocalSnapshot) bool { return true })
	if snap.Enrolled || len(snap.PersonalAccounts) != 2 || snap.ActiveAccount != (agent.ActiveAccountRef{Source: "personal", ID: meID}) {
		t.Fatalf("pre-existing personal login not shown on startup: %+v", snap)
	}
	if slot, _ := personalSlotByID(snap, meID); !slot.IsActiveOnDisk || slot.Email != "me@example.com" {
		t.Fatalf("active personal slot not marked: %+v", slot)
	}
	if countLogs(snap, "已自动识别本机账号 (me@example.com)") != 1 || countLogs(snap, "已自动识别本机账号 (old@example.com)") != 1 {
		t.Fatalf("missing auto-detect logs: %+v", snap.Logs)
	}

	// 2. `codex login` with another account while running: watcher saves it and pushes a snapshot.
	writeFile0600(t, authPath, personalAuthJSON("work@example.com", "ws-work", "usr-work", "personal_rt_work_v1"))
	snap, raw2 := cl.nextSnapshot(t, "new live login detected", func(s agent.LocalSnapshot) bool {
		return s.ActiveAccount.ID == workID && len(s.PersonalAccounts) == 3
	})
	if countLogs(snap, "已自动识别本机账号 (work@example.com)") != 1 {
		t.Fatalf("missing auto-detect log for new login: %+v", snap.Logs)
	}
	if stash := string(readFile(t, stashPath)); !strings.Contains(stash, "personal_rt_work_v1") || !strings.Contains(stash, "personal_rt_me_v1") {
		t.Fatal("new live login not persisted alongside existing slots")
	}

	// 3. Token rotation of the active login is saved silently: no broadcast, no new log entry.
	writeFile0600(t, authPath, personalAuthJSON("work@example.com", "ws-work", "usr-work", "personal_rt_work_v2"))
	waitUntil(t, 4*time.Second, "rotated personal RT saved", func() bool {
		return strings.Contains(string(readFile(t, stashPath)), "personal_rt_work_v2")
	})
	cl.expectNoSnapshot(t, 200*time.Millisecond, "token rotation")

	// 4. `codex logout`: watcher clears the active slot and pushes a snapshot.
	if err := os.Remove(authPath); err != nil {
		t.Fatal(err)
	}
	snap, _ = cl.nextSnapshot(t, "codex logout detected", func(s agent.LocalSnapshot) bool {
		return s.ActiveAccount.Source == "none"
	})
	for _, slot := range snap.PersonalAccounts {
		if slot.IsActiveOnDisk {
			t.Fatalf("slot still active after logout: %+v", slot)
		}
	}
	if len(snap.PersonalAccounts) != 3 {
		t.Fatalf("logout must keep saved slots: %+v", snap.PersonalAccounts)
	}

	// 5. Idle: no broadcasts and no personal-stash.json writes.
	cl.drainSnapshots()
	before, err := os.Stat(stashPath)
	if err != nil {
		t.Fatal(err)
	}
	cl.expectNoSnapshot(t, 300*time.Millisecond, "idle polling")
	if after, err := os.Stat(stashPath); err != nil || !after.ModTime().Equal(before.ModTime()) || !os.SameFile(before, after) {
		t.Fatal("idle watcher rewrote personal-stash.json")
	}

	// 6. Removing an inactive slot sticks even though its legacy auth.json.bak still exists.
	ok, rmRaw, errMsg := cl.call(t, "remove_personal_slot", map[string]any{"id": oldID})
	if !ok {
		t.Fatalf("remove inactive slot failed: %s", errMsg)
	}
	var rmSnap agent.LocalSnapshot
	_ = json.Unmarshal(rmRaw, &rmSnap)
	if _, found := personalSlotByID(rmSnap, oldID); found || len(rmSnap.PersonalAccounts) != 2 {
		t.Fatalf("slot not removed: %+v", rmSnap.PersonalAccounts)
	}
	touch := time.Now().Add(time.Second)
	if err := os.Chtimes(bakPath, touch, touch); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond) // Several watcher ticks see the changed backup metadata.
	ok, getRaw, _ := cl.call(t, "get_snapshot", nil)
	var getSnap agent.LocalSnapshot
	_ = json.Unmarshal(getRaw, &getSnap)
	if _, found := personalSlotByID(getSnap, oldID); !ok || found {
		t.Fatalf("removed slot resurrected from legacy auth.json.bak: %+v", getSnap.PersonalAccounts)
	}

	// 7. A genuinely new live login of that account is naturally re-detected.
	cl.drainSnapshots()
	writeFile0600(t, authPath, personalAuthJSON("old@example.com", "ws-old", "usr-old", "personal_rt_old_v2"))
	snap, raw3 := cl.nextSnapshot(t, "re-login re-detected", func(s agent.LocalSnapshot) bool {
		return s.ActiveAccount.ID == oldID && len(s.PersonalAccounts) == 3
	})

	for _, payload := range []string{raw, raw2, raw3, string(getRaw)} {
		for _, secret := range []string{"personal_rt_", "rawAuth", "refresh_token", "access_token"} {
			if strings.Contains(payload, secret) {
				t.Fatalf("CRITICAL: snapshot leaked %q: %s", secret, payload)
			}
		}
	}
}

// After a cloud login, a personal login already on disk at app launch is saved before the cloud push lands.
func TestLocalIPCStartupAutoSaveWhenEnrolled(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/stream" {
			http.NotFound(w, r)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_ = wsjson.Write(r.Context(), c, hub.ServerMessage{Type: "welcome", DeviceID: "dev_auto"})
		_ = wsjson.Write(r.Context(), c, sharePush("grt_auto", "acc_auto", 1, "at-cloud-auto"))
		for {
			var m hub.AgentMessage
			if err := wsjson.Read(r.Context(), c, &m); err != nil {
				return
			}
		}
	}))
	defer ts.Close()
	caPath := writeCertPEM(t, ts)

	baseDir, err := os.MkdirTemp("/tmp", "accts-enr-*")
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(baseDir); err == nil {
		baseDir = resolved
	}
	t.Cleanup(func() { os.RemoveAll(baseDir) })
	stateDir := filepath.Join(baseDir, "st")
	codexHome := filepath.Join(baseDir, "cx")
	authPath := filepath.Join(codexHome, "auth.json")
	sockPath := filepath.Join(stateDir, "agent.sock")

	// Already logged in to the cloud (device token + config), with an older legacy backup on disk.
	writeFile0600(t, filepath.Join(stateDir, "device-token"), []byte("accts_d_auto_test\n"))
	cfg, _ := json.Marshal(agent.UIConfig{ServerURL: ts.URL, CAPath: caPath, CodexHomes: []string{codexHome}, Username: "oliver", NotifyExpiry: true, BackgroundMode: true})
	writeFile0600(t, filepath.Join(stateDir, "ui-config.json"), cfg)
	oldBak := personalAuthJSON("old@example.com", "ws-old", "usr-me", "personal_rt_old")
	writeFile0600(t, legacyBakPath(stateDir, codexHome), oldBak)
	writeFile0600(t, authPath, personalAuthJSON("me@example.com", "ws-me", "usr-me", "personal_rt_me_live"))

	ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
	if err != nil {
		t.Fatal(err)
	}
	ipcSrv.LegacyV1 = true // This fixture exercises the legacy auto-dispatch protocol.
	ipcSrv.PersonalWatchInterval = 25 * time.Millisecond
	ipcSrv.Desktop = agent.NewDesktopManager(&mockDesktopController{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipcSrv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	waitUntil(t, 5*time.Second, "cloud Mode A push took over auth.json", func() bool {
		raw, _ := os.ReadFile(authPath)
		return strings.Contains(string(raw), "at-cloud-auto")
	})
	stash := string(readFile(t, filepath.Join(stateDir, "personal-stash.json")))
	if !strings.Contains(stash, "personal_rt_me_live") {
		t.Fatal("pre-existing personal login lost on cloud takeover")
	}
	if strings.Contains(stash, "at-cloud-auto") || strings.Contains(stash, vault.PlaceholderRefreshToken) {
		t.Fatal("CRITICAL: managed Mode A credential captured into personal stash")
	}

	cl := dialPushIPC(t, sockPath)
	snap, _ := cl.nextSnapshot(t, "enrolled snapshot with personal slot", func(s agent.LocalSnapshot) bool {
		return s.Enrolled && s.ActiveAccount.Source == "cloud" && s.ActiveAccount.ID == "grt_auto"
	})
	slot, found := personalSlotByID(snap, "usr-me|account:ws-me")
	if !found || slot.IsActiveOnDisk || len(snap.PersonalAccounts) != 2 {
		t.Fatalf("personal slot not shown (inactive) alongside cloud account: %+v", snap.PersonalAccounts)
	}
}
