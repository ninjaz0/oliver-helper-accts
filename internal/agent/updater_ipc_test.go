//go:build darwin || linux

package agent_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	mrand "math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func pseudoBin(seed int64, n int) []byte {
	b := make([]byte, n)
	mrand.New(mrand.NewSource(seed)).Read(b)
	return b
}

type fakeRelease struct {
	oldFiles, newFiles map[string][]byte
	modes              map[string]uint32
	manifest           update.ReleaseManifest
}

// publishRelease writes a 1.3.0 release (gz blobs + one delta + DMG) whose
// update from the given 1.2.0 bundle needs: 1 unchanged, 1 delta, 1 full file.
func publishRelease(t *testing.T, relDir string) fakeRelease {
	t.Helper()
	bin := pseudoBin(1, 512<<10)
	newBin := append(append(append([]byte(nil), bin[:200000]...), []byte("v1.3.0 code path")...), bin[200000:]...)
	icon := pseudoBin(2, 64<<10)
	fr := fakeRelease{
		oldFiles: map[string][]byte{
			"Contents/MacOS/OliverACCTS":      bin,
			"Contents/Info.plist":             []byte("<plist>1.2.0</plist>"),
			"Contents/Resources/AppIcon.icns": icon,
		},
		newFiles: map[string][]byte{
			"Contents/MacOS/OliverACCTS":      newBin,
			"Contents/Info.plist":             []byte("<plist>1.3.0 build 130</plist>"),
			"Contents/Resources/AppIcon.icns": icon,
			"Contents/Helpers/accts-agent":    pseudoBin(3, 32<<10),
		},
		modes: map[string]uint32{"Contents/MacOS/OliverACCTS": 0o755, "Contents/Helpers/accts-agent": 0o755},
	}
	for _, d := range []string{"files", "deltas"} {
		if err := os.MkdirAll(filepath.Join(relDir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m := update.ReleaseManifest{Version: "1.3.0", Build: 130, PublishedAt: "2026-12-20T00:00:00Z", Notes: "界面重设计，支持应用内增量更新", MacOS: &update.BundleRelease{}}
	for _, rel := range []string{"Contents/Helpers/accts-agent", "Contents/Info.plist", "Contents/MacOS/OliverACCTS", "Contents/Resources/AppIcon.icns"} {
		data := fr.newFiles[rel]
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		_, _ = zw.Write(data)
		_ = zw.Close()
		_ = os.WriteFile(filepath.Join(relDir, "files", hexSHA(data)+".gz"), gz.Bytes(), 0o644)
		mode := fr.modes[rel]
		if mode == 0 {
			mode = 0o644
		}
		m.MacOS.Files = append(m.MacOS.Files, update.FileArtifact{
			Path: rel, SHA256: hexSHA(data), Size: int64(len(data)), Mode: mode,
			GzURL: "/downloads/files/" + hexSHA(data) + ".gz", GzSHA256: hexSHA(gz.Bytes()), GzSize: int64(gz.Len()),
		})
	}
	patch, err := update.CreateDelta(bin, newBin)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(relDir, "deltas", "1.2.0-1.3.0-test.oad"), patch, 0o644)
	m.MacOS.Deltas = []update.DeltaArtifact{{
		FromVersion: "1.2.0", Path: "Contents/MacOS/OliverACCTS", SourceSHA256: hexSHA(bin), TargetSHA256: hexSHA(newBin),
		PatchURL: "/downloads/deltas/1.2.0-1.3.0-test.oad", PatchSHA256: hexSHA(patch), PatchSize: int64(len(patch)),
	}}
	dmg := pseudoBin(4, 3<<20)
	_ = os.WriteFile(filepath.Join(relDir, "OliverACCTS-1.3.0.dmg"), dmg, 0o644)
	m.DMG = &update.DMGArtifact{Filename: "OliverACCTS-1.3.0.dmg", URL: "/downloads/latest.dmg", SHA256: hexSHA(dmg), Size: int64(len(dmg))}
	raw, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(relDir, "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	fr.manifest = m
	return fr
}

func installApp(t *testing.T, app string, files map[string][]byte) {
	t.Helper()
	for rel, data := range files {
		p := filepath.Join(app, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSelfUpdateCheckApplyAndModeBPreservation(t *testing.T) {
	agent.UseUpdatePlatform(t)
	now := time.Now().UTC()
	var seq atomic.Int32
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := seq.Add(1)
		tok := makeFullJWT("upd@example.com", "cg-upd", "usr-upd", now.Add(6*time.Hour).Unix())
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "refresh_token": fmt.Sprintf("rt_update_lease_%d", n), "id_token": tok, "expires_in": 21600})
	}))
	defer fakeOAuth.Close()

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "upd.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	oa := oauth.NewClient()
	defer oa.CloseIdleConnections()
	oa.AuthBaseURL, oa.ChatGPTBaseURL = fakeOAuth.URL, fakeOAuth.URL
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())

	baseDir, err := os.MkdirTemp("/tmp", "accts-upd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(baseDir) })
	relDir := filepath.Join(baseDir, "releases")
	fr := publishRelease(t, relDir)

	srv := server.New(st, oa, coord, h, server.Config{AdminKey: "admin-key-update-1234567890", ReleasesDir: relDir})
	ts := httptest.NewTLSServer(srv.Handler())
	defer ts.Close()
	defer func() {
		srv.Shutdown()
		h.CloseAll(hub.CloseCodeServerClosing, "shutdown")
	}()
	caPath := writeCertPEM(t, ts)

	tenID, _ := st.CreateTenant(store.TenantInput{Username: "upd-user", Password: "password-123456", Name: "更新租户", MaxDevices: 3, MaxSharedGrants: 3, MaxLeases: 2}, "platform")
	seedTok := makeFullJWT("upd@example.com", "cg-upd", "usr-upd", now.Add(4*time.Hour).Unix())
	accID, _, _, err := st.UpsertAccount(store.AccountUpsertInput{
		Label: "更新号", Email: "upd@example.com", ChatGPTAccountID: "cg-upd", ChatGPTUserID: "usr-upd", PlanType: "plus",
		DispatchMode: store.GrantLease, ATExpiresAt: now.Add(4 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: seedTok, RefreshToken: "rt_update_lease_seed", IDToken: seedTok, ChatGPTAccountID: "cg-upd"},
		Actor:  "platform",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = tenID

	stateDir := filepath.Join(baseDir, "st")
	codexHome := filepath.Join(baseDir, "cx")
	_ = os.MkdirAll(codexHome, 0o700)
	_ = os.MkdirAll(stateDir, 0o700)
	personalAuth := `{"auth_mode":"chatgpt","tokens":{"access_token":"personal_at","refresh_token":"personal_rt","account_id":"cg-personal"}}`
	_ = os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(personalAuth), 0o600)
	cfgRaw, _ := json.Marshal(map[string]any{"serverUrl": ts.URL, "caPath": caPath, "notifyExpiry": true, "backgroundMode": true})
	_ = os.WriteFile(filepath.Join(stateDir, "ui-config.json"), cfgRaw, 0o600)

	sockPath := filepath.Join(stateDir, "agent.sock")
	ipcSrv, err := agent.NewLocalIPCServer(stateDir, "", sockPath, []string{codexHome})
	if err != nil {
		t.Fatal(err)
	}
	ipcSrv.LegacyV1 = true                               // This fixture exercises the legacy auto-dispatch protocol.
	ipcSrv.DesktopRunning = func() bool { return false } // The host app does not use this temporary CODEX_HOME.
	var launchMu sync.Mutex
	var launched []string
	ipcSrv.UpdateLauncher = func(args []string) error {
		launchMu.Lock()
		defer launchMu.Unlock()
		launched = append([]string(nil), args...)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ipcSrv.Serve(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	cl := dialIPC(t, sockPath)

	// The installed 1.2.0 bundle lives in a writable "Applications" folder.
	appsDir := filepath.Join(baseDir, "Applications")
	app := filepath.Join(appsDir, "OliverACCTS.app")
	installApp(t, app, fr.oldFiles)

	// 1. check_update works while logged out and plans an incremental update.
	ok, raw, errMsg := cl.call(t, "check_update", map[string]any{"appPath": app, "currentVersion": "1.2.0", "currentBuild": 120})
	if !ok {
		t.Fatalf("check_update: %s", errMsg)
	}
	var chk agent.UpdateCheckResult
	_ = json.Unmarshal(raw, &chk)
	if !chk.Available || chk.LatestVersion != "1.3.0" || chk.LatestBuild != 130 || !chk.IsIncremental || !chk.CanSelfUpdate ||
		chk.UnchangedFiles != 1 || chk.DeltaFiles != 1 || chk.FullFiles != 2 || chk.DownloadBytes >= chk.FullDMGBytes || chk.Notes == "" {
		t.Fatalf("unexpected check result: %+v", chk)
	}
	if ok, raw, _ := cl.call(t, "check_update", map[string]any{"appPath": app, "currentVersion": "1.3.0", "currentBuild": 130}); !ok || strings.Contains(string(raw), `"available":true`) {
		t.Fatalf("same version must not be offered: %s", raw)
	}

	// 2. Running from a mounted DMG is refused with a clear reason.
	volApp := "/Volumes/Oliver ACCTS/OliverACCTS.app"
	ok, raw, _ = cl.call(t, "check_update", map[string]any{"appPath": volApp, "currentVersion": "1.2.0", "currentBuild": 120})
	var vol agent.UpdateCheckResult
	_ = json.Unmarshal(raw, &vol)
	if !ok || !vol.Available || vol.CanSelfUpdate || !strings.Contains(vol.BlockReason, "应用程序") {
		t.Fatalf("/Volumes check must block self-update: %+v", vol)
	}
	if ok, _, errMsg := cl.call(t, "apply_update", map[string]any{"appPath": volApp, "currentVersion": "1.2.0", "currentBuild": 120}); ok || !strings.Contains(errMsg, "应用程序") {
		t.Fatalf("apply_update from /Volumes must fail, got ok=%v err=%q", ok, errMsg)
	}

	// 3. Sign in and take a Mode B lease so the update must park its RT safely.
	if ok, _, errMsg := cl.call(t, "login", map[string]any{"username": "upd-user", "password": "password-123456", "name": "Upd-Mac"}); !ok {
		t.Fatalf("login: %s", errMsg)
	}
	var devID string
	waitUntil(t, 5*time.Second, "device online", func() bool {
		_, raw, _ := cl.call(t, "get_snapshot", nil)
		var s agent.LocalSnapshot
		_ = json.Unmarshal(raw, &s)
		devID = s.Config.DeviceID
		return devID != "" && h.IsOnline(devID)
	})
	if _, _, _, err := coord.IssueGrant(context.Background(), accID, devID, store.GrantLease, "", 60, "platform"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "Mode B lease on disk", func() bool {
		b, _ := os.ReadFile(filepath.Join(codexHome, "auth.json"))
		return strings.Contains(string(b), "rt_update_lease")
	})

	// 4. apply_update stages the new bundle, parks the lease and hands off to the swapper.
	ok, raw, errMsg = cl.call(t, "apply_update", map[string]any{"appPath": app, "currentVersion": "1.2.0", "currentBuild": 120, "hostPid": 0})
	if !ok || !strings.Contains(string(raw), `"relaunching":true`) {
		t.Fatalf("apply_update: ok=%v err=%s data=%s", ok, errMsg, raw)
	}
	launchMu.Lock()
	args := append([]string(nil), launched...)
	launchMu.Unlock()
	if len(args) != 5 || args[0] != "0" || args[1] != app || !strings.HasPrefix(filepath.Base(args[2]), ".OliverACCTS.app.staging-") || !strings.HasPrefix(filepath.Base(args[3]), ".OliverACCTS.app.prev-") {
		t.Fatalf("unexpected swapper args: %q", args)
	}
	staging := args[2]
	for rel, want := range fr.newFiles {
		got, err := os.ReadFile(filepath.Join(staging, filepath.FromSlash(rel)))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("staged %s differs from release (err=%v)", rel, err)
		}
		info, _ := os.Stat(filepath.Join(staging, filepath.FromSlash(rel)))
		wantMode := os.FileMode(0o644)
		if fr.modes[rel] != 0 {
			wantMode = os.FileMode(fr.modes[rel])
		}
		if info.Mode().Perm() != wantMode {
			t.Fatalf("staged %s mode %o, want %o", rel, info.Mode().Perm(), wantMode)
		}
	}
	// The installed bundle is untouched until the swapper runs.
	if got, _ := os.ReadFile(filepath.Join(app, "Contents/Info.plist")); string(got) != "<plist>1.2.0</plist>" {
		t.Fatalf("installed bundle modified before swap: %q", got)
	}
	// The Mode B RT is durably parked and the user's own login restored.
	park, err := os.ReadFile(filepath.Join(stateDir, "offline-park.json"))
	if err != nil || !strings.Contains(string(park), "rt_update_lease") {
		t.Fatalf("Mode B lease must be parked before shutdown: err=%v park=%s", err, park)
	}
	if info, _ := os.Stat(filepath.Join(stateDir, "offline-park.json")); info.Mode().Perm() != 0o600 {
		t.Fatalf("offline-park.json perm %o", info.Mode().Perm())
	}
	if got, _ := os.ReadFile(filepath.Join(codexHome, "auth.json")); string(got) != personalAuth {
		t.Fatalf("personal auth.json not restored: %s", got)
	}
}
