package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type serviceManager interface {
	status() string
	register() error
	unregister() error
	// forget unregisters and waits until the system has done it. Only a
	// registration after that starts another program than the last one.
	forget() error
	// refusals counts how often the system has refused to start the program
	// since the registration, 0 if it does not say so.
	refusals() int
	settings() error
}
type systemService struct{}

const missingAgent = "后台组件缺失或损坏，请重新安装 Oliver ACCTS"

func (systemService) status() string {
	app := detectAppPath()
	if app == "" {
		return "unsupported"
	}
	return serviceStatus(app, nativeService(0))
}

func serviceStatus(app string, status int) string {
	switch status {
	case 0:
		return "notRegistered"
	case 1:
		return "enabled"
	case 2:
		return "requiresApproval"
	case 3:
		// A fresh install can report SMAppServiceStatusNotFound until its
		// first register(). Allow an explicit attempt, but don't assume the
		// service is unregistered for update handoff or automatic recovery.
		if bundledAgentReady(app) {
			return "unconfirmed"
		}
		return "notFound"
	}
	return "unsupported"
}
func (s systemService) register() error {
	if nativeService(1) != 1 && s.status() != "requiresApproval" {
		return errors.New("无法注册后台服务，请将 Oliver ACCTS 移到「应用程序」并检查系统设置中的后台运行权限")
	}
	return nil
}
func (systemService) unregister() error {
	if nativeService(2) != 1 {
		return errors.New("托管已停用，请在系统设置中关闭后台运行")
	}
	return nil
}
func (systemService) forget() error {
	if nativeService(5) != 1 {
		return errors.New("系统没有确认注销后台服务")
	}
	return nil
}
func (systemService) refusals() int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/launchctl", "print", fmt.Sprintf("gui/%d/%s.agent", os.Getuid(), agent.BundleID)).Output()
	if err != nil {
		return 0
	}
	return countRefusals(string(out))
}

// countRefusals reads what launchctl prints about a service. The text is not
// meant for programs, so nothing but the speed of a repair depends on it.
func countRefusals(text string) int {
	runs, refused := 0, false
	for l := range strings.Lines(text) {
		l = strings.TrimSpace(l)
		if n, ok := strings.CutPrefix(l, "runs = "); ok {
			runs, _ = strconv.Atoi(n)
		}
		refused = refused || strings.HasPrefix(l, "last exit code = 78")
	}
	if !refused {
		return 0
	}
	return runs
}
func (s systemService) settings() error {
	if s.status() == "unsupported" || nativeService(3) != 1 {
		return errUnsupported
	}
	return nil
}

type macHost struct {
	dir, helper    string
	rt             runtimeInfo
	service        serviceManager
	ready          chan struct{}
	op             operationGate // host transitions, including ownership of parent and child
	client, parent *ipcClient
	session        atomic.Pointer[ipcClient] // parent, for what must not wait for op
	bulletinReads  agent.BulletinReads
	inspectSeq     uint64 // protected by op, rejects obsolete read-only snapshots
	nextCloudCheck time.Time
	sessionUntil   time.Time // see continueSession
	sessionAgain   time.Time
	childDone      chan struct{}
	childTail      *helperTail
	childPID       int
	egress         egressHelper // protected by op
	stopID         string
	closed         bool
	restoreFailed  bool
	unreachable    time.Time // since when the enabled service does not answer
	repairs        int       // attempts to start it, see service_repair_darwin.go
	nextRepair     time.Time
	mu             sync.Mutex // observers never wait on IPC
	bg             backgroundState
	snap           agent.LocalSnapshot
	sink           func(string, any)
}

func newDesktopCore(dir string, rt runtimeInfo) (desktopCore, error) {
	helper := filepath.Join(rt.AppPath, "Contents/Helpers/accts-agent")
	if rt.AppPath == "" {
		helper = os.Getenv("OLIVER_ACCTS_HELPER")
	}
	h := &macHost{dir: dir, helper: helper, service: systemService{}, rt: rt, ready: make(chan struct{})}
	h.refresh()
	return h, nil
}
func (h *macHost) Subscribe(fn func(string, any)) func() {
	h.mu.Lock()
	h.sink = fn
	h.mu.Unlock()
	return func() { h.mu.Lock(); h.sink = nil; h.mu.Unlock() }
}
func (h *macHost) Snapshot() agent.LocalSnapshot { h.mu.Lock(); defer h.mu.Unlock(); return h.snap }
func (h *macHost) background() backgroundState   { h.mu.Lock(); defer h.mu.Unlock(); return h.bg }
func (h *macHost) openLoginItems() error         { return h.service.settings() }
func (h *macHost) publish(ev pushEvent) {
	h.mu.Lock()
	switch s := ev.Data.(type) {
	case agent.LocalSnapshot:
		h.snap = s
	case desktopSnapshot:
		h.snap = s.LocalSnapshot
	}
	sink := h.sink
	h.mu.Unlock()
	if sink != nil {
		sink(ev.Event, ev.Data)
	}
}

func (h *macHost) refresh() {
	status := h.service.status()
	bg := backgroundState{Kind: "none", Supported: status != "unsupported", SystemStatus: status, Enabled: status == "enabled" || status == "requiresApproval", NeedsApprovalAction: status == "requiresApproval", StatusText: "后台未开启"}
	switch status {
	case "enabled":
		bg.StatusText = "正在连接后台…"
	case "requiresApproval":
		bg.StatusText = "待系统批准"
	case "unconfirmed":
		bg.StatusText = "开启时将向 macOS 注册后台服务"
	case "notFound":
		bg.StatusText = missingAgent
	}
	if h.client != nil {
		bg.Connected = true
		if h.client.hello.HostMode == "session" {
			bg.Kind = "session"
		} else {
			bg.Kind = "service"
			if status == "enabled" {
				bg.StatusText = "后台已运行"
			}
		}
	}
	if bg.Kind == "service" && h.Snapshot().Lifecycle.Intent == "stopped" {
		bg.Enabled = false
		bg.StatusText = "托管已停用，请检查系统设置"
	}
	h.describeRepair(&bg, status)
	h.mu.Lock()
	changed := bg != h.bg
	h.bg = bg
	h.mu.Unlock()
	if changed {
		h.publish(pushEvent{"background_state", bg})
	}
}
func (h *macHost) WaitReady(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.ready:
		return nil
	}
}
func (h *macHost) Run(ctx context.Context) error {
	h.op.Lock()
	h.afterUpdate(ctx)
	h.sessionUntil = time.Now().Add(sessionPatience)
	h.reconnect(ctx)
	if h.client == nil && !h.Snapshot().View.Lifecycle.ReadOnly {
		h.inspect(ctx)
	}
	h.followEgress(time.Now())
	close(h.ready)
	h.op.Unlock()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			h.op.Lock()
			h.closed = true
			h.followEgress(time.Now())
			h.leaveSession()
			h.detach()
			wait, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = h.waitChild(wait)
			h.egress.wait(wait)
			cancel()
			h.op.Unlock()
			return nil
		case <-ticker.C:
			if h.op.TryLock() {
				h.reconnect(ctx)
				h.repairService(ctx, time.Now())
				h.refreshIdlePresence(ctx, time.Now())
				h.followEgress(time.Now())
				h.op.Unlock()
			}
		}
	}
}

// followEgress has a helper observe the exit addresses of a signed-in Mac
// while no Core does.
func (h *macHost) followEgress(now time.Time) {
	want := h.helper != "" && !h.closed && h.Snapshot().Enrolled && h.client == nil
	h.egress.follow(want, h.helper, h.dir, now)
}
func (h *macHost) inspect(parent context.Context) {
	h.inspectSeq++
	h.bulletinReads = nil
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, h.helper, "inspect-local", "-state-dir", h.dir).Output()
	var s agent.LocalSnapshot
	if err != nil || json.Unmarshal(data, &s) != nil || s.SchemaVersion != agent.SnapshotSchemaVersion {
		s = agent.LocalSnapshot{Lifecycle: agent.LifecycleSnapshot{Phase: "incompatible"}}
		s.View = agent.BuildSnapshotView(s, time.Now())
	}
	if s.Enrolled && !s.View.Lifecycle.ReadOnly {
		s.CloudListHint = "正在加载云端账号…"
	}
	h.publish(pushEvent{"snapshot", s})
	h.nextCloudCheck = time.Time{}
	h.refreshIdlePresence(parent, time.Now())
}

// Each idle check launches an isolated helper. Two 20-second intervals
// still fit within the portal's 45-second presence window.
const macIdleCheckInterval = 20 * time.Second

// A Mac with background hosting off has no resident Core until the user
// starts a session. Only the read-only helper may contact the server here.
func (h *macHost) refreshIdlePresence(ctx context.Context, now time.Time) {
	if h.client != nil || h.closed || now.Before(h.nextCloudCheck) {
		return
	}
	s := h.Snapshot()
	if !s.Enrolled || s.View.Lifecycle.ReadOnly {
		return
	}
	h.nextCloudCheck = now.Add(macIdleCheckInterval)
	h.inspectSeq++
	go h.inspectCloud(ctx, h.inspectSeq, s)
}

// The helper alone reads device credentials. Never delay the first local
// snapshot, logout, or a session transition while waiting for a network call.
func (h *macHost) inspectCloud(parent context.Context, seq uint64, local agent.LocalSnapshot) {
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, h.helper, "inspect-cloud", "-state-dir", h.dir).Output()
	var remote agent.LocalSnapshot
	h.op.Lock()
	defer h.op.Unlock()
	if h.closed || parent.Err() != nil || h.client != nil || seq != h.inspectSeq || h.Snapshot().View.Lifecycle.ReadOnly {
		return
	}
	if err != nil || json.Unmarshal(data, &remote) != nil || remote.SchemaVersion != agent.SnapshotSchemaVersion ||
		remote.Config.DeviceID != local.Config.DeviceID || remote.Config.ServerURL != local.Config.ServerURL || remote.Config.TenantID != local.Config.TenantID {
		local.Bulletins = nil
		local.CloudListHint = "云端账号加载失败，稍后自动重试"
		remote = local
	} else {
		remote.Bulletins = h.bulletinReads.Apply(seq, remote.Bulletins)
		remote.AppInfo = local.AppInfo
		remote.InventoryStatus, remote.CLIProbeStatus, remote.InventoryAt = local.InventoryStatus, local.CLIProbeStatus, local.InventoryAt
		remote.DesktopRunning = local.DesktopRunning
		remote.View = agent.BuildSnapshotView(remote, time.Now())
	}
	h.publish(pushEvent{"snapshot", remote})
}
func (h *macHost) reconnect(ctx context.Context) {
	if h.client != nil {
		select {
		case <-h.client.done:
			h.client = nil
			h.sessionUntil = time.Now().Add(sessionPatience)
			h.inspect(ctx)
		default:
		}
	}
	if h.client == nil && h.attach(ctx, 0) == nil && h.parent == nil && h.childDone != nil && h.client.hello.PID == h.childPID {
		_ = h.claimSession(ctx) // It took longer to start than anybody waited for it.
	}
	h.continueSession(ctx, time.Now())
	h.refresh()
}

// leaveSession tells the process of this session that it ends with this program,
// and not because that has crashed.
func (h *macHost) leaveSession() {
	if !h.ownsSession() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = h.parent.request(ctx, agent.LeaveSession, nil)
}

// quitSession has the process of this session note that its user quits. Without
// one, nothing is hosted for this session.
func (h *macHost) quitSession(name string, at json.RawMessage) error {
	if !h.hasSession() && agent.InterruptedSession(h.dir) {
		// The last one was cut off and nobody has gone on with it yet. The next program
		// would, so it has to hear of this first.
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := h.op.lock(ctx); err != nil {
			return err
		}
		var err error
		if !h.hasSession() {
			err = h.startSession(ctx)
		}
		h.op.Unlock()
		if err != nil {
			return err
		}
	}
	return h.tellSession(agent.QuitSession, name, at)
}

func (h *macHost) hasSession() bool { return h.liveSession() != nil }

// liveSession is the connection to the process of this session, nil if there is
// none any more. It may change at any moment: use what this has returned.
func (h *macHost) liveSession() *ipcClient {
	p := h.session.Load()
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
		return nil
	default:
		return p
	}
}
func (h *macHost) keepSession(name string) { _ = h.tellSession(agent.KeepSession, name, nil) }

func (h *macHost) tellSession(method, name string, at json.RawMessage) error {
	p := h.liveSession()
	if p == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	params := map[string]any{}
	_ = json.Unmarshal(at, &params)
	params["name"] = name
	raw, _ := json.Marshal(params)
	_, err := p.request(ctx, method, raw)
	return err
}

// sessionPatience is how long the process of the last session may take to end.
const sessionPatience = 30 * time.Second

// continueSession starts the process of a session again that this program or the
// last one has lost through a crash. It goes on with the same account if the
// server agrees. One that keeps crashing is not started over and over.
func (h *macHost) continueSession(ctx context.Context, now time.Time) {
	if h.client != nil || h.closed || !now.Before(h.sessionUntil) {
		return
	}
	if h.service.status() == "enabled" || !agent.InterruptedSession(h.dir) || now.Sub(h.sessionAgain) < time.Minute {
		h.sessionUntil = time.Time{}
		return
	}
	// If the login has to go back after all, ChatGPT may take a while to quit.
	if err := h.startSessionWithin(ctx, updatedSessionWait); err != nil {
		if !errors.Is(err, agent.ErrCoreLocked) { // The last one still ends.
			_ = agent.ProcessLog(h.dir, "desktop").Line("WARN", "session", "after a crash "+err.Error())
			h.sessionUntil = time.Time{}
		}
		return
	}
	h.sessionUntil, h.sessionAgain = time.Time{}, now
}
func (h *macHost) markIncompatible() {
	s := agent.LocalSnapshot{Lifecycle: agent.LifecycleSnapshot{Phase: "incompatible"}}
	s.View = agent.BuildSnapshotView(s, time.Now())
	h.publish(pushEvent{"snapshot", s})
}
func (h *macHost) attach(ctx context.Context, expectedPID int) error {
	c, err := dialIPC(ctx, agent.DefaultSocketPath(h.dir), false, h.publish)
	if err != nil {
		if errors.Is(err, errIncompatible) && !h.Snapshot().View.Lifecycle.ReadOnly {
			h.markIncompatible()
		}
		return err
	}
	if expectedPID != 0 && c.hello.PID != expectedPID {
		c.conn.Close()
		return agent.ErrCoreLocked
	}
	result, err := c.Call(ctx, "get_snapshot", nil)
	snap, ok := result.(agent.LocalSnapshot)
	if err != nil || !ok {
		c.conn.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h.markIncompatible()
		return errIncompatible
	}
	h.inspectSeq++
	h.client = c
	h.publish(pushEvent{"snapshot", snap})
	h.refresh()
	return nil
}
func (h *macHost) detach() {
	if c := h.client; c != nil {
		h.client = nil
		c.conn.Close()
		<-c.done
	}
	if p := h.parent; p != nil {
		if h.childTail != nil && p.hello.PID == h.childPID {
			h.childTail.expected.Store(true)
		}
		h.parent = nil
		h.session.Store(nil)
		p.conn.Close()
	}
	h.refresh()
}
func (h *macHost) waitChild(ctx context.Context) error {
	if h.childDone == nil {
		return nil
	}
	select {
	case <-h.childDone:
		h.childDone = nil
		h.childPID = 0
		return nil
	case <-ctx.Done():
		return errors.New("尚未确认本次运行已结束")
	}
}

// A viewer can reconnect to a different session after its child exits.
func (h *macHost) ownsSession() bool {
	if h.parent == nil || h.client == nil || h.client.hello.HostMode != "session" || h.parent.hello.PID != h.client.hello.PID {
		return false
	}
	select {
	case <-h.parent.done:
		return false
	default:
		return true
	}
}

func (h *macHost) startSession(ctx context.Context) error {
	return h.startSessionWithin(ctx, 6*time.Second)
}

func (h *macHost) startSessionWithin(ctx context.Context, limit time.Duration) error {
	if h.client != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if err := h.waitChild(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.helper == "" {
		return errors.New("请检查安装")
	}
	h.egress.follow(false, "", "", time.Now()) // the session observes by itself
	cmd := exec.Command(h.helper, "serve-local", "-mode", "session", "-state-dir", h.dir)
	tail := &helperTail{}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		return errors.New("无法开始本次运行，请检查安装")
	}
	done := make(chan struct{})
	h.childDone = done
	h.childPID = cmd.Process.Pid
	h.childTail = tail
	go func() {
		defer close(done)
		if err := cmd.Wait(); err != nil && cmd.ProcessState != nil {
			tail.exited(h.dir, cmd.ProcessState.Pid(), cmd.ProcessState.ExitCode())
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return agent.ErrCoreNotReady
		case <-done:
			return agent.ErrCoreLocked
		case <-time.After(60 * time.Millisecond):
			// Identify our child before claiming its dedicated lifetime connection.
			if err := h.attach(ctx, h.childPID); err != nil {
				if errors.Is(err, agent.ErrCoreNotReady) {
					continue
				}
				return err
			}
			return h.claimSession(ctx)
		}
	}
}

// claimSession opens the lifetime connection to the process of this session. It
// ends soon without one.
func (h *macHost) claimSession(ctx context.Context) error {
	p, err := dialIPC(ctx, agent.DefaultSocketPath(h.dir), true, nil)
	if err != nil || p.hello.PID != h.childPID {
		if p != nil {
			p.conn.Close()
		}
		h.detach()
		return errIncompatible
	}
	h.parent = p
	h.session.Store(p)
	return nil
}

// Called under op. A bad reply invalidates the viewer until a fresh hello
// and snapshot succeed. Keep the session parent's lifetime independent.
func (h *macHost) callClient(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	result, err := h.client.Call(ctx, method, raw)
	if errors.Is(err, errIncompatible) {
		h.client.conn.Close()
		<-h.client.done
		h.client = nil
		h.markIncompatible()
		h.refresh()
	}
	return result, err
}

// callDirectly asks on a connection of its own. Everything else has to wait until
// the last request is over, and whoever cancels means just that one.
func (h *macHost) callDirectly(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	c, err := dialIPC(ctx, agent.DefaultSocketPath(h.dir), false, nil)
	if err != nil {
		return nil, err
	}
	defer func() { c.conn.Close(); <-c.done }()
	return c.Call(ctx, method, raw)
}

// How long a page waits for its turn before it is told that the core is busy.
const snapshotPatience = 1500 * time.Millisecond

func (h *macHost) Call(ctx context.Context, m string, raw json.RawMessage) (any, error) {
	// A change may first have to wait for ChatGPT to start, see desktopStart.
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := h.WaitReady(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == "announcements" || m == "announcement_read" {
		return h.announcements(ctx, m, raw)
	}
	if p := (struct{ Person bool }{}); m == "exclusive_login_cancel" && json.Unmarshal(raw, &p) == nil && p.Person {
		return h.callDirectly(ctx, m, raw)
	}
	if m == "checkup_state" {
		return h.checkupState(ctx, raw)
	}
	if m == "get_snapshot" {
		// The pages show an older state and stop their buttons when this fails.
		// Most requests are over in a moment, and a sign-in makes many of them.
		if !h.op.lockSoon(ctx, snapshotPatience) {
			return desktopSnapshot{LocalSnapshot: h.Snapshot(), Stale: true, Busy: true}, nil
		}
	} else if err := h.op.lock(ctx); err != nil {
		return nil, err
	}
	defer h.op.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.closed {
		return nil, agent.ErrCoreNotReady
	}
	if err := stillWanted(ctx, m, raw); err != nil {
		return nil, err
	}
	s := h.Snapshot()
	if m == "get_snapshot" {
		if h.client != nil {
			result, err := h.callClient(ctx, m, raw)
			if errors.Is(err, errIncompatible) {
				return desktopSnapshot{LocalSnapshot: h.Snapshot(), Cached: true}, nil
			}
			return result, err
		}
		return desktopSnapshot{LocalSnapshot: s, Cached: true}, nil
	}
	if agent.IsReportMethod(m) {
		if h.client == nil || !slices.Contains(h.client.hello.SupportedMethods, m) {
			return nil, agent.ErrCoreNotReady
		}
		return h.callClient(ctx, m, raw)
	}
	if m == "export_diagnostics" && h.client == nil {
		return projectDiagnostic(map[string]any{"background": h.background(), "lifecycle": agent.SanitizedLifecycleDiagnostic(s.View.Lifecycle)})
	}
	if s.View.Lifecycle.ReadOnly && m != "export_diagnostics" {
		return nil, errors.New(s.View.Lifecycle.ReadOnlyText)
	}
	if m == "set_hosting_intent" {
		var p struct{ Intent string }
		if json.Unmarshal(raw, &p) != nil || p.Intent != "session" && p.Intent != "stopped" {
			return nil, errors.New("请在设置中更改后台托管")
		}
		if p.Intent == "stopped" {
			m = "stop_hosting"
		}
		if p.Intent == "session" && h.service.status() == "enabled" {
			return nil, errors.New("请先关闭系统后台")
		}
	}
	if h.client == nil {
		if h.service.status() == "enabled" || m == "disconnect" {
			return nil, agent.ErrCoreNotReady
		}
		if h.service.status() == "requiresApproval" && m != "set_hosting_intent" && m != "retry_pending_return" && m != "retry_desktop" && m != "resolve_conflict" && m != "stop_hosting" && m != "exclusive_secret" && m != "refresh_exclusive" && m != "ip_continue" && !strings.HasPrefix(m, "shop_") && m != "can_register" {
			return nil, errors.New("请在系统设置中允许后台运行")
		}
		if err := h.startSession(ctx); err != nil {
			return nil, err
		}
	}
	if needed := requiredMethod(m); needed != "" && !slices.Contains(h.client.hello.SupportedMethods, needed) {
		return nil, errUpgradeHelper
	}
	if intent := choiceIntent(m, raw, h.client.hello.HostMode, h.service.status(), h.Snapshot()); intent != "" {
		if m == "switch_account_if_match" {
			var err error
			if raw, err = withHostingIntent(raw, intent); err != nil {
				return nil, err
			}
		} else if _, err := h.callClient(ctx, "set_hosting_intent", hostingFor(ctx, intent, raw)); err != nil {
			return nil, err
		}
	}
	if m == "logout" || m == "logout_if_match" || m == "reset_identity" {
		// Conditional logout owns the stop inside the Core operation lock.
		if m != "logout_if_match" {
			r, err := h.stopHosting(ctx)
			if err != nil {
				return nil, err
			}
			if r.PendingReturn != nil {
				return nil, errors.New("请先完成归还")
			}
		}
		res, err := h.callClient(ctx, m, raw)
		if err != nil {
			return nil, err
		}
		snap := res.(agent.LocalSnapshot)
		snap = withSystemExit(snap, h.stopSystem(ctx))
		h.publish(pushEvent{"snapshot", snap})
		return snap, nil
	}
	if m == "retry_pending_return" || m == "retry_pending_return_if_match" {
		result, err := h.callClient(ctx, m, raw)
		if err != nil {
			return nil, err
		}
		return withStopExit(result.(agent.StopResult), "unchanged"), nil
	}
	if m == "stop_hosting" || m == "stop_hosting_if_match" {
		r, err := h.stopWithVersion(ctx, m, raw)
		if err != nil {
			return r, err
		}
		system := "not_applicable"
		if h.client.hello.HostMode == "background" || h.service.status() == "requiresApproval" {
			system = h.stopSystem(ctx)
		}
		return withStopExit(r, system), nil
	}
	return h.callClient(ctx, m, raw)
}

func (h *macHost) setBackground(ctx context.Context, on bool) (backgroundState, error) {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	if err := h.WaitReady(ctx); err != nil {
		return h.background(), err
	}
	if err := h.op.lock(ctx); err != nil {
		return h.background(), err
	}
	defer h.op.Unlock()
	if h.closed {
		return h.background(), agent.ErrCoreNotReady
	}
	h.refresh()
	bg := h.background()
	l := h.Snapshot().View.Lifecycle
	if l.ReadOnly {
		return bg, errors.New(l.ReadOnlyText)
	}
	if !bg.Supported {
		return bg, errUnsupported
	}
	var err error
	var exit *agent.ExitStatus
	if on {
		if !l.CanEnableHosting {
			return bg, errors.New("请先完成归还或处理本机冲突")
		}
		err = h.enable(ctx)
	} else {
		exit, err = h.disable(ctx)
	}
	if err == nil && (exit == nil || exit.SystemStatus != "unconfirmed") {
		h.restoreFailed, h.repairs = false, 0
	}
	h.refresh()
	bg = h.background()
	bg.Exit = exit
	return bg, err
}
func (h *macHost) enable(ctx context.Context) error {
	status := h.service.status()
	if status == "notFound" {
		return errors.New(missingAgent)
	}
	if status == "requiresApproval" {
		return nil
	}
	if status != "enabled" {
		if err := h.startSession(ctx); err != nil {
			return err
		}
		if !h.ownsSession() {
			return agent.ErrCoreLocked
		}
		if _, err := h.callClient(ctx, "set_hosting_intent", hostingFor(ctx, "auto", nil)); err != nil {
			return err
		}
		h.detach()
		if err := h.waitChild(ctx); err != nil {
			return err
		}
		release, err := agent.AcquireStateLock(h.dir)
		if err != nil {
			return agent.ErrCoreLocked
		}
		release()
		if err = ctx.Err(); err != nil {
			return err
		}
	}
	if h.outdated() && !h.replaceable() {
		return nil // It hosts. repairService replaces it later.
	}
	if err := h.startService(ctx); err != nil {
		return err
	}
	status = h.service.status()
	if status == "requiresApproval" {
		return nil
	}
	if status != "enabled" || h.client == nil || h.client.hello.HostMode != "background" {
		return errors.New("尚未确认后台运行，请检查系统设置")
	}
	if h.Snapshot().Lifecycle.Intent == "stopped" {
		_, err := h.callClient(ctx, "set_hosting_intent", hostingFor(ctx, "auto", nil))
		return err
	}
	return nil
}
func (h *macHost) disable(ctx context.Context) (*agent.ExitStatus, error) {
	if h.client == nil {
		if h.service.status() == "enabled" {
			return nil, errors.New("无法连接后台，请先在系统设置中关闭后台运行")
		}
		if err := h.startSession(ctx); err != nil {
			return nil, err
		}
	}
	r, err := h.stopHosting(ctx)
	if err != nil {
		return nil, err
	}
	r = withStopExit(r, h.stopSystem(ctx))
	return &r.Exit, nil
}
func (h *macHost) stopHosting(ctx context.Context) (agent.StopResult, error) {
	return h.stopWithVersion(ctx, "stop_hosting", nil)
}
func (h *macHost) stopWithVersion(ctx context.Context, method string, raw json.RawMessage) (agent.StopResult, error) {
	var p struct {
		ExpectedVersion string `json:"expectedVersion,omitempty"`
		OpID            string `json:"opId"`
	}
	if method == "stop_hosting_if_match" && (json.Unmarshal(raw, &p) != nil || p.ExpectedVersion == "") {
		return agent.StopResult{}, errors.New("请刷新后重新确认退出方式")
	}
	if h.stopID == "" {
		h.stopID = rand.Text()
	}
	p.OpID = h.stopID
	params, _ := json.Marshal(p)
	result, err := h.callClient(ctx, method, numbered(ctx, params))
	if err != nil {
		if strings.Contains(err.Error(), "操作冲突") {
			h.stopID = ""
			return agent.StopResult{}, err
		}
		s := h.Snapshot()
		s.Lifecycle.StopProgress = "unconfirmed"
		s.View = agent.BuildSnapshotView(s, time.Now())
		h.publish(pushEvent{"snapshot", s})
		return agent.StopResult{}, err
	}
	r, ok := result.(agent.StopResult)
	if ok && r.Snapshot.Lifecycle.DesktopPhase == "waiting_cleanup" {
		return r, errors.New("ChatGPT 尚未退出，退出后将自动重试")
	}
	if !ok || r.OpID != h.stopID || !r.LocalCleaned || r.Snapshot.Lifecycle.Intent != "stopped" {
		return r, errors.New("尚未确认停止，请先处理本机冲突")
	}
	h.stopID = ""
	h.publish(pushEvent{"snapshot", r.Snapshot})
	return r, nil
}
func (h *macHost) unregister(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	status := h.service.status()
	if status == "enabled" || status == "requiresApproval" {
		if err := h.service.unregister(); err != nil {
			return err
		}
		if h.service.status() != "notRegistered" {
			return errors.New("后台停用尚未确认，请检查系统设置")
		}
	}
	if err := agent.KeepService(h.dir, false); err != nil {
		return err // It would come back with the next start.
	}
	h.detach()
	return h.waitChild(ctx)
}

func (h *macHost) stopSystem(ctx context.Context) string {
	if err := h.unregister(ctx); err != nil {
		h.refresh()
		return "unconfirmed"
	}
	switch h.service.status() {
	case "notRegistered":
		return "disabled"
	case "unsupported":
		return "not_applicable"
	}
	return "unconfirmed"
}
