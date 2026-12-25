package agent_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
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

type simulatedApp struct {
	running, refuse, failOpen atomic.Bool
	cannotAsk                 atomic.Bool // like ChatGPT for Windows, about running tasks
	quits, opens              atomic.Int32
	quitting                  atomic.Int64 // how long it takes to quit
}

func (a *simulatedApp) StopRunning(interrupt bool) ([]agent.DesktopApp, error) {
	if !a.running.Load() {
		return nil, nil
	}
	if a.cannotAsk.Load() && !interrupt {
		return nil, errors.New("a task may be running")
	}
	a.quits.Add(1)
	if a.refuse.Load() {
		return nil, errors.New("user cancelled")
	}
	time.Sleep(time.Duration(a.quitting.Load()))
	a.running.Store(false)
	return []agent.DesktopApp{{Path: "/Applications/ChatGPT.app", Name: "ChatGPT"}}, nil
}
func (a *simulatedApp) Relaunch(apps []agent.DesktopApp) error {
	if len(apps) != 1 || apps[0].Path != "/Applications/ChatGPT.app" {
		return errors.New("wrong app")
	}
	if a.failOpen.Load() {
		a.opens.Add(1)
		return errors.New("launch failed")
	}
	a.running.Store(true)
	a.opens.Add(1) // last, a test that sees it may already close the app again
	return nil
}

func TestLifecycleGatewayInteractiveRestartStop(t *testing.T) { runLifecycleGateway(t, "closed") }
func TestLifecycleGatewayLiveReplacement(t *testing.T)        { runLifecycleGateway(t, "running") }
func TestLifecycleGatewayAccountDeleted(t *testing.T)         { runLifecycleGateway(t, "delete") }
func TestLifecycleGatewayLiveRecall(t *testing.T)             { runLifecycleGateway(t, "recall") }
func TestLifecycleGatewayDeviceRevoked(t *testing.T)          { runLifecycleGateway(t, "device_revoked") }
func TestLifecycleGatewayRefusal(t *testing.T)                { runLifecycleGateway(t, "refuse") }
func TestLifecycleGatewayRetryOpen(t *testing.T)              { runLifecycleGateway(t, "open_failed") }
func TestLifecycleGatewayUnattendedResume(t *testing.T)       { runLifecycleGateway(t, "resume") }
func TestLifecycleGatewayStartAssignedShare(t *testing.T)     { runLifecycleGateway(t, "assigned") }

func runLifecycleGateway(t *testing.T, scenario string) {
	app := &simulatedApp{}
	app.running.Store(scenario != "closed")
	app.refuse.Store(scenario == "refuse")
	app.failOpen.Store(scenario == "open_failed")
	app.cannotAsk.Store(true)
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
	defer srv.Wait()
	defer ts.Close()
	defer srv.Shutdown()
	aid, _, _, err := db.UpsertAccount(store.AccountUpsertInput{Label: "fixture", ChatGPTAccountID: "cg", ChatGPTUserID: "user", ATExpiresAt: time.Now().Add(time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "fixture-at", RefreshToken: "fixture-rt", ChatGPTAccountID: "cg"}})
	if err != nil {
		t.Fatal(err)
	}
	mode := &store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: aid}
	if scenario == "assigned" {
		mode = &store.TenantModeConfig{AccessMode: store.AccessPoolFree}
	}
	tenant, err := db.CreateTenant(store.TenantInput{Name: "Fixture", Username: "manual", Password: "password-managed-1", MaxDevices: 2, Mode: mode}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OLIVER_ACCTS_SERVER_URL", ts.URL)
	t.Setenv("OLIVER_ACCTS_CA", writeCertPEM(t, ts))
	home, dir := t.TempDir(), t.TempDir()
	auth := filepath.Join(home, "auth.json")
	var core *agent.Core
	var slept atomic.Bool
	now := func() time.Time {
		if slept.Load() {
			return time.Now().Add(time.Hour)
		}
		return time.Now()
	}
	start := func() {
		core, err = agent.NewCore(dir, []string{home})
		if err != nil {
			t.Fatal(err)
		}
		core.DesktopRunning = app.running.Load
		core.Desktop = agent.NewDesktopManager(app)
		core.HostMode = "background"
		core.Now, core.NowMono, core.Steady = now, now, now
		core.AskFirst = 0 // This is about what follows without an answer.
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
	var assigned string
	if scenario == "assigned" {
		// The portal assigned a share and a previous stop left it on standby.
		// The idle Mac reads this list before the session helper starts.
		g, _, err := db.CreateShareGrant(aid, id, "", 60, "platform")
		if err != nil {
			t.Fatal(err)
		}
		assigned = g.ID
		if err := db.StopDispatch(id); err != nil {
			t.Fatal(err)
		}
		s = agent.InspectCloud(t.Context(), dir, []string{home})
		if s.TenantAccessMode != store.AccessPoolFree || len(s.CloudGrants) != 1 || s.CloudGrants[0].Status != store.GrantStatusStandby ||
			len(s.View.SwitcherItems) != 1 || s.View.SwitcherItems[0].TargetID != assigned || len(s.View.PrimaryActions) != 1 || s.View.PrimaryActions[0].Label != "开启托管" {
			t.Fatal("expected a single assigned standby share and the start action", s.View.PrimaryActions, s.CloudListHint)
		}
	}
	call("set_hosting_intent", `{"intent":"auto"}`)
	if _, err := os.Stat(auth); !os.IsNotExist(err) {
		t.Fatal("intent alone wrote a login")
	}
	if scenario == "assigned" {
		var action struct {
			ID     string
			Params json.RawMessage
		}
		wire, err := json.Marshal(s.View.PrimaryActions[0])
		if err != nil || json.Unmarshal(wire, &action) != nil {
			t.Fatal("invalid start action")
		}
		call(action.ID, string(action.Params))
	} else {
		call("connect", "")
	}
	eventually := func(desc string, ok func() bool) {
		t.Helper()
		limit := time.Now().Add(5 * time.Second)
		for time.Now().Before(limit) {
			s = core.Snapshot()
			if ok() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s: phase=%s, state=%s, active=%s, errors=%s, quit=%d, open=%d", desc, s.Lifecycle.DesktopPhase, s.ConnectionState, s.ActiveAccount.Source, s.LastError, app.quits.Load(), app.opens.Load())
	}
	if scenario == "refuse" {
		eventually("waiting for manual exit", func() bool { return s.Lifecycle.DesktopPhase == "waiting_install" && !h.IsOnline(id) })
		if _, err := os.Stat(auth); !os.IsNotExist(err) || len(s.Lifecycle.Conflicts) > 0 {
			t.Fatal("refused quit changed login or persisted conflict")
		}
		app.running.Store(false)
	}
	if scenario == "open_failed" {
		eventually("launch failed", func() bool { return s.Lifecycle.DesktopPhase == "open_failed" })
		app.failOpen.Store(false)
		call("retry_desktop", "")
		eventually("opened original app", func() bool { return app.opens.Load() == 2 && app.running.Load() })
		if app.quits.Load() != 1 {
			t.Fatal("repeat install on launch retry")
		}
	}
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
	if assigned != "" && grant != assigned {
		t.Fatal("start did not activate the displayed grant")
	}
	if scenario == "delete" || scenario == "recall" || scenario == "device_revoked" {
		eventually("first account visible", func() bool {
			return len(s.View.SwitcherItems) == 1 && s.View.SwitcherItems[0].TargetID == grant && s.View.SwitcherItems[0].IsActive
		})
		post := cleanupAdmin(t, ts)
		if scenario == "device_revoked" {
			post("/api/devices/"+id+"/revoke", `{}`)
			eventually("device revocation clears every cloud row", func() bool {
				return s.ConnectionState == "revoked" && s.OfflineWiped && len(s.CloudGrants) == 0 && len(s.View.SwitcherItems) == 0
			})
			return
		}
		if scenario == "delete" {
			p, err := db.PreviewAccountDeletion(aid)
			if err != nil {
				t.Fatal(err)
			}
			post("/api/accounts/"+aid+"/deletion", `{"impactVersion":"`+p.ImpactVersion+`","revokeUpstream":false}`)
		} else {
			post("/api/grants/"+grant+"/release", `{}`)
		}
		eventually("recalled account removed after cleanup", func() bool {
			return s.OfflineWiped && s.ConnectionState == "disconnected" && s.Lifecycle.DesktopPhase == "" &&
				len(s.CloudGrants) == 0 && len(s.View.SwitcherItems) == 0
		})
		if s.Grant.GrantID != grant || s.ActiveAccount.Source == "cloud" {
			t.Fatal("lost the recovery record or kept a recalled grant active")
		}
		if _, err := os.Stat(auth); !os.IsNotExist(err) {
			t.Fatal("recall did not clear the managed login")
		}
		local := agent.InspectLocal(dir, []string{home})
		remote := agent.InspectCloud(t.Context(), dir, []string{home})
		if len(local.View.SwitcherItems) != 0 || len(remote.View.SwitcherItems) != 0 || remote.CloudListHint != "" {
			t.Fatal("idle inspection resurrected the recalled account")
		}
		return
	}
	if scenario == "refuse" && (app.opens.Load() != 0 || app.quits.Load() != 1) {
		t.Fatal("manually closed app relaunched")
	}
	if scenario == "running" {
		eventually("initial restart", func() bool { return app.opens.Load() == 1 && app.running.Load() })
		active, err := db.GetActiveGrantForDevice(id)
		if err != nil || active == nil {
			t.Fatal("no active grant", err)
		}
		seq := h.Current(id).Seq
		if err = db.ExtendShareGrant(grant, active.EndsAt+3600); err != nil {
			t.Fatal(err)
		}
		sched.PushCurrentStateToDevice(id)
		eventually("renewal", func() bool { return h.Current(id).Activated && h.Current(id).Seq > seq && s.Grant.DeviceSeq > seq })
		if app.quits.Load() != 1 || app.opens.Load() != 1 || s.Grant.GrantID != grant {
			t.Fatal("renewal restarted the desktop")
		}
		other, _, _, err := db.UpsertAccount(store.AccountUpsertInput{Label: "second", ChatGPTAccountID: "cg2", ChatGPTUserID: "user2", ATExpiresAt: time.Now().Add(time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "fixture-at-2", RefreshToken: "fixture-rt-2", ChatGPTAccountID: "cg2"}})
		if err != nil {
			t.Fatal(err)
		}
		if err = db.UpdateTenant(tenant, store.TenantInput{Name: "Fixture", MaxDevices: 2, Status: "active", Mode: &store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: other}}, "platform"); err != nil {
			t.Fatal(err)
		}
		sched.SyncTenantDevices(t.Context(), tenant)
		g, err := db.GetActiveGrantForDevice(id)
		if err != nil || g == nil || g.AccountID != other || g.ID == grant {
			t.Fatal("rotation not set up", err)
		}
		eventually("replacement", func() bool {
			return s.Grant.GrantID == g.ID && s.ActiveAccount.Source == "cloud" && h.Current(id).Activated && app.opens.Load() == 2 &&
				len(s.View.SwitcherItems) == 1 && s.View.SwitcherItems[0].TargetID == g.ID && s.View.SwitcherItems[0].IsActive
		})
		if b, e := readLive(auth); e != nil || !bytes.Contains(b, []byte("fixture-at-2")) || app.quits.Load() != 2 {
			t.Fatal("rotated grant was not installed exactly once")
		}
		if !h.Send(id, hub.ServerMessage{Type: "grants_updated"}) {
			t.Fatal("list notification rejected")
		}
		call("switch_account", fmt.Sprintf(`{"source":"cloud","id":"%s"}`, g.ID))
		if app.quits.Load() != 2 || app.opens.Load() != 2 {
			t.Fatal("same account click restarted app")
		}
		app.refuse.Store(true)
		stop := call("stop_hosting", `{"opId":"blocked-stop"}`).(agent.StopResult)
		if stop.LocalCleaned || stop.PendingReturn == nil || h.IsOnline(id) || stop.Snapshot.Lifecycle.DesktopPhase != "waiting_cleanup" {
			t.Fatal("refusal reported a successful cleanup")
		}
		if _, err := os.Stat(auth); err != nil {
			t.Fatal("modified file on refusal")
		}
		eventually("portal separates presence from local cleanup", func() bool {
			snap, e := db.BuildSnapshot("tenant", tenant, h.IsOnline)
			return e == nil && len(snap.Devices) == 1 && snap.Devices[0].Online && !snap.Devices[0].Hosting && snap.Devices[0].LocalState == "stopped_cleanup"
		})
		app.running.Store(false)
		eventually("manual exit finishes stop", func() bool { return s.Lifecycle.PendingReturn == nil && s.Lifecycle.DesktopPhase == "" })
		eventually("portal reports completed cleanup", func() bool {
			snap, e := db.BuildSnapshot("tenant", tenant, h.IsOnline)
			return e == nil && len(snap.Devices) == 1 && snap.Devices[0].LocalState == "clean"
		})
		if _, err := os.Stat(auth); !os.IsNotExist(err) || app.opens.Load() != 2 {
			t.Fatal("manual exit was undone")
		}
		return
	}
	// Hosting that resumes by itself finds the user at work in ChatGPT with
	// their own login. It may only be restarted once they agree.
	unattended := func(resume func()) {
		t.Helper()
		quits, opens := app.quits.Load(), app.opens.Load()
		app.running.Store(true)
		resume()
		eventually("resume waits for the user", func() bool { return s.Lifecycle.DesktopPhase == "waiting_install" })
		if _, err := os.Stat(auth); !os.IsNotExist(err) || app.quits.Load() != quits {
			t.Fatal("resume interrupted the desktop")
		}
		call("retry_desktop", "")
		wait()
		eventually("restart after the click", func() bool { return app.opens.Load() == opens+1 && app.running.Load() })
	}
	if scenario == "resume" {
		eventually("initial restart", func() bool { return app.opens.Load() == 1 })
		app.running.Store(false)
		slept.Store(true)
		eventually("temporary cleanup", func() bool { return s.OfflineWiped })
		unattended(func() {})
	}
	app.running.Store(false)
	if err := core.ShutdownLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(auth); !os.IsNotExist(err) {
		t.Fatal("shutdown retained share")
	}
	if scenario == "resume" {
		unattended(start)
	} else {
		start()
		wait()
	}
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
	if scenario != "assigned" {
		return
	}
	// Choosing the account again also turns hosting back on, but only if the
	// confirmation still matches what this computer shows.
	choose := func(version, intent string) error {
		raw, _ := json.Marshal(map[string]string{"expectedVersion": version, "source": "cloud", "id": assigned, "hostingIntent": intent})
		_, err := core.Call(t.Context(), "switch_account_if_match", raw)
		return err
	}
	// An idle Mac confirms the version read before its helper process starts.
	inspected := agent.InspectCloud(t.Context(), dir, []string{home}).Version
	if err := core.ShutdownLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
	start()
	current := core.Snapshot().Version
	if inspected == "" || inspected != current {
		t.Fatalf("inspected version %q, running version %q", inspected, current)
	}
	for _, c := range [][2]string{{"stale", "auto"}, {current, ""}, {current, "stopped"}} {
		if err := choose(c[0], c[1]); err == nil || core.Snapshot().Lifecycle.Intent != "stopped" {
			t.Fatalf("version %q with intent %q started hosting: %v", c[0], c[1], err)
		}
	}
	if err := choose(current, "auto"); err != nil {
		t.Fatal(err)
	}
	wait()
	if s.Grant.GrantID != assigned || s.Lifecycle.Intent != "auto" {
		t.Fatal("the chosen account did not resume", s.Grant.GrantID, s.Lifecycle.Intent)
	}
}
