package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestDiagnosticProjectionNoDisplayPaths(t *testing.T) {
	for _, path := range []string{"/Volumes/Private/name", `D:\private\name`, `\\share\private\name`} {
		v := LifecycleView{State: "conflict", Conflicts: []ConflictView{{path, path}}, StatusLine: path, PendingReturn: &PendingReturnView{Text: path, CanRetry: true}}
		safe := SanitizedLifecycleDiagnostic(v)
		b, e := json.Marshal(safe)
		if e != nil || strings.Contains(string(b), "name") || safe.State != "conflict" {
			t.Fatal(string(b), e)
		}
		safe.Conflicts[0].Text = "mutated"
		safe.PendingReturn.CanRetry = false
		if v.Conflicts[0].Text != path || v.Conflicts[0].Home != path || !v.PendingReturn.CanRetry {
			t.Fatal("modified display snapshot")
		}
	}
}
func TestEmptyBuildTargetRejectsNetwork(t *testing.T) {
	t.Setenv("OLIVER_ACCTS_SERVER_URL", "")
	old := DefaultServerURL
	DefaultServerURL = ""
	defer func() { DefaultServerURL = old }()
	c := loadCore(t.TempDir(), "", []string{t.TempDir()})
	if !c.unconfirmedServer || c.cfg.PortalURL != "" {
		t.Fatal(c.cfg)
	}
	if _, e := NewUpdateSource(c.stateDir); e == nil {
		t.Fatal("unconfirmed update")
	}
	if _, _, e := c.reports.config(); e == nil {
		t.Fatal("unconfirmed feedback")
	}
	if _, e := c.dispatch(t.Context(), "login_at_server", []byte(`{"username":"a","password":"b","serverUrl":"http://localhost"}`)); e == nil {
		t.Fatal("accepted http")
	}
	wantAbsent(t, c.configPath())
	wantAbsent(t, c.tokenPath)
}
func TestSelectedServerPersistence(t *testing.T) {
	c, _ := newTestCore(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/v1/login":
			fmt.Fprint(w, `{"tenantId":"tenant","deviceId":"device","token":"fixture"}`)
		case "/agent/v1/state":
			fmt.Fprint(w, `{"tenantId":"tenant","deviceId":"device","grants":[]}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	ca := filepath.Join(c.stateDir, "fixture.pem")
	writeTestFile(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	c.cfg.CAPath = ca
	params, _ := json.Marshal(map[string]string{"username": "user", "password": "fixture", "serverUrl": srv.URL})
	if _, err := c.dispatch(t.Context(), "login_at_server", params); err != nil {
		t.Fatal(err)
	}
	next := loadCore(c.stateDir, "", nil)
	if next.cfg.BindingID == "" || next.cfg.DeviceID != "device" || next.cfg.ServerURL != srv.URL || next.cfg.PortalURL != srv.URL+"/" {
		t.Fatal(next.cfg)
	}
	if _, e := c.dispatch(t.Context(), "login_at_server", params); e == nil {
		t.Fatal("overwrote active binding")
	}
}
func TestConditionalMutationsRejectStaleConfirmation(t *testing.T) {
	c, _ := newTestCore(t)
	snap := c.snapshot(nil)
	c.cfg.BindingID = "new-login"
	for _, m := range []string{"stop_hosting_if_match", "retry_pending_return_if_match", "update_preferences_if_match", "logout_if_match", "return_if_match", "switch_account_if_match", "set_codex_homes_if_match"} {
		raw, _ := json.Marshal(map[string]string{"expectedVersion": snap.Version})
		if _, e := c.dispatch(t.Context(), m, raw); !errors.Is(e, errStaleConfirmation) {
			t.Fatal(m, e)
		}
	}
	c.cfg.CodexHomes = append(c.cfg.CodexHomes, t.TempDir())
	raw, _ := json.Marshal(map[string]string{"expectedVersion": snap.HomesVersion})
	if _, e := c.dispatch(t.Context(), "set_codex_homes_if_match", raw); !errors.Is(e, errStaleConfirmation) {
		t.Fatal(e)
	}
	wantAbsent(t, filepath.Join(c.stateDir, "lifecycle.json"))
}
func TestMissingVolumeStopsAllHomeLocks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix volume layout")
	}
	first := filepath.Join(t.TempDir(), "home")
	missing := filepath.Join("/Volumes", "missing-accts-test-"+filepath.Base(t.TempDir()), "home")
	if e := (homeLocks{}).acquire([]string{first, missing}); e == nil || !strings.Contains(e.Error(), "未挂载") {
		t.Fatal(e)
	}
	wantAbsent(t, first)
}
func TestV1RefusalDoesNotConfirm(t *testing.T) {
	c, h := managedShare(t, "")
	d := c.daemon
	d.Desktop = NewDesktopManager(&controlledDesktop{refuse: true})
	before := readTestFile(t, filepath.Join(h, "auth.json"))
	if ack := d.wipe(hub.ServerMessage{GrantID: "g", AccountID: "account"}); ack.Wiped || ack.Error == "" {
		t.Fatal(ack)
	}
	d.handleHeartbeatAckLocked(hub.ServerMessage{})
	if _, e := d.wipeForReturn(42); e == nil {
		t.Fatal("ignored desktop refusal")
	}
	if d.state.ReturnWiped || d.state.GrantID != "g" || d.state.PendingWipeAck != nil {
		t.Fatal("cleared state after refusal")
	}
	wantFile(t, filepath.Join(h, "auth.json"), before)
}
func TestV1CleanupPersistsReceipt(t *testing.T) {
	c, h := managedShare(t, "")
	d := c.daemon
	if ack := d.wipe(hub.ServerMessage{GrantID: "g", AccountID: "account", Generation: 42}); !ack.Wiped {
		t.Fatal(ack)
	}
	fresh := NewDaemon("", nil, c.stateDir, []string{h})
	p := fresh.CurrentState().PendingWipeAck
	if p == nil || p.GrantID != "g" || p.Generation != 42 || p.Type != "wipe_ack" {
		t.Fatal(p)
	}
}
func TestV1CleanupDiskFailureKeepsGrant(t *testing.T) {
	c, _ := managedShare(t, "")
	d := c.daemon
	if err := os.Mkdir(d.stateFilePath(), 0700); err != nil {
		t.Fatal(err)
	}
	if ack := d.wipe(hub.ServerMessage{GrantID: "g"}); ack.Wiped || ack.Error == "" || d.state.GrantID != "g" {
		t.Fatal(ack)
	}
}
func TestV1StoreChangeBlocksOverwrite(t *testing.T) {
	c, h := managedShare(t, "")
	cfg := filepath.Join(h, "config.toml")
	const keyring = "cli_auth_credentials_store = 'keyring'\n"
	writeTestFile(t, cfg, keyring)
	if e := preflightHomes(c.daemon.Writer.Homes); e == nil {
		t.Fatal("accepted changed store")
	}
	wantFile(t, cfg, keyring)
}
func TestUnknownRenewalRequiresVerifiedBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.pem")
	_, live, e := LoadOrCreateIdentity(path, true)
	if e != nil {
		t.Fatal(e)
	}
	_, fp, e := LoadOrCreateIdentity(path+".pending", true)
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/state" || len(r.TLS.PeerCertificates) != 1 || certFingerprint(tls.Certificate{Certificate: [][]byte{r.TLS.PeerCertificates[0].Raw}}) != fp {
			t.Error("not using candidate")
			w.WriteHeader(403)
			return
		}
		fmt.Fprint(w, `{"deviceId":"dev","tenantId":"tenant","grants":[]}`)
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	defer srv.Close()
	for _, tenant := range []string{"different", "tenant"} {
		saveFixture(t, path+".pending.json", renewal{"op", "maybe_submitted", srv.URL, fp, live, "dev", tenant})
		got, e := renewBound(t.Context(), srv.URL, srv.Client(), path, "dev", tenant)
		if tenant == "different" {
			if !errors.Is(e, errRenewUnknown) {
				t.Fatal(e)
			}
			if _, v, _ := LoadOrCreateIdentity(path, false); v != live {
				t.Fatal("wrong tenant published")
			}
		} else if e != nil || got != fp {
			t.Fatal(got, e)
		}
	}
	wantAbsent(t, path+".pending")
	wantAbsent(t, path+".pending.json")
}
func TestCloudInventoryUnknownAndDesktopName(t *testing.T) {
	rows := components(LocalSnapshot{InventoryStatus: "not_probed"})
	for _, row := range rows {
		if row.State != "unknown" {
			t.Fatal(row)
		}
	}
	rows = components(LocalSnapshot{AppInfo: store.AppInfo{DesktopAppName: "Codex"}})
	if rows[1].Title != "Codex 桌面端" {
		t.Fatal(rows)
	}
}

func TestFirstOfflineReturnIntentSurvivesRestart(t *testing.T) {
	c, h := newTestCore(t)
	c.cfg.ServerURL = "https://gateway.invalid"
	saveFixture(t, c.configPath(), c.cfg)
	c.daemon.state = LocalState{Mode: "share", GrantID: "fixture", AccountID: "account", OfflineWiped: true}
	saveFixture(t, c.daemon.stateFilePath(), c.daemon.state)
	locked, release, e := LockCLI(c.stateDir, "", []string{h})
	if e != nil {
		t.Fatal(e)
	}
	defer release()
	if err := locked.ReturnCLI(t.Context(), "", "", false); err == nil {
		t.Fatal("expected missing identity")
	}
	l, e := loadLifecycle(c.stateDir)
	if e != nil || l.PendingReturn == nil || l.PendingReturn.Stage != "awaiting_identity" || l.PendingReturn.GrantID != "fixture" {
		t.Fatal(l, e)
	}
}
func TestPreparedRenewalNeverPublishesWithoutVerification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.pem")
	_, live, e := LoadOrCreateIdentity(path, true)
	if e != nil {
		t.Fatal(e)
	}
	_, candidate, e := LoadOrCreateIdentity(path+".pending", true)
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true,"fingerprint":"wrong"}`)
	}))
	defer srv.Close()
	saveFixture(t, path+".pending.json", renewal{"op", "prepared", srv.URL, candidate, live, "", ""})
	if _, e := RenewIdentity(t.Context(), srv.URL, srv.Client(), path); !errors.Is(e, errRenewUnknown) {
		t.Fatal(e)
	}
	if info := InspectIdentity(path); info.Fingerprint != live || info.RenewalStage != "maybe_submitted" {
		t.Fatal(info)
	}
	if _, next, e := LoadOrCreateIdentity(path+".pending", false); e != nil || next == candidate {
		t.Fatal(e)
	}
}

func TestRenewalDialFailureIsRetryable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.pem")
	_, live, e := LoadOrCreateIdentity(path, true)
	if e != nil {
		t.Fatal(e)
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
	}}}
	var last string
	for range 2 {
		if _, e := RenewIdentity(t.Context(), "https://gateway.invalid", hc, path); e == nil {
			t.Fatal("unexpected success")
		}
		info := InspectIdentity(path)
		if info.Fingerprint != live || info.HasPendingRenew || info.RenewalStage != "prepared" {
			t.Fatal(info)
		}
		_, next, e := LoadOrCreateIdentity(path+".pending", false)
		if e != nil || next == last {
			t.Fatal("prepared candidate blocked retry", e)
		}
		last = next
	}
}

func TestDedicatedDirectoryVersionConflict(t *testing.T) {
	c, _ := newTestCore(t)
	snap := c.snapshot(nil)
	raw, _ := json.Marshal(map[string]any{"usageDedicatedHomes": c.cfg.CodexHomes, "expectedVersion": snap.HomesVersion})
	if _, err := c.dispatch(t.Context(), "update_preferences_if_match", raw); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(map[string]any{"usageDedicatedHomes": []string{}, "expectedVersion": snap.HomesVersion})
	if _, err := c.dispatch(t.Context(), "update_preferences_if_match", raw); !errors.Is(err, errStaleConfirmation) || len(c.cfg.UsageDedicatedHomes) != 1 {
		t.Fatal(err)
	}
}

func TestHomeSaveErrorExplainsStoppedState(t *testing.T) {
	c, home := newTestCore(t)
	defer c.locks.release()
	if err := os.Mkdir(c.configPath(), 0700); err != nil {
		t.Fatal(err)
	}
	stopped := false
	c.daemonCancel = func() { stopped = true }
	raw, _ := json.Marshal(map[string]any{"homes": []string{home, t.TempDir()}})
	_, err := c.dispatch(t.Context(), "update_codex_homes", raw)
	if !stopped || err == nil || !strings.Contains(err.Error(), "托管已停止") || !strings.Contains(err.Error(), "账号页") || strings.Contains(err.Error(), home) || len(c.cfg.CodexHomes) != 1 {
		t.Fatal(stopped, err)
	}
}

func TestDesktopProbeReadsChangedCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, v := range []string{"first", "second"} {
		if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\necho codex-cli "+v+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		rows, at := ProbeDesktopComponents()
		if at == "" || rows[0].Version != v {
			t.Fatal(rows, at)
		}
	}
}
