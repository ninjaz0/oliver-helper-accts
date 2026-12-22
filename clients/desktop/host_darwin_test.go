package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type fakeService struct {
	state                    string
	registrations, removals  int
	onRegister, onUnregister func()
}

func (f *fakeService) status() string  { return f.state }
func (f *fakeService) settings() error { return nil }
func (f *fakeService) register() error {
	f.registrations++
	f.state = "enabled"
	if f.onRegister != nil {
		f.onRegister()
	}
	return nil
}
func (f *fakeService) unregister() error {
	f.removals++
	if f.onUnregister != nil {
		f.onUnregister()
	}
	f.state = "notRegistered"
	return nil
}
func testHost(dir string, f serviceManager) *macHost {
	h := &macHost{dir: dir, service: f, ready: make(chan struct{})}
	close(h.ready)
	h.refresh()
	return h
}
func localServer(t *testing.T, dir, mode string) (*agent.LocalIPCServer, context.CancelFunc, chan struct{}) {
	t.Helper()
	srv, err := agent.NewLocalIPCServer(dir, "", "", []string{filepath.Join(dir, "home")})
	if err != nil {
		t.Fatal(err)
	}
	srv.HostMode = mode
	srv.DesktopRunning = func() bool { return false }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ctx); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("server did not exit")
		}
	})
	wait, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	if err := srv.WaitReady(wait); err != nil {
		t.Fatal(err)
	}
	return srv, cancel, done
}
func TestMacServiceTransitionAndTwoViewers(t *testing.T) {
	for _, status := range []string{"notRegistered", "unconfirmed"} {
		t.Run(status, func(t *testing.T) { testMacServiceTransition(t, status) })
	}
}

func testMacServiceTransition(t *testing.T, status string) {
	dir := t.TempDir()
	ctx := t.Context()
	f := &fakeService{state: status}
	h := testHost(dir, f)
	if bg := h.background(); !bg.Supported || bg.Enabled || bg.SystemStatus != status || f.registrations != 0 {
		t.Fatalf("unexpected initial state: %+v", bg)
	}
	_, _, done := localServer(t, dir, "session")
	h.childDone = done
	if err := h.attach(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if !h.client.hello.Egress {
		t.Fatal("the Core does not say that it observes exit addresses")
	}
	var err error
	h.parent, err = dialIPC(ctx, agent.DefaultSocketPath(dir), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	var srv *agent.LocalIPCServer
	var stop context.CancelFunc
	f.onRegister = func() {
		select {
		case <-done:
		default:
			t.Fatal("registered before session exited")
		}
		if h.background().Connected || h.background().StatusText == "后台已运行" {
			t.Fatal("premature ready")
		}
		srv, stop, _ = localServer(t, dir, "background")
	}
	bg, err := h.setBackground(ctx, true)
	if err != nil || !bg.Connected || bg.Kind != "service" || bg.StatusText != "后台已运行" || f.registrations != 1 {
		t.Fatalf("%+v %v", bg, err)
	}
	second := testHost(dir, f)
	if err := second.attach(ctx, 0); err != nil {
		t.Fatal(err)
	}
	h.detach()
	if release, err := agent.AcquireStateLock(dir); err == nil {
		release()
		t.Fatal("UI quit released service lock")
	}
	if _, err := second.Call(ctx, "update_preferences", json.RawMessage(`{"theme":"dark"}`)); err != nil {
		t.Fatal(err)
	}
	if srv.Snapshot().Config.Theme != "dark" {
		t.Fatal("second viewer lost connection")
	}
	second.client.conn.Close()
	<-second.client.done
	second.reconnect(ctx)
	if !second.background().Connected {
		t.Fatal("failed reconnect")
	}
	f.state = "requiresApproval"
	for range 3 {
		second.reconnect(ctx)
	}
	if f.registrations != 1 || !second.background().NeedsApprovalAction {
		t.Fatal("silently re-registered")
	}
	f.state = "enabled"
	f.onUnregister = func() {
		snap := srv.Snapshot()
		if snap.Lifecycle.Intent != "stopped" || snap.View.Lifecycle.StopProgress != "done" {
			t.Fatal("early unregister")
		}
		stop()
	}
	if bg, err := second.setBackground(ctx, false); err != nil || f.removals != 1 || bg.Exit == nil || !bg.Exit.LocalCleaned || bg.Exit.SystemStatus != "disabled" {
		t.Fatal("stop", err, f.removals)
	}
}
func TestMacFailedStopKeepsService(t *testing.T) {
	dir := t.TempDir()
	srv, _, _ := localServer(t, dir, "background")
	f := &fakeService{state: "enabled"}
	h := testHost(dir, f)
	if err := h.attach(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".accts-managed.json"), []byte("unknown"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.setBackground(t.Context(), false); err == nil || f.removals != 0 || srv.Snapshot().Lifecycle.Intent != "stopped" {
		t.Fatal("unsafe unregister")
	}
}

// Exit addresses are observed by the Core if there is one that can, and by a
// helper otherwise. Neither happens while nobody is signed in.
func TestMacObservesExitAddresses(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	h := testHost(dir, &fakeService{state: "notRegistered"})
	h.helper = testAgent(t)
	step := func(enrolled bool, want string) {
		t.Helper()
		h.mu.Lock()
		h.snap.Enrolled = enrolled
		h.mu.Unlock()
		h.followEgress(time.Now())
		if strings.HasSuffix(want, "-") {
			h.egress.wait(ctx)
			h.followEgress(time.Now())
		}
		waitNotes(t, dir, want)
	}
	step(false, "")
	step(true, "+")
	step(false, "+-")
	step(true, "+-+")
	h.client = &ipcClient{hello: agent.Hello{Egress: true}}
	step(true, "+-+-")
	h.client.hello.Egress = false // a service that an earlier version left running
	step(true, "+-+-+")
	h.client.hello.Egress = true
	step(true, "+-+-+-")
	h.client = nil
	step(true, "+-+-+-+")
	h.closed = true
	step(true, "+-+-+-+-")
}
func TestMacIncompatiblePeer(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", agent.DefaultSocketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var msg wireMessage
		if json.NewDecoder(c).Decode(&msg) == nil {
			_ = json.NewEncoder(c).Encode(wireMessage{ID: msg.ID, OK: true, Data: json.RawMessage(`{"protocolVersion":1}`)})
		}
	}()
	f := &fakeService{state: "enabled"}
	h := testHost(dir, f)
	h.reconnect(t.Context())
	if h.background().Connected || !h.Snapshot().View.Lifecycle.ReadOnly {
		t.Fatal("bad handshake accepted")
	}
	if _, err := h.setBackground(t.Context(), false); err == nil || f.removals != 0 {
		t.Fatal("read-only violation")
	}
	if _, err := h.Call(t.Context(), "export_diagnostics", nil); err != nil {
		t.Fatal(err)
	}
}

func TestMacUpdateHandoff(t *testing.T) {
	for _, scenario := range []string{"denied", "locked", "cancelled", "replaced", "reregistered", "signature", "rollback", "commit", "approval"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			app := filepath.Join(dir, "OliverACCTS.app")
			stage := filepath.Join(dir, ".OliverACCTS.app.staging-2147483647.app")
			for _, p := range []string{app, stage} {
				if err := os.Mkdir(p, 0700); err != nil {
					t.Fatal(err)
				}
			}
			old, newInode := installedInode(app), installedInode(stage)
			r := agent.UpdateRecord{App: app, Stage: stage, HelperPID: 2147483647, HostPID: 2147483646, Phase: "ready", RestoreService: true}
			if err := r.Save(dir); err != nil {
				t.Fatal(err)
			}
			f := &fakeService{state: "notRegistered"}
			if scenario == "denied" {
				f.state = "enabled"
			}
			if scenario == "locked" {
				release, err := agent.AcquireStateLock(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			in := installer{f, func(context.Context, string, string, string) error {
				if scenario == "reregistered" {
					f.state = "enabled"
				}
				if scenario == "signature" {
					return errHandoff
				}
				return nil
			}, func(path string) error {
				if scenario == "rollback" && installedInode(path) == newInode {
					return errHandoff
				}
				return nil
			}}
			if scenario == "cancelled" || scenario == "replaced" {
				if err := agent.ClearUpdateRecord(dir); err != nil {
					t.Fatal(err)
				}
				if scenario == "replaced" {
					next := r
					next.HostPID--
					if err := next.Save(dir); err != nil {
						t.Fatal(err)
					}
				}
				if in.finishReady(t.Context(), dir, r) == nil || installedInode(app) != old {
					t.Fatal("stale installer swapped the bundle")
				}
				return
			}
			err := in.finish(dir, app)
			if scenario != "commit" && scenario != "approval" {
				if err == nil || installedInode(app) != old {
					t.Fatal("old bundle was not preserved")
				}
				return
			}
			if err != nil || installedInode(app) != newInode || installedInode(stage) != old {
				t.Fatal("commit", err)
			}
			if scenario == "approval" {
				f.state = "requiresApproval"
			}
			if err := recoverUpdate(dir, app, f); err != nil {
				t.Fatal(err)
			}
			if err := recoverUpdate(dir, app, f); err != nil {
				t.Fatal(err)
			}
			if f.registrations != map[string]int{"commit": 1, "approval": 0}[scenario] {
				t.Fatal("wrong registration count")
			}
			if _, err := os.Stat(stage); !os.IsNotExist(err) {
				t.Fatal("backup retained after commit")
			}
		})
	}
}

// Exercise the actual bundled executable when running the packaging checks.
func TestBundledSession(t *testing.T) {
	helper := os.Getenv("ACCTS_TEST_BUNDLED_HELPER")
	if helper == "" {
		t.Skip("set ACCTS_TEST_BUNDLED_HELPER to run the bundle smoke test")
	}
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(dir, "home"))
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	h := &macHost{service: &fakeService{state: "notRegistered"}, helper: helper, dir: dir, ready: make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); _ = h.Run(ctx) }()
	if err := h.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	if bg := h.background(); bg.Kind != "none" || bg.Connected || bg.Enabled {
		t.Fatal(bg)
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatal("opening the UI started a writer")
	}
	if _, err := h.Call(ctx, "set_hosting_intent", json.RawMessage(`{"intent":"session"}`)); err != nil {
		t.Fatal(err)
	}
	if bg := h.background(); bg.Kind != "session" || !bg.Connected || bg.Enabled {
		t.Fatal(bg)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("session did not exit")
	}
	if release, err := agent.AcquireStateLock(dir); err != nil {
		t.Fatal(err)
	} else {
		release()
	}
}

func TestSessionCannotPromoteAnotherParentsChild(t *testing.T) {
	dir := t.TempDir()
	srv, _, _ := localServer(t, dir, "session")
	h := testHost(dir, &fakeService{state: "notRegistered"})
	if err := h.attach(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	// A previous child exited. The viewer has reconnected to another UI's child.
	done := make(chan struct{})
	close(done)
	h.parent = &ipcClient{hello: agent.Hello{PID: h.client.hello.PID + 1}, done: done}
	defer func() { h.parent = nil }()
	if _, err := h.setBackground(t.Context(), true); err != agent.ErrCoreLocked {
		t.Fatalf("stale parent authorized promotion: %v", err)
	}
	if srv.Snapshot().Lifecycle.Intent != "stopped" {
		t.Fatal("changed another session's intent")
	}
}

func TestSessionStopRequiresCleanup(t *testing.T) {
	dir := t.TempDir()
	localServer(t, dir, "session")
	h := testHost(dir, &fakeService{state: "notRegistered"})
	if err := h.attach(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	var err error
	h.parent, err = dialIPC(t.Context(), agent.DefaultSocketPath(dir), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "home", ".accts-managed.json"), []byte("unknown"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Call(t.Context(), "stop_hosting", nil); err == nil || h.stopID == "" || h.Snapshot().Lifecycle.StopProgress != "unconfirmed" {
		t.Fatal("unconfirmed stop reported success")
	}
}

func TestIPCReplySchema(t *testing.T) {
	for _, schema := range []int{0, agent.SnapshotSchemaVersion, agent.SnapshotSchemaVersion + 1} {
		s := agent.LocalSnapshot{SchemaVersion: schema}
		for method, value := range map[string]any{
			"get_snapshot":         s,
			"update_preferences":   s,
			"stop_hosting":         agent.StopResult{Snapshot: s, LocalCleaned: true},
			"retry_pending_return": agent.StopResult{Snapshot: s},
			"request_swap":         agent.SwapIPCResult{Snapshot: s},
		} {
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			got, err := decodeIPCResult(method, data)
			if schema != agent.SnapshotSchemaVersion {
				if err != errIncompatible || got != nil {
					t.Fatalf("%s accepted schema %d", method, schema)
				}
			} else if err != nil {
				t.Fatal(method, err)
			} else if method == "retry_pending_return" && got.(agent.StopResult).LocalCleaned {
				t.Fatal("incomplete cleanup reported as successful")
			}
		}
	}
}

// A login field is not a snapshot: decoding it as one closed the helper
// connection whenever the exclusive card asked for a code.
func TestIPCSecretReply(t *testing.T) {
	want := store.ExclusiveSecret{Value: "123456", ExpiresInMs: 9000}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decodeIPCResult("exclusive_secret", data); err != nil || got != want {
		t.Fatal("secret reply rejected", err)
	}
	for _, bad := range []string{`{}`, `[]`, `null`} {
		if got, err := decodeIPCResult("exclusive_secret", json.RawMessage(bad)); err != errIncompatible || got != nil {
			t.Fatal("malformed secret accepted", bad)
		}
	}
}

// Reading a login field through a helper from before 0.5.1 fails without
// dropping the connection that is still hosting.
func TestIPCOldHelperKeepsConnection(t *testing.T) {
	c := &ipcClient{hello: agent.Hello{SupportedMethods: []string{"get_snapshot"}}}
	for _, method := range []string{"exclusive_secret", "refresh_exclusive"} {
		if _, err := c.Call(t.Context(), method, nil); err == nil || err == errIncompatible {
			t.Fatal(method, err)
		}
	}
	if _, err := c.Call(t.Context(), "unknown", nil); err != errIncompatible {
		t.Fatal(err)
	}
}

func TestIPCRefreshesOldHelperExpiry(t *testing.T) {
	s := notifySnap("online")
	s.SchemaVersion = agent.SnapshotSchemaVersion
	s.Lifecycle.ProtocolVersion = 2
	s.ActiveAccount = agent.ActiveAccountRef{Source: "cloud", ID: "g"}
	s.Grant = agent.GrantSnapshot{GrantID: "g", Mode: "share", EndsAt: time.Now().Add(2 * time.Minute).Format(time.RFC3339)}
	s.CloudGrants = []store.DeviceGrantView{{ID: "g", Kind: "share", Status: "active"}}
	s.View.Notices = []agent.DesktopNotice{{ID: "helper_warning", Priority: 4}, {ID: "grant_expiring", Text: "当前账号即将到期，剩 2 分钟。"}}
	s.View.PrimaryActions = []agent.ActionButtonView{{ID: "custom_action"}}
	for method, payload := range map[string]any{
		"get_snapshot": s,
		"request_swap": agent.SwapIPCResult{Status: "pending", Snapshot: s},
		"stop_hosting": agent.StopResult{Snapshot: s},
	} {
		raw, _ := json.Marshal(payload)
		got, err := decodeIPCResult(method, raw)
		if err != nil {
			t.Fatal(method, err)
		}
		var actual agent.LocalSnapshot
		if method == "get_snapshot" {
			actual = got.(agent.LocalSnapshot)
		} else {
			b, err := json.Marshal(got)
			var wrapped agent.SwapIPCResult
			if err != nil || json.Unmarshal(b, &wrapped) != nil || method == "request_swap" && wrapped.Status != "pending" {
				t.Fatal("lost envelope", method, err)
			}
			actual = wrapped.Snapshot
		}
		v := actual.View
		if len(v.Notices) != 1 || v.Notices[0].ID != "helper_warning" || len(v.SwitcherItems) != 1 || v.SwitcherItems[0].Remaining != "长期有效" ||
			len(v.PrimaryActions) != 1 || v.PrimaryActions[0].ID != "custom_action" {
			t.Fatal(method, v.Notices, v.SwitcherItems, v.PrimaryActions)
		}
	}
	s.CloudGrants[0].EndsAt = time.Now().Add(45 * time.Minute).Format(time.RFC3339)
	refreshGrantDisplay(&s)
	if n := s.View.Notices; len(n) != 2 || n[0].ID != "helper_warning" || n[1].ID != "grant_expiring" ||
		n[1].Text != "当前授权即将到期，"+s.View.SwitcherItems[0].Remaining+"。" {
		t.Fatal("lost real expiry or changed helper warning", n)
	}
}

func TestMacEnableRequiresBackgroundHandshake(t *testing.T) {
	for _, mode := range []string{"offline", "session", "background"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			h := testHost(dir, &fakeService{state: "enabled"})
			defer h.detach()
			s := agent.LocalSnapshot{Lifecycle: agent.LifecycleSnapshot{Intent: "stopped"}}
			s.View = agent.BuildSnapshotView(s, time.Now())
			h.publish(pushEvent{"snapshot", s})
			ctx := t.Context()
			if mode == "offline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				time.AfterFunc(50*time.Millisecond, cancel)
			} else {
				localServer(t, dir, mode)
			}
			bg, err := h.setBackground(ctx, true)
			if mode == "background" {
				if err != nil || !bg.Enabled || !bg.Connected || h.Snapshot().Lifecycle.Intent != "auto" {
					t.Fatal("newly attached service did not resume", bg, err)
				}
			} else if err == nil || bg.StatusText == "后台已运行" {
				t.Fatal("unconfirmed background start reported success", bg)
			}
		})
	}
}

// keep_local after a conflict leaves an enabled background service with a
// stopped intent. 「开启托管」 or a cloud account must re-enable hosting instead
// of failing with 「请先明确开启托管并处理待办」.
func TestMacBackgroundStoppedChoiceEnablesHosting(t *testing.T) {
	dir := t.TempDir()
	srv, _, _ := localServer(t, dir, "background")
	h := testHost(dir, &fakeService{state: "enabled"})
	if err := h.attach(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	if srv.Snapshot().Lifecycle.Intent != "stopped" || !h.Snapshot().View.Lifecycle.CanEnableHosting {
		t.Fatal("fixture")
	}
	if _, err := h.Call(t.Context(), "connect", nil); err != nil && err.Error() == "请先明确开启托管并处理待办" {
		t.Fatal(err)
	}
	if srv.Snapshot().Lifecycle.Intent != "auto" {
		t.Fatalf("intent %q", srv.Snapshot().Lifecycle.Intent)
	}
}

// The confirmed form of the same choice must pass the version check first.
// Starting hosting beforehand would make the confirmed version stale.
func TestMacStoppedConfirmedChoiceEnablesHosting(t *testing.T) {
	dir := t.TempDir()
	srv, _, _ := localServer(t, dir, "background")
	h := testHost(dir, &fakeService{state: "enabled"})
	if err := h.attach(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	choose := func(version string) error {
		raw, _ := json.Marshal(map[string]string{"expectedVersion": version, "source": "cloud", "id": "g"})
		_, err := h.Call(t.Context(), "switch_account_if_match", raw)
		return err
	}
	if err := choose("stale"); err == nil || srv.Snapshot().Lifecycle.Intent != "stopped" {
		t.Fatal("a stale confirmation started hosting", err)
	}
	// The fixture is signed out, so the choice itself cannot complete.
	if err := choose(srv.Snapshot().Version); err == nil || strings.Contains(err.Error(), "操作冲突") {
		t.Fatal(err)
	}
	if srv.Snapshot().Lifecycle.Intent != "auto" {
		t.Fatalf("intent %q", srv.Snapshot().Lifecycle.Intent)
	}
}

func TestMacIdlePresenceUsesOnlyReadOnlyHelper(t *testing.T) {
	dir := t.TempDir()
	h := testHost(dir, &fakeService{state: "unconfirmed"})
	h.helper = filepath.Join(dir, "agent")
	s := agent.LocalSnapshot{SchemaVersion: agent.SnapshotSchemaVersion, Enrolled: true, CloudListHint: "loaded"}
	fixture, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n[ \"$1\" = inspect-cloud ] || exit 1\ncat <<'JSON'\n" + string(fixture) + "\nJSON\n"
	if err := os.WriteFile(h.helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	updates := make(chan agent.LocalSnapshot, 2)
	defer h.Subscribe(func(_ string, data any) { updates <- data.(agent.LocalSnapshot) })()
	tick := func(now time.Time) {
		h.op.Lock()
		defer h.op.Unlock()
		h.refreshIdlePresence(t.Context(), now)
	}
	now := time.Now()
	tick(now)
	if h.inspectSeq != 0 {
		t.Fatal("contacted the server while logged out")
	}
	s.CloudListHint = ""
	s.AppInfo.CodexCLIVersion = "fixture"
	s.CLIProbeStatus, s.InventoryAt, s.InventoryStatus = "ok", "now", "probed"
	h.snap = s
	for i := range 2 {
		tick(now)
		tick(now.Add(macIdleCheckInterval - time.Millisecond))
		select {
		case snapshot := <-updates:
			if snapshot.InventoryAt != "now" || snapshot.CLIProbeStatus != "ok" || snapshot.InventoryStatus != "probed" || snapshot.CloudListHint != "loaded" || snapshot.AppInfo.CodexCLIVersion != "fixture" || h.inspectSeq != uint64(i+1) || h.background().Connected {
				t.Fatal("idle presence started hosting or polled unexpectedly")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing cloud snapshot")
		}
		now = now.Add(macIdleCheckInterval)
	}
	h.op.Lock()
	h.client = &ipcClient{}
	h.op.Unlock()
	tick(now)
	if h.inspectSeq != 2 {
		t.Fatal("host polled while an agent was connected")
	}
}

func TestOfflineExportPreservesDisplay(t *testing.T) {
	h := testHost(t.TempDir(), &fakeService{state: "notRegistered"})
	h.snap.View.Lifecycle = agent.LifecycleView{State: "conflict", Conflicts: []agent.ConflictView{{Home: "/Volumes/ARCHIVE/.codex", Text: "/private/secret"}}}
	b, _, shell := newTestBridge(t)
	b.core = h
	for range 2 {
		v, err := h.Call(t.Context(), "export_diagnostics", nil)
		data, _ := json.Marshal(v)
		if err != nil || strings.ContainsAny(string(data), "/\\") {
			t.Fatal(err, string(data))
		}
		_, err = bcall(t, b, "export_diagnostics_file", "")
		if err != nil || strings.ContainsAny(string(shell.saved), "/\\") || !strings.Contains(string(shell.saved), "conflict") || h.Snapshot().View.Lifecycle.Conflicts[0].Home != "/Volumes/ARCHIVE/.codex" {
			t.Fatal(err, string(shell.saved))
		}
	}
}

func TestBusySnapshotAndCancelledWriter(t *testing.T) {
	h := testHost(t.TempDir(), &fakeService{state: "notRegistered"})
	h.snap.Version = "last"
	h.op.Lock()
	defer h.op.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	v, err := h.Call(ctx, "get_snapshot", nil)
	if err != nil || !v.(desktopSnapshot).Stale || !v.(desktopSnapshot).Busy || v.(desktopSnapshot).Version != "last" {
		t.Fatal(v, err)
	}
	if _, err = h.Call(ctx, "logout_if_match", nil); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	c := &ipcClient{}
	c.serial.Lock()
	defer c.serial.Unlock()
	ctx2, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	if _, err = c.request(ctx2, "logout_if_match", nil); err != context.DeadlineExceeded || c.seq != 0 {
		t.Fatal(err, c.seq)
	}
}

func TestOldPeerCannotDowngrade(t *testing.T) {
	h := testHost(t.TempDir(), &fakeService{state: "enabled"})
	h.client = &ipcClient{hello: agent.Hello{SupportedMethods: []string{"login", "logout", "voluntary_return", "switch_account", "update_codex_homes", "stop_hosting"}}}
	for _, m := range []string{"stop_hosting_if_match", "retry_pending_return_if_match", "login_at_server", "logout_if_match", "return_if_match", "switch_account_if_match", "set_codex_homes_if_match", "logout", "voluntary_return", "switch_account", "update_codex_homes"} {
		if _, err := h.Call(t.Context(), m, nil); err != errUpgradeHelper || h.client.seq != 0 || h.stopID != "" {
			t.Fatal(m, err)
		}
	}
}

type failingRegistration struct{ fakeService }

func (f *failingRegistration) register() error { f.registrations++; return errUnsupported }

func TestRecoveryFailureIsVisibleOnceWithoutReplaying(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "OliverACCTS.app")
	stage := filepath.Join(dir, ".OliverACCTS.app.staging-2147483647.app")
	r := agent.UpdateRecord{App: app, Stage: stage, HelperPID: 2147483647, HostPID: 2147483646, Phase: "committed", RestoreService: true}
	if err := r.Save(dir); err != nil {
		t.Fatal(err)
	}
	f := &failingRegistration{fakeService{state: "notRegistered"}}
	if err := recoverUpdate(dir, app, f); err != errRestoreRegistration {
		t.Fatal(err)
	}
	if err := recoverUpdate(dir, app, f); err != nil || f.registrations != 1 {
		t.Fatal(err)
	}
	for range 2 {
		core, err := newDesktopCore(dir, runtimeInfo{AppPath: app})
		if err != nil || !core.background().RestoreFailed {
			t.Fatal("missing recovery status", err)
		}
	}
}

func TestConditionalLogoutDoesNotStopOnConflict(t *testing.T) {
	dir := t.TempDir()
	srv, _, _ := localServer(t, dir, "background")
	f := &fakeService{state: "enabled"}
	h := testHost(dir, f)
	if err := h.attach(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	before := srv.Snapshot()
	if _, err := h.Call(t.Context(), "logout_if_match", json.RawMessage(`{"expectedVersion":"stale"}`)); err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Fatal(err)
	}
	after := srv.Snapshot()
	if after.Version != before.Version || after.Lifecycle.Epoch != before.Lifecycle.Epoch || f.removals != 0 || h.stopID != "" {
		t.Fatal("stale logout stopped hosting")
	}
}

func TestConditionalStopAndOldPreferencePeer(t *testing.T) {
	dir := t.TempDir()
	srv, _, _ := localServer(t, dir, "background")
	f := &fakeService{state: "enabled"}
	h := testHost(dir, f)
	if err := h.attach(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	before := srv.Snapshot()
	if _, err := h.Call(t.Context(), "stop_hosting_if_match", json.RawMessage(`{"expectedVersion":"old"}`)); err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Fatal(err)
	}
	if f.removals != 0 || h.stopID != "" || srv.Snapshot().Version != before.Version {
		t.Fatal("stale stop changed state")
	}
	raw := json.RawMessage(`{"expectedVersion":"old","usageDedicatedHomes":[]}`)
	if _, err := h.Call(t.Context(), "update_preferences_if_match", raw); err == nil {
		t.Fatal("ignored version")
	}
	h.client.hello.SupportedMethods = []string{"update_preferences", "stop_hosting"}
	h.refresh()
	q := quitChoices(h.background(), h.Snapshot())
	if len(q.Options) != 1 || q.Options[0].Choice != "ui_only" || !strings.Contains(q.Body, "升级") {
		t.Fatal(q)
	}
	if _, err := h.Call(t.Context(), "update_preferences_if_match", raw); err != nil {
		t.Fatal(err)
	}
}

func TestDisconnectedReadMarksCache(t *testing.T) {
	h := testHost(t.TempDir(), &fakeService{state: "unconfirmed"})
	v, err := h.Call(t.Context(), "get_snapshot", nil)
	if err != nil || !v.(desktopSnapshot).Cached {
		t.Fatal(v, err)
	}
}
