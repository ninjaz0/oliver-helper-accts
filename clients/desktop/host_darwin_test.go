package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	forgets                  int
	onRegister, onUnregister func()
	onForget                 func()
}

func (f *fakeService) status() string  { return f.state }
func (f *fakeService) settings() error { return nil }
func (f *fakeService) refusals() int   { return 0 }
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
func (f *fakeService) forget() error {
	f.forgets++
	f.state = "notRegistered"
	if f.onForget != nil {
		f.onForget()
	}
	return nil
}

// stateDir is a temporary directory for a core. Its usage worker is not waited
// for when it stops, and may still write there for a moment: the directory is
// removed until it stays away.
func stateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var err error
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
			if err = os.RemoveAll(dir); err == nil {
				time.Sleep(50 * time.Millisecond)
				if _, err = os.Stat(dir); os.IsNotExist(err) {
					return
				}
			}
		}
		t.Error("something still writes to the state of a stopped core:", err)
	})
	return dir
}

func testHost(dir string, f serviceManager) *macHost {
	h := &macHost{dir: dir, service: f, ready: make(chan struct{})}
	close(h.ready)
	h.refresh()
	return h
}
func localServer(t *testing.T, dir, mode string) (*agent.LocalIPCServer, context.CancelFunc, chan struct{}) {
	t.Helper()
	srv, err := agent.NewLocalIPCServer(dir, "", []string{filepath.Join(dir, "home")})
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
	dir := stateDir(t)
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
	dir := stateDir(t)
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
	if err := os.WriteFile(filepath.Join(home, ".accts-managed.json"), []byte(`{"managed_by":"another-program"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.setBackground(t.Context(), false); err == nil || f.removals != 0 || srv.Snapshot().Lifecycle.Intent != "stopped" {
		t.Fatal("unsafe unregister")
	}
}

// Exit addresses are observed by the Core if there is one that can, and by a
// helper otherwise. Neither happens while nobody is signed in.
func TestMacObservesExitAddresses(t *testing.T) {
	dir := stateDir(t)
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
	h.client = &ipcClient{}
	step(true, "+-+-")
	h.client = nil
	step(true, "+-+-+")
	h.closed = true
	step(true, "+-+-+-")
}
func TestMacIncompatiblePeer(t *testing.T) {
	dir := stateDir(t)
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

// Exercise the actual bundled executable when running the packaging checks.
func TestBundledSession(t *testing.T) {
	helper := os.Getenv("ACCTS_TEST_BUNDLED_HELPER")
	if helper == "" {
		t.Skip("set ACCTS_TEST_BUNDLED_HELPER to run the bundle smoke test")
	}
	dir := stateDir(t)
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
	dir := stateDir(t)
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
	dir := stateDir(t)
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
	if err := os.WriteFile(filepath.Join(dir, "home", ".accts-managed.json"), []byte(`{"managed_by":"another-program"}`), 0600); err != nil {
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

func TestMacEnableRequiresBackgroundHandshake(t *testing.T) {
	for _, mode := range []string{"offline", "session", "background"} {
		t.Run(mode, func(t *testing.T) {
			dir := stateDir(t)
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
	dir := stateDir(t)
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
	dir := stateDir(t)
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
	dir := stateDir(t)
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

func TestConditionalLogoutDoesNotStopOnConflict(t *testing.T) {
	dir := stateDir(t)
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

func TestConditionalStopAndPreferenceChecks(t *testing.T) {
	dir := stateDir(t)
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
	if _, err := h.Call(t.Context(), "update_preferences_if_match", raw); err != errUpgradeHelper {
		t.Fatal("missing version check must not fall back to an unconditional save", err)
	}
}

func TestDisconnectedReadMarksCache(t *testing.T) {
	h := testHost(t.TempDir(), &fakeService{state: "unconfirmed"})
	v, err := h.Call(t.Context(), "get_snapshot", nil)
	if err != nil || !v.(desktopSnapshot).Cached {
		t.Fatal(v, err)
	}
}

func TestOldPeerDeclinesIPConsentWithoutDisconnecting(t *testing.T) {
	c := &ipcClient{hello: agent.Hello{SupportedMethods: []string{"get_snapshot"}}}
	if _, err := c.Call(t.Context(), "ip_continue", nil); err != errUpgradeHelper || c.seq != 0 {
		t.Fatalf("missing optional method treated as a broken connection: %v", err)
	}
}

// The whole way through this program and the socket. Quitting waits for nothing
// that the shell or the process of the session has under way, and a click from
// before it is void although it arrives later.
func TestQuitOvertakesTheShell(t *testing.T) {
	dir := stateDir(t)
	srv, _, _ := localServer(t, dir, "session")
	h := testHost(dir, &fakeService{state: "notRegistered"})
	h.childPID = os.Getpid()
	if err := h.attach(t.Context(), h.childPID); err != nil {
		t.Fatal(err)
	}
	if err := h.claimSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	quit := func() string {
		raw, err := os.ReadFile(filepath.Join(dir, "lifecycle.json"))
		if err != nil {
			t.Fatal(err)
		}
		var l struct{ Quit []string }
		if err := json.Unmarshal(raw, &l); err != nil {
			t.Fatal(err)
		}
		return strings.Join(l.Quit, " ")
	}
	if _, err := h.Call(clicked(t.Context()), "set_hosting_intent", json.RawMessage(`{"intent":"session"}`)); err != nil {
		t.Fatal(err)
	}
	before := clicked(t.Context())
	h.op.Lock()
	err := h.quitSession("a", numbered(clicked(t.Context()), nil))
	h.op.Unlock()
	if err != nil || quit() != "a" {
		t.Fatal(err, quit())
	}
	for _, m := range []string{"set_hosting_intent", "set_exclusive_current"} {
		raw := numbered(before, json.RawMessage(`{"intent":"session","id":"exc_1"}`))
		if _, err := h.Call(before, m, raw); err == nil || quit() != "a" {
			t.Fatal("still counts", m, err, quit())
		}
	}
	h.keepSession("b")
	if quit() != "a" {
		t.Fatal("takes back another one")
	}
	h.keepSession("a")
	if quit() != "" || srv.Snapshot().Lifecycle.Intent != "session" {
		t.Fatal(quit())
	}
	// The connection comes and goes while its user quits. Whatever was looked at is
	// what gets used.
	p, stop, gone := h.session.Load(), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gone)
		for {
			select {
			case <-stop:
				h.session.Store(p)
				return
			default:
				h.session.Store(nil)
				h.session.Store(p)
			}
		}
	}()
	for range 300 {
		if err := h.tellSession(agent.KeepSession, "nobody", nil); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	<-gone
	// This program remembers the last end as well. The process that has heard of it
	// may be gone, like that of a background that was turned off.
	before = clicked(t.Context())
	endedNow(clicked(t.Context()))
	if _, err := h.Call(before, "set_exclusive_current", json.RawMessage(`{"id":"exc_1"}`)); !errors.Is(err, errStoppedSince) {
		t.Fatal(err)
	}
	if err := stillWanted(clicked(t.Context()), "set_exclusive_current", json.RawMessage(`{"id":"exc_1"}`)); err != nil {
		t.Fatal(err)
	}
}

// A request that takes long holds everything else up, but not whoever cancels. That
// may come before the sign-in has a name, and is no reason to give up on the core.
func TestCancellingWaitsForNothing(t *testing.T) {
	dir := stateDir(t)
	localServer(t, dir, "session")
	h := testHost(dir, &fakeService{state: "notRegistered"})
	h.childPID = os.Getpid()
	if err := h.attach(t.Context(), h.childPID); err != nil {
		t.Fatal(err)
	}
	if err := h.claimSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	b, _, _ := newTestBridge(t)
	b.signin.core = settledCore{h, b}
	h.op.Lock()
	defer h.op.Unlock()
	client := h.client
	if err := client.serial.lock(t.Context()); err != nil { // its last request is still under way
		t.Fatal(err)
	}
	defer client.serial.Unlock()
	began := time.Now()
	if err := b.signin.cancelCard(clicked(t.Context()), "", "exc_1"); err != nil || time.Since(began) > 2*time.Second {
		t.Fatal(err, time.Since(began))
	}
	var l struct{ NotNow []string }
	raw, err := os.ReadFile(filepath.Join(dir, "lifecycle.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &l); err != nil || len(l.NotNow) != 1 || l.NotNow[0] != "exc_1" {
		t.Fatal(err, string(raw))
	}
	select {
	case <-client.done:
		t.Fatal("has given up on the core")
	default:
	}
	if h.client != client || h.Snapshot().Lifecycle.Phase == "incompatible" {
		t.Fatal("takes it for another version")
	}
}

func TestIdleAnnouncementUsesOnlyShortLivedHelper(t *testing.T) {
	dir := stateDir(t)
	h := testHost(dir, &fakeService{state: "requiresApproval"})
	h.helper = filepath.Join(dir, "agent")
	script := "#!/bin/sh\n[ \"$1\" = inspect-announcements ] || exit 1\ncat >/dev/null\necho '{\"ok\":true}'\n"
	if err := os.WriteFile(h.helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"enrolled":true,"config":{"deviceId":"dev","serverUrl":"https://example.test"},"bulletins":{"hasAnnouncements":true,"announcementsVersion":"v","banners":[{"id":"one","kind":"announcement","revision":1}]}}`), &h.snap); err != nil {
		t.Fatal(err)
	}
	h.snap.Bulletins.Until = time.Now().Add(time.Minute).UnixMilli()
	raw := json.RawMessage(`{"deviceId":"dev","version":"v","id":"one","revision":1}`)
	for _, m := range []string{"announcements", "announcement_read"} {
		if _, err := h.Call(t.Context(), m, raw); err != nil {
			t.Fatal(err)
		}
	}
	if h.client != nil || h.inspectSeq != 0 || len(h.Snapshot().Bulletins.Banners) != 0 {
		t.Fatal("unexpected session or stale banner")
	}
	// Finish the inspect-cloud already underway when the receipt was saved.
	fixture := fmt.Sprintf(`{"schemaVersion":%d,"enrolled":true,"config":{"deviceId":"dev","serverUrl":"https://example.test"},"cloudListHint":"updated","bulletins":{"hasAnnouncements":true,"announcementsVersion":"v","banners":[{"id":"one","kind":"announcement","revision":1},{"id":"new","kind":"incident"}]}}`, agent.SnapshotSchemaVersion)
	if err := os.WriteFile(h.helper, []byte("#!/bin/sh\n[ \"$1\" = inspect-cloud ] || exit 1\necho '"+fixture+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	h.inspectCloud(t.Context(), 0, h.Snapshot())
	got := h.Snapshot()
	if got.CloudListHint != "updated" || got.Bulletins == nil || len(got.Bulletins.Banners) != 1 || got.Bulletins.Banners[0].ID != "new" {
		t.Fatal("in-flight idle state should retain cloud and incident updates")
	}
}

func TestCheckupMacHelperSelection(t *testing.T) {
	dir := stateDir(t)
	h := testHost(dir, &fakeService{state: "notRegistered"})
	h.helper = filepath.Join(dir, "helper")
	script := `#!/bin/sh
[ "$1" = inspect-cloud ] && [ "$2" = -checkup ] && [ "$3" = -state-dir ] && [ "$(cat)" = '{"deviceId":"d"}' ] || exit 1
echo '{"result":"ok"}'
`
	if err := os.WriteFile(h.helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		data, err := h.Call(t.Context(), "checkup_state", json.RawMessage(`{"deviceId":"d"}`))
		if err != nil || data.(agent.CheckupState).Result != want {
			t.Fatal(data, err)
		}
	}
	check("ok")
	h.client = &ipcClient{}
	check("unknown") // An old helper must never trigger a second, idle check.
	h.client = nil
	localServer(t, dir, "background")
	if err := h.attach(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	defer h.detach()
	for range 3 {
		check("unknown")
	} // No binding on this Core. Use a dedicated socket each time.
	if _, err := h.client.Call(t.Context(), "get_snapshot", nil); err != nil {
		t.Fatal("lost the shared connection", err)
	}
}
