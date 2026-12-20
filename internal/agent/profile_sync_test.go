//go:build darwin || linux

package agent_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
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

func readUIConfig(t *testing.T, stateDir string) agent.UIConfig {
	t.Helper()
	raw := readFile(t, filepath.Join(stateDir, "ui-config.json"))
	var cfg agent.UIConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal ui-config.json: %v", err)
	}
	return cfg
}

func TestProfileSyncRealtimeReconnectAndPullNow(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "profile.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	const adminKey = "admin-key-profile-1234567890123456"
	srv := server.New(st, oa, coord, h, server.Config{AdminKey: adminKey})
	mainTS := httptest.NewTLSServer(srv.Handler())
	defer mainTS.Close()
	caPath := writeCertPEM(t, mainTS)

	// Authenticate an admin HTTP client for PATCH /api/tenants/{id}.
	adminClient := mainTS.Client()
	loginReq, _ := http.NewRequest(http.MethodPost, mainTS.URL+"/api/auth/login", bytes.NewReader([]byte(`{"key":"`+adminKey+`"}`)))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := adminClient.Do(loginReq)
	if err != nil || loginResp.StatusCode != 200 {
		t.Fatalf("admin login failed: err=%v resp=%v", err, loginResp)
	}
	adminCookies := loginResp.Cookies()
	loginResp.Body.Close()

	patchTenant := func(tenantID, name, username string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"name": name, "username": username, "status": "active", "maxDevices": 5,
		})
		req, _ := http.NewRequest(http.MethodPatch, mainTS.URL+"/api/tenants/"+tenantID, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		for _, c := range adminCookies {
			req.AddCookie(c)
		}
		res, err := adminClient.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("PATCH tenant failed: err=%v status=%v", err, res)
		}
		res.Body.Close()
	}

	tenantID, err := st.CreateTenant(store.TenantInput{
		Name: "zstu", Username: "oliver", Password: "password-profile-123",
		MaxDevices: 5, MaxSharedGrants: 3, MaxLeases: 1,
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("OLIVER_ACCTS_SERVER_URL", mainTS.URL)
	t.Setenv("OLIVER_ACCTS_CA", caPath)

	baseDir, err := os.MkdirTemp("/tmp", "accts-prof-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(baseDir) })
	stateDir := filepath.Join(baseDir, "st")
	codexHome := filepath.Join(baseDir, "cx")
	_ = os.MkdirAll(codexHome, 0700)
	sockPath := filepath.Join(stateDir, "agent.sock")

	startHelper := func() (*agent.LocalIPCServer, context.CancelFunc, chan error) {
		t.Helper()
		ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
		if err != nil {
			t.Fatal(err)
		}
		ipcSrv.LegacyV1 = true // This fixture exercises the legacy auto-dispatch protocol.
		ipcSrv.PersonalWatchInterval = time.Hour
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- ipcSrv.Serve(ctx) }()
		return ipcSrv, cancel, done
	}

	_, cancel1, done1 := startHelper()
	cl := dialPushIPC(t, sockPath)
	_, _ = cl.nextSnapshot(t, "initial unenrolled", func(s agent.LocalSnapshot) bool { return !s.Enrolled })

	// 1. Login with mixed-case username -> stored normalized, online.
	ok, raw, errMsg := cl.call(t, "login", map[string]any{
		"username": "Oliver", "password": "password-profile-123", "name": "Oliver-MBP",
	})
	if !ok {
		t.Fatalf("login failed: %s", errMsg)
	}
	var snap agent.LocalSnapshot
	_ = json.Unmarshal(raw, &snap)
	if snap.Config.TenantName != "zstu" || snap.Config.Username != "oliver" || snap.Config.DeviceName != "Oliver-MBP" {
		t.Fatalf("unexpected initial login config: %+v", snap.Config)
	}
	_, _ = cl.nextSnapshot(t, "online", func(s agent.LocalSnapshot) bool { return s.ConnectionState == "online" })
	waitUntil(t, 5*time.Second, "device online on hub", func() bool { return h.IsOnline(snap.Config.DeviceID) })
	// Let any initial online refresh settle, then drain snapshots.
	time.Sleep(100 * time.Millisecond)
	cl.drainSnapshots()

	// 2. Real-time online update: admin renames tenant & username -> pushed immediately without reconnect.
	patchTenant(tenantID, "Oliver", "oliver2")
	snap, _ = cl.nextSnapshot(t, "realtime profile update", func(s agent.LocalSnapshot) bool {
		return s.Config.TenantName == "Oliver" && s.Config.Username == "oliver2"
	})
	if snap.Config.DeviceName != "Oliver-MBP" {
		t.Fatalf("deviceName unexpectedly changed: %+v", snap.Config)
	}
	diskCfg := readUIConfig(t, stateDir)
	if diskCfg.TenantName != "Oliver" || diskCfg.Username != "oliver2" || diskCfg.DeviceName != "Oliver-MBP" {
		t.Fatalf("ui-config.json not persisted after realtime sync: %+v", diskCfg)
	}

	// 3. No-op update does NOT rewrite ui-config.json or broadcast a redundant snapshot.
	cfgPath := filepath.Join(stateDir, "ui-config.json")
	fiBefore, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cl.drainSnapshots()
	patchTenant(tenantID, "Oliver", "oliver2")
	cl.expectNoSnapshot(t, 350*time.Millisecond, "no-op tenant save must not broadcast")
	fiAfter, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(fiBefore, fiAfter) || !fiBefore.ModTime().Equal(fiAfter.ModTime()) {
		t.Fatalf("no-op refresh unexpectedly rewrote ui-config.json")
	}

	// 4. Offline edit + helper restart/reconnect syncs updated profile automatically.
	cancel1()
	<-done1
	patchTenant(tenantID, "Oliver-V3", "oliver3")

	_, cancel2, done2 := startHelper()
	defer func() {
		cancel2()
		<-done2
	}()
	cl2 := dialPushIPC(t, sockPath)
	snap, _ = cl2.nextSnapshot(t, "reconnect profile sync", func(s agent.LocalSnapshot) bool {
		return s.ConnectionState == "online" && s.Config.TenantName == "Oliver-V3" && s.Config.Username == "oliver3"
	})
	diskCfg = readUIConfig(t, stateDir)
	if diskCfg.TenantName != "Oliver-V3" || diskCfg.Username != "oliver3" {
		t.Fatalf("ui-config.json not persisted after reconnect sync: %+v", diskCfg)
	}

	// 5. Out-of-band DB update (no WS push) + explicit pull_now syncs profile and persists.
	if err := st.UpdateTenant(tenantID, store.TenantInput{
		Name: "Oliver-V4", Username: "oliver4", Status: "active", MaxDevices: 5,
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	ok, raw, errMsg = cl2.call(t, "pull_now", nil)
	if !ok {
		t.Fatalf("pull_now failed: %s", errMsg)
	}
	_ = json.Unmarshal(raw, &snap)
	if snap.Config.TenantName != "Oliver-V4" || snap.Config.Username != "oliver4" {
		t.Fatalf("pull_now did not sync profile: %+v", snap.Config)
	}
	diskCfg = readUIConfig(t, stateDir)
	if diskCfg.TenantName != "Oliver-V4" || diskCfg.Username != "oliver4" {
		t.Fatalf("ui-config.json not persisted after pull_now: %+v", diskCfg)
	}
}

func TestProfileSyncMTLSAuthModeAndEnrollClearsUsername(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "mtls-prof.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())
	const adminKey = "admin-key-mtls-prof-12345678901234"
	srv := server.New(st, oa, coord, h, server.Config{AdminKey: adminKey})

	mainTS := httptest.NewTLSServer(srv.Handler())
	defer mainTS.Close()
	agentTS := httptest.NewUnstartedServer(srv.AgentHandler())
	agentTS.TLS = server.AgentTLSConfig()
	agentTS.StartTLS()
	defer agentTS.Close()
	caPath := writeCertPEM(t, agentTS)

	tenantID, err := st.CreateTenant(store.TenantInput{
		Name: "zstu", Username: "portal_login", Password: "password-mtls-123",
		MaxDevices: 5, MaxSharedGrants: 3, MaxLeases: 1,
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := st.CreateEnrollmentCode(tenantID, "workstation", "platform")
	if err != nil {
		t.Fatal(err)
	}

	baseDir, err := os.MkdirTemp("/tmp", "accts-mtls-prof-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(baseDir) })
	stateDir := filepath.Join(baseDir, "st")
	codexHome := filepath.Join(baseDir, "cx")
	_ = os.MkdirAll(codexHome, 0700)
	sockPath := filepath.Join(stateDir, "agent.sock")

	// Pre-populate stale username from a prior password session in ui-config.json.
	preCfg, _ := json.Marshal(agent.UIConfig{
		ServerURL: agentTS.URL, CAPath: caPath, Username: "stale_pw_user", TenantName: "old",
		CodexHomes: []string{codexHome}, NotifyExpiry: true, BackgroundMode: true,
	})
	writeFile0600(t, filepath.Join(stateDir, "ui-config.json"), preCfg)

	ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
	if err != nil {
		t.Fatal(err)
	}
	ipcSrv.LegacyV1 = true // This fixture exercises the legacy auto-dispatch protocol.
	ipcSrv.PersonalWatchInterval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipcSrv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	cl := dialPushIPC(t, sockPath)
	_, _ = cl.nextSnapshot(t, "initial", func(agent.LocalSnapshot) bool { return true })

	ok, raw, errMsg := cl.call(t, "enroll", map[string]any{
		"serverUrl": agentTS.URL, "caPath": caPath, "name": "Work-MBP", "code": code,
	})
	if !ok {
		t.Fatalf("enroll failed: %s", errMsg)
	}
	var snap agent.LocalSnapshot
	_ = json.Unmarshal(raw, &snap)
	if snap.AuthMode != "mtls" || snap.Config.Username != "" || snap.Config.TenantName != "zstu" || snap.Config.DeviceName != "Work-MBP" {
		t.Fatalf("enroll must clear stale username and use mTLS profile: %+v", snap)
	}
	_, _ = cl.nextSnapshot(t, "mtls online", func(s agent.LocalSnapshot) bool { return s.ConnectionState == "online" })
	waitUntil(t, 5*time.Second, "mtls device online", func() bool { return h.IsOnline(snap.Config.DeviceID) })
	time.Sleep(100 * time.Millisecond)
	cl.drainSnapshots()

	// Admin renames tenant & username via HTTP API -> mTLS device syncs TenantName, keeps Username empty!
	adminClient := mainTS.Client()
	loginReq, _ := http.NewRequest(http.MethodPost, mainTS.URL+"/api/auth/login", bytes.NewReader([]byte(`{"key":"`+adminKey+`"}`)))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := adminClient.Do(loginReq)
	if err != nil || loginResp.StatusCode != 200 {
		t.Fatalf("admin login failed: err=%v resp=%v", err, loginResp)
	}
	adminCookies := loginResp.Cookies()
	loginResp.Body.Close()

	patchRaw, _ := json.Marshal(map[string]any{
		"name": "Oliver-MTLS", "username": "renamed_portal_login", "status": "active", "maxDevices": 5,
	})
	patchReq, _ := http.NewRequest(http.MethodPatch, mainTS.URL+"/api/tenants/"+tenantID, bytes.NewReader(patchRaw))
	patchReq.Header.Set("Content-Type", "application/json")
	for _, c := range adminCookies {
		patchReq.AddCookie(c)
	}
	patchResp, err := adminClient.Do(patchReq)
	if err != nil || patchResp.StatusCode != 200 {
		t.Fatalf("PATCH tenant failed: err=%v resp=%v", err, patchResp)
	}
	patchResp.Body.Close()

	snap, _ = cl.nextSnapshot(t, "mtls tenant rename sync", func(s agent.LocalSnapshot) bool {
		return s.Config.TenantName == "Oliver-MTLS"
	})
	if snap.Config.Username != "" || snap.Config.DeviceName != "Work-MBP" {
		t.Fatalf("mTLS sync must keep username empty and deviceName intact: %+v", snap.Config)
	}
	diskCfg := readUIConfig(t, stateDir)
	if diskCfg.TenantName != "Oliver-MTLS" || diskCfg.Username != "" || diskCfg.DeviceName != "Work-MBP" {
		t.Fatalf("mTLS ui-config.json mismatch: %+v", diskCfg)
	}
}

func TestProfileSyncLegacyServerCompatibilityAndNoOpAvoidsWrite(t *testing.T) {
	var stateMu sync.Mutex
	statePayload := map[string]any{
		"deviceId": "dev_legacy",
		"tenantId": "ten_legacy",
		"name":     "Legacy-Mac",
		"grants":   []any{},
		// Older server omits tenantName, username, and swap fields.
	}
	var stateCalls atomic.Int32
	wsPushCh := make(chan hub.ServerMessage, 8)

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/v1/state":
			stateCalls.Add(1)
			stateMu.Lock()
			cp := make(map[string]any, len(statePayload))
			for k, v := range statePayload {
				cp[k] = v
			}
			stateMu.Unlock()
			_ = json.NewEncoder(w).Encode(cp)
		case "/agent/v1/stream":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			_ = wsjson.Write(r.Context(), conn, hub.ServerMessage{Type: "welcome", DeviceID: "dev_legacy"})
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-wsPushCh:
					if wsjson.Write(r.Context(), conn, msg) != nil {
						return
					}
				}
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer ts.Close()
	caPath := writeCertPEM(t, ts)

	baseDir, err := os.MkdirTemp("/tmp", "accts-legacy-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(baseDir) })
	stateDir := filepath.Join(baseDir, "st")
	codexHome := filepath.Join(baseDir, "cx")
	_ = os.MkdirAll(codexHome, 0700)
	sockPath := filepath.Join(stateDir, "agent.sock")

	writeFile0600(t, filepath.Join(stateDir, "device-token"), []byte("accts_d_legacy_tok\n"))
	cfgPath := filepath.Join(stateDir, "ui-config.json")
	rawCfg, _ := json.Marshal(agent.UIConfig{
		ServerURL: ts.URL, CAPath: caPath, DeviceID: "dev_legacy", DeviceName: "Legacy-Mac",
		Username: "legacyuser", TenantName: "LegacyTenant", CodexHomes: []string{codexHome},
		NotifyExpiry: true, BackgroundMode: true,
	})
	writeFile0600(t, cfgPath, rawCfg)
	fiInitial, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
	if err != nil {
		t.Fatal(err)
	}
	ipcSrv.LegacyV1 = true // This fixture exercises the legacy auto-dispatch protocol.
	ipcSrv.PersonalWatchInterval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipcSrv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	cl := dialPushIPC(t, sockPath)
	_, _ = cl.nextSnapshot(t, "online", func(s agent.LocalSnapshot) bool { return s.ConnectionState == "online" })
	waitUntil(t, 4*time.Second, "initial state call completed", func() bool { return stateCalls.Load() >= 1 })
	time.Sleep(100 * time.Millisecond)
	cl.drainSnapshots()

	// Trigger another unchanged grants_updated from legacy server -> must NOT clear local fields, write file, or broadcast.
	prevCalls := stateCalls.Load()
	wsPushCh <- hub.ServerMessage{Type: "grants_updated"}
	waitUntil(t, 4*time.Second, "second state call completed", func() bool { return stateCalls.Load() > prevCalls })
	cl.expectNoSnapshot(t, 300*time.Millisecond, "unchanged legacy server state must not broadcast")

	fiAfterLegacy, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(fiInitial, fiAfterLegacy) || !fiInitial.ModTime().Equal(fiAfterLegacy.ModTime()) {
		t.Fatalf("legacy unchanged state unexpectedly rewrote ui-config.json")
	}
	diskCfg := readUIConfig(t, stateDir)
	if diskCfg.TenantName != "LegacyTenant" || diskCfg.Username != "legacyuser" || diskCfg.DeviceName != "Legacy-Mac" {
		t.Fatalf("legacy server response cleared local config: %+v", diskCfg)
	}

	// Server upgrades to return new tenantName, username, and deviceName -> syncs and persists.
	stateMu.Lock()
	statePayload["name"] = "Renamed-Mac"
	statePayload["tenantName"] = "UpgradedTenant"
	statePayload["username"] = "upgradeduser"
	stateMu.Unlock()
	wsPushCh <- hub.ServerMessage{Type: "grants_updated"}

	snap, _ := cl.nextSnapshot(t, "upgraded server profile sync", func(s agent.LocalSnapshot) bool {
		return s.Config.TenantName == "UpgradedTenant" && s.Config.Username == "upgradeduser" && s.Config.DeviceName == "Renamed-Mac"
	})
	if snap.Config.DeviceID != "dev_legacy" {
		t.Fatalf("unexpected deviceId: %+v", snap.Config)
	}
	diskCfg = readUIConfig(t, stateDir)
	if diskCfg.TenantName != "UpgradedTenant" || diskCfg.Username != "upgradeduser" || diskCfg.DeviceName != "Renamed-Mac" {
		t.Fatalf("upgraded profile not persisted: %+v", diskCfg)
	}
}

func TestProfileSyncIdentityGenAndOutOfOrderProtection(t *testing.T) {
	t.Run("logout discards in-flight state response", func(t *testing.T) {
		inState := make(chan struct{}, 1)
		releaseState := make(chan struct{})
		var stateCount atomic.Int32

		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/agent/v1/state":
				if stateCount.Add(1) == 1 {
					select {
					case inState <- struct{}{}:
					default:
					}
					<-releaseState
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"deviceId":   "dev_old",
					"tenantId":   "ten_old",
					"name":       "Old-Mac",
					"tenantName": "StaleTenant",
					"username":   "staleuser",
					"grants":     []any{},
				})
			case "/agent/v1/logout":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			case "/agent/v1/stream":
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				_ = wsjson.Write(r.Context(), conn, hub.ServerMessage{Type: "welcome", DeviceID: "dev_old"})
				<-r.Context().Done()
			default:
				w.WriteHeader(404)
			}
		}))
		defer ts.Close()
		caPath := writeCertPEM(t, ts)

		baseDir, err := os.MkdirTemp("/tmp", "accts-igen-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(baseDir) })
		stateDir := filepath.Join(baseDir, "st")
		codexHome := filepath.Join(baseDir, "cx")
		_ = os.MkdirAll(codexHome, 0700)
		sockPath := filepath.Join(stateDir, "agent.sock")

		writeFile0600(t, filepath.Join(stateDir, "device-token"), []byte("accts_d_igen_tok\n"))
		rawCfg, _ := json.Marshal(agent.UIConfig{
			ServerURL: ts.URL, CAPath: caPath, DeviceID: "dev_old", DeviceName: "Old-Mac",
			Username: "olduser", TenantName: "OldTenant", CodexHomes: []string{codexHome},
			NotifyExpiry: true, BackgroundMode: true,
		})
		writeFile0600(t, filepath.Join(stateDir, "ui-config.json"), rawCfg)

		ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
		if err != nil {
			t.Fatal(err)
		}
		ipcSrv.LegacyV1 = true // This fixture exercises the legacy auto-dispatch protocol.
		ipcSrv.PersonalWatchInterval = time.Hour
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- ipcSrv.Serve(ctx) }()
		defer func() {
			cancel()
			<-done
		}()

		cl := dialPushIPC(t, sockPath)
		select {
		case <-inState:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for first /agent/v1/state request")
		}

		// Logout while the first /agent/v1/state request is still in flight.
		ok, _, errMsg := cl.call(t, "logout", nil)
		if !ok {
			t.Fatalf("logout failed: %s", errMsg)
		}
		cl.drainSnapshots()

		// Release the stale in-flight response; identityGen must reject it cleanly.
		close(releaseState)
		cl.expectNoSnapshot(t, 300*time.Millisecond, "stale response after logout must be discarded")

		ok, raw, errMsg := cl.call(t, "get_snapshot", nil)
		if !ok {
			t.Fatalf("get_snapshot failed: %s", errMsg)
		}
		var snap agent.LocalSnapshot
		_ = json.Unmarshal(raw, &snap)
		if snap.Enrolled || snap.Config.TenantName != "" || snap.Config.Username != "" || snap.Config.DeviceID != "" {
			t.Fatalf("stale response polluted logged-out snapshot: %+v", snap)
		}
		diskCfg := readUIConfig(t, stateDir)
		if diskCfg.TenantName != "" || diskCfg.Username != "" || diskCfg.DeviceID != "" {
			t.Fatalf("stale response polluted logged-out ui-config.json: %+v", diskCfg)
		}
	})

	t.Run("out-of-order state response cannot revert newer profile", func(t *testing.T) {
		firstInFlight := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		var stateCount atomic.Int32

		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/agent/v1/state":
				n := stateCount.Add(1)
				if n == 1 {
					select {
					case firstInFlight <- struct{}{}:
					default:
					}
					<-releaseFirst
					_ = json.NewEncoder(w).Encode(map[string]any{
						"deviceId":   "dev_ooo",
						"tenantId":   "ten_ooo",
						"name":       "Mac-Old",
						"tenantName": "zstu",
						"username":   "old_user",
						"grants":     []any{},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"deviceId":   "dev_ooo",
					"tenantId":   "ten_ooo",
					"name":       "Mac-New",
					"tenantName": "Oliver",
					"username":   "new_user",
					"grants":     []any{},
				})
			case "/agent/v1/stream":
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				_ = wsjson.Write(r.Context(), conn, hub.ServerMessage{Type: "welcome", DeviceID: "dev_ooo"})
				<-r.Context().Done()
			default:
				w.WriteHeader(404)
			}
		}))
		defer ts.Close()
		caPath := writeCertPEM(t, ts)

		baseDir, err := os.MkdirTemp("/tmp", "accts-ooo-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(baseDir) })
		stateDir := filepath.Join(baseDir, "st")
		codexHome := filepath.Join(baseDir, "cx")
		_ = os.MkdirAll(codexHome, 0700)
		sockPath := filepath.Join(stateDir, "agent.sock")

		writeFile0600(t, filepath.Join(stateDir, "device-token"), []byte("accts_d_ooo_tok\n"))
		rawCfg, _ := json.Marshal(agent.UIConfig{
			ServerURL: ts.URL, CAPath: caPath, DeviceID: "dev_ooo", DeviceName: "Mac-Old",
			Username: "old_user", TenantName: "zstu", CodexHomes: []string{codexHome},
			NotifyExpiry: true, BackgroundMode: true,
		})
		writeFile0600(t, filepath.Join(stateDir, "ui-config.json"), rawCfg)

		ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
		if err != nil {
			t.Fatal(err)
		}
		ipcSrv.LegacyV1 = true // This fixture exercises the legacy auto-dispatch protocol.
		ipcSrv.PersonalWatchInterval = time.Hour
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- ipcSrv.Serve(ctx) }()
		defer func() {
			cancel()
			<-done
		}()

		cl := dialPushIPC(t, sockPath)
		select {
		case <-firstInFlight:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for first /agent/v1/state request")
		}

		// Request #2 via pull_now finishes first with newer profile.
		ok, raw, errMsg := cl.call(t, "pull_now", nil)
		if !ok {
			t.Fatalf("pull_now failed: %s", errMsg)
		}
		var snap agent.LocalSnapshot
		_ = json.Unmarshal(raw, &snap)
		if snap.Config.TenantName != "Oliver" || snap.Config.Username != "new_user" || snap.Config.DeviceName != "Mac-New" {
			t.Fatalf("pull_now did not apply newer profile: %+v", snap.Config)
		}
		cl.drainSnapshots()

		// Now release stale request #1 -> must be ignored and must never revert newer profile.
		close(releaseFirst)
		cl.expectNoSnapshot(t, 300*time.Millisecond, "older out-of-order response must not revert newer state")

		diskCfg := readUIConfig(t, stateDir)
		if diskCfg.TenantName != "Oliver" || diskCfg.Username != "new_user" || diskCfg.DeviceName != "Mac-New" {
			t.Fatalf("out-of-order response reverted ui-config.json: %+v", diskCfg)
		}
	})
}
