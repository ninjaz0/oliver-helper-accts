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
	c := &ipcTestClient{conn: conn, scanner: sc, enc: json.NewEncoder(conn)}
	if ok, _, msg := c.call(t, "hello", map[string]any{"protocolVersion": 2, "schemaVersion": agent.SnapshotSchemaVersion}); !ok {
		t.Fatal(msg)
	}
	_ = conn.SetReadDeadline(time.Time{})
	return c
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

func TestLocalIPCEnrollRenewAndRestore(t *testing.T) {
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
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	srv := server.New(st, oa, coord, h, server.Config{AdminKey: "admin-key-ipc-12345678901234567890"})

	agentTS := httptest.NewUnstartedServer(srv.AgentHandler())
	agentTS.TLS = server.AgentTLSConfig()
	agentTS.StartTLS()
	defer agentTS.Close()

	caPath := writeCertPEM(t, agentTS)

	tenID, _ := st.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "IPC租户", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 2}, "platform")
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
	ok, diagRaw, errMsg := cl.call(t, "export_diagnostics", nil)
	if !ok {
		t.Fatalf("export_diagnostics failed: %s", errMsg)
	}
	if strings.Contains(string(diagRaw), "PRIVATE KEY") || strings.Contains(string(diagRaw), "lastRtHash") {
		t.Fatalf("CRITICAL: export_diagnostics leaked sensitive credential or hash: %s", string(diagRaw))
	}

	// 4. Renew the certificate via IPC and check its new fingerprint.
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

	// 5. Restore without active managed grant is a safe no-op preserving personal auth.json.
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

	// 6. Reset identity archives device.pem and transitions to unenrolled.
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

func TestLocalIPCPersonalWorkspaceSwitching(t *testing.T) {
	now := time.Now()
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

	// Pre-populate personal workspace 1 (Plus) before starting the local service.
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
	ipcSrv.PersonalWatchInterval = 25 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipcSrv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	cl := dialIPC(t, sockPath)

	plusSlotID := "usr-me|account:ws-plus"
	ok, raw, errMsg := cl.call(t, "switch_account", map[string]any{"source": "personal", "id": plusSlotID})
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
	authDisk, _ := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if !strings.Contains(string(authDisk), "personal_rt_plus_v2_rotated") {
		t.Fatalf("rotated personal RT lost on workspace switch: %s", string(authDisk))
	}

	// Removing the currently active personal slot MUST fail; removing inactive slot succeeds and stays deleted!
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
	if err := base.enc.Encode(map[string]any{"id": "initial", "method": "get_snapshot"}); err != nil {
		t.Fatal(err)
	}
	c := &pushIPCClient{conn: base.conn, enc: base.enc, resps: make(chan ipcFrame, 16), snaps: make(chan ipcFrame, 256)}
	go func() {
		for base.scanner.Scan() {
			var f ipcFrame
			if json.Unmarshal(base.scanner.Bytes(), &f) != nil {
				continue
			}
			f.Data = append(json.RawMessage(nil), f.Data...)
			switch {
			case f.ID == "initial":
				c.snaps <- f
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

// On startup, keep both the current personal login and the earlier backup.
func TestLocalIPCStartupAutoSaveWhenEnrolled(t *testing.T) {
	ts := httptest.NewTLSServer(http.NotFoundHandler())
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
	ipcSrv.PersonalWatchInterval = 25 * time.Millisecond
	ipcSrv.Desktop = agent.NewDesktopManager(&mockDesktopController{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipcSrv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	waitUntil(t, 5*time.Second, "both personal logins saved", func() bool {
		stash, _ := os.ReadFile(filepath.Join(stateDir, "personal-stash.json"))
		return strings.Contains(string(stash), "personal_rt_me_live") && strings.Contains(string(stash), "personal_rt_old")
	})

	cl := dialPushIPC(t, sockPath)
	snap, _ := cl.nextSnapshot(t, "enrolled snapshot with personal slot", func(s agent.LocalSnapshot) bool {
		return s.Enrolled && len(s.PersonalAccounts) == 2
	})
	slot, found := personalSlotByID(snap, "usr-me|account:ws-me")
	if !found || !slot.IsActiveOnDisk || len(snap.PersonalAccounts) != 2 {
		t.Fatalf("personal slot not shown on startup: %+v", snap.PersonalAccounts)
	}
}
