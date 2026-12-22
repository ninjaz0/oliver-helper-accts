package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

var errDesktopBusy = errors.New("ChatGPT 尚未退出，退出后将自动重试")

// All fields except io and asked are protected by lifeMu. Relaunch requests are deliberately
// process-local: a new login session must never replay an old request to open an app.
type desktopTransition struct {
	firstLease  *leaseDelivery
	asked       atomic.Bool   // An explicit account/hosting change by the user is running. Set with opMu held.
	chosen      bool          // The user started the current stream and is waiting for its login.
	waitConfirm *confirmation // Retains serverEndsAt while waiting_cleanup defers an offline timeout.
	io          sync.Mutex
	phase       string
	retry       bool
	personal    string
	cloud       string
	pending     []DesktopApp
	reopenAt    time.Time
}

// A refused first installation can re-request the same undelivered
// lease in this process. Never persist a push or replay its credentials.
type leaseDelivery struct {
	epoch           uint64
	grant, account  string
	seq, generation int64
}

func (c *Core) desktopStatusLocked() string {
	if c.desk.phase != "" {
		return c.desk.phase
	}
	if len(c.desk.pending) > 0 {
		return "reopening"
	}
	return ""
}

// Called with lifeMu. Do not hold file/lifecycle locks while asking another
// application to quit. Stop, expiry and connection replacement can preempt us.
// The returned function runs after the last local write with lifeMu held.
// Pass interrupt if the user waits for the change or the current login is over.
// Merely losing contact with the server must not cost them a running task.
func (c *Core) enterDesktopLocked(request context.Context, phase string, interrupt bool) (func(), error) {
	t := &c.desk
	epoch := c.life.Epoch
	ctx := c.runCtx
	if phase != "cleanup" && (request.Err() != nil || ctx != nil && ctx.Err() != nil || c.handoff.Load()) {
		return nil, context.Canceled
	}
	if ctx == nil || ctx.Err() != nil || c.handoff.Load() || c.SystemLaunch && !c.Ready() && c.life.Intent != "auto" {
		if c.DesktopRunning() {
			return nil, errDesktopBusy
		}
		return func() {}, nil
	}
	c.lifeMu.Unlock()
	t.io.Lock()
	c.lifeMu.Lock()
	if epoch != c.life.Epoch || ctx.Err() != nil || request.Err() != nil || c.handoff.Load() {
		t.io.Unlock()
		return nil, context.Canceled
	}
	t.phase = phase
	t.retry = false
	ready := c.Ready()
	c.lifeMu.Unlock()
	running := c.DesktopRunning()
	if ready && running {
		c.emit("snapshot", c.desktopSnapshot(running))
	}
	var stopped []DesktopApp
	var err error
	if ctx.Err() == nil && request.Err() == nil && (running || c.DesktopRunning()) {
		stopped, err = c.Desktop.ctrl.StopRunning(interrupt)
		if err == nil && c.DesktopRunning() {
			err = errDesktopBusy
		}
	}
	c.lifeMu.Lock()
	t.pending = mergeDesktopApps(t.pending, stopped)
	finish := func() {
		if t.phase == phase {
			t.phase = ""
		}
		// One bounded interval coalesces cleanup + immediate restore, including
		// the initial cold-start reconciliation. Never wait for the network, and
		// never reopen while waiting for a deferred cleanup/install to finish.
		if t.phase == "" && len(t.pending) > 0 && t.reopenAt.IsZero() {
			t.reopenAt = time.Now().Add(c.Desktop.Debounce)
		}
		t.io.Unlock()
	}
	if epoch != c.life.Epoch || ctx.Err() != nil || request.Err() != nil || c.handoff.Load() {
		finish()
		return nil, context.Canceled
	}
	if err != nil {
		t.phase = "waiting_" + phase
		finish()
		return nil, errDesktopBusy
	}
	return finish, nil
}

func (c *Core) retryDesktop() (any, error) {
	c.lifeMu.Lock()
	switch c.desk.phase {
	case "open_failed":
		c.desk.phase = ""
		c.desk.reopenAt = time.Now()
	case "waiting_install", "waiting_cleanup", "waiting_personal":
		c.desk.retry = true
	}
	c.lifeMu.Unlock()
	return c.Snapshot(), nil
}

func (c *Core) desktopLoop(ctx context.Context) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		c.lifeMu.Lock()
		t := &c.desk
		wait := t.phase == "waiting_cleanup" || t.phase == "waiting_install" || t.phase == "waiting_personal"
		retry := t.retry
		launch := !wait && t.phase == "" && len(t.pending) > 0 && !t.reopenAt.IsZero() && !time.Now().Before(t.reopenAt)
		c.lifeMu.Unlock()
		if launch {
			c.reopenDesktop(ctx)
		}
		if wait && (retry || !c.DesktopRunning()) {
			c.resumeDesktop(ctx)
		}
	}
}

// Explicit session exit or service unregistration can destroy the helper
// immediately after the IPC reply. Flush its one outstanding reopen first.
func (c *Core) finishDesktop(ctx context.Context) error {
	c.lifeMu.Lock()
	if len(c.desk.pending) > 0 {
		c.desk.reopenAt = time.Now()
	}
	c.lifeMu.Unlock()
	c.reopenDesktop(ctx)
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.desk.phase == "open_failed" {
		return errors.New("未能重新打开 ChatGPT")
	}
	return nil
}

func (c *Core) reopenDesktop(ctx context.Context) {
	t := &c.desk
	t.io.Lock()
	defer t.io.Unlock()
	c.lifeMu.Lock()
	if ctx.Err() != nil || c.runCtx == nil || c.runCtx.Err() != nil || c.handoff.Load() || t.phase != "" || len(t.pending) == 0 || time.Now().Before(t.reopenAt) {
		c.lifeMu.Unlock()
		return
	}
	apps := t.pending
	t.pending = nil
	t.reopenAt = time.Time{}
	c.lifeMu.Unlock()
	err := c.Desktop.ctrl.Relaunch(apps)
	c.lifeMu.Lock()
	if err != nil && t.phase == "" {
		t.phase = "open_failed"
		t.pending = apps
	}
	c.lifeMu.Unlock()
	c.emit("snapshot", c.desktopSnapshot(c.DesktopRunning()))
}

// A quit notification or an explicit retry starts a fresh verification. Never
// cache a credential push while waiting for the user to close an application.
func (c *Core) resumeDesktop(ctx context.Context) {
	if !c.opMu.TryLock() {
		return
	}
	c.lifeMu.Lock()
	t := &c.desk
	phase, slot, cloud := t.phase, t.personal, t.cloud
	if ctx.Err() != nil || (phase != "waiting_cleanup" && phase != "waiting_install" && phase != "waiting_personal") || c.invalidLife || len(c.life.Conflicts) > 0 {
		c.lifeMu.Unlock()
		c.opMu.Unlock()
		return
	}
	retry := t.retry
	t.asked.Store(retry)
	t.phase, t.personal, t.cloud, t.retry = "", "", "", false
	epoch := c.life.Epoch
	pending := c.life.PendingReturn != nil
	c.lifeMu.Unlock()
	var err error
	if pending {
		var r StopResult
		r, err = c.stopHosting(ctx, "", "", true)
		if err != nil || !r.LocalCleaned || !r.CloudReturned || r.PendingReturn != nil {
			c.lifeMu.Lock()
			if t.phase == "waiting_cleanup" {
				t.personal, t.cloud = slot, cloud
			}
			c.lifeMu.Unlock()
			slot, cloud = "", ""
		}
	} else {
		c.stopDaemonLocked()
		c.lifeMu.Lock()
		if phase == "waiting_cleanup" {
			err = c.cleanup(c.daemon, retry)
			if t.phase == "waiting_cleanup" {
				t.personal = slot
			}
		}
		resume := err == nil && c.life.Epoch == epoch && c.permitted() && c.life.TargetGrant != nil
		c.lifeMu.Unlock()
		if resume {
			err = c.startStream("")
		}
	}
	if err == nil && (slot != "" || cloud != "") && c.lifecycleSnapshot().DesktopPhase != "waiting_cleanup" {
		source := "personal"
		if cloud != "" {
			source, slot = "cloud", cloud
		}
		raw, _ := json.Marshal(map[string]string{"source": source, "id": slot})
		_, err = c.switchAccount(ctx, raw)
	}
	t.asked.Store(false)
	c.opMu.Unlock()
	if err != nil && !errors.Is(err, errDesktopBusy) {
		c.mu.Lock()
		c.lastError = UserErrorText(err.Error())
		c.mu.Unlock()
	}
	c.emit("snapshot", c.Snapshot())
}

// escalateWaitingCleanup upgrades an offline-deferred cleanup to an
// interrupting cleanup once a read-only server check confirms the grant has
// been revoked, deleted, expired, or placed into returning state.
func (c *Core) escalateWaitingCleanup(ctx context.Context, refreshErr error) bool {
	if refreshErr != nil && !errors.Is(refreshErr, errStateUnauthorized) {
		return false
	}
	c.lifeMu.Lock()
	if c.desk.phase != "waiting_cleanup" || c.life.TargetGrant == nil {
		c.lifeMu.Unlock()
		return false
	}
	target := *c.life.TargetGrant
	c.lifeMu.Unlock()

	terminated := errors.Is(refreshErr, errStateUnauthorized)
	returning := false
	if !terminated {
		c.mu.Lock()
		foundActive := false
		var activeEndsAt string
		srvTime, srvAt := c.lastServerTime, c.lastServerAt
		for _, g := range c.cloudGrants {
			if g.ID == target.GrantID {
				switch g.Status {
				case "active":
					foundActive = true
					activeEndsAt = g.EndsAt
				case "returning":
					returning = true
				}
				break
			}
		}
		c.mu.Unlock()
		if foundActive {
			// Refresh the deadline used by deadlineLoop so a renewed grant does
			// not interrupt running tasks on a stale expiry timestamp. This never
			// restores c.confirm or grants hosting permission from a list read.
			c.lifeMu.Lock()
			if c.desk.phase == "waiting_cleanup" && c.life.TargetGrant != nil && c.life.TargetGrant.GrantID == target.GrantID {
				if activeEndsAt == "" {
					if c.desk.waitConfirm != nil {
						c.desk.waitConfirm.serverEndsAt = time.Time{}
					}
				} else if newEnd, err := time.Parse(time.RFC3339Nano, activeEndsAt); err == nil && !srvTime.IsZero() {
					c.desk.waitConfirm = &confirmation{
						grantID:      target.GrantID,
						sent:         srvAt,
						serverTime:   srvTime,
						serverEndsAt: newEnd,
					}
				}
			}
			c.lifeMu.Unlock()
			return false
		}
		terminated = true
	}
	if !terminated {
		return false
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.lifeMu.Lock()
	if c.desk.phase != "waiting_cleanup" || c.life.TargetGrant == nil || c.life.TargetGrant.GrantID != target.GrantID {
		c.lifeMu.Unlock()
		return false
	}
	c.mu.Lock()
	d := c.daemon
	c.mu.Unlock()
	if d == nil {
		c.lifeMu.Unlock()
		return false
	}
	st := d.CurrentState()
	// For an installed Mode B lease, a missing/deleted grant must still run the
	// two-phase late return path so the server records device cleanup evidence.
	leaseReturn := !errors.Is(refreshErr, errStateUnauthorized) && (returning || (target.Mode == "lease" && st.Mode == "lease" && st.GrantID == target.GrantID))
	if leaseReturn {
		c.queueReturn(st, "user_return")
	}
	c.life.TargetGrant = nil
	c.desk.waitConfirm = nil
	if err := c.cleanup(d, true); err != nil && !errors.Is(err, context.Canceled) {
		c.invalidate()
	}
	needReturn := leaseReturn && c.life.Op == nil && c.desk.phase != "waiting_cleanup" && c.life.PendingReturn != nil
	c.lifeMu.Unlock()
	if needReturn && ctx.Err() == nil {
		_, _ = c.stopHosting(ctx, "", "", true)
	}
	return true
}

func (c *Core) switchPersonal(ctx context.Context, d *Daemon, w *CodexWriter, slot string, paused bool) (PersonalSlotMeta, error) {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	var meta PersonalSlotMeta
	if err := c.verifyFiles(d); err != nil {
		return meta, err
	}
	finish, err := c.enterDesktopLocked(ctx, "personal", true)
	if err != nil {
		if errors.Is(err, errDesktopBusy) {
			c.desk.personal = slot
		}
		return meta, err
	}
	defer finish()
	if err = c.verifyFiles(d); err != nil {
		return meta, err
	}
	meta, err = d.SwitchToPersonal(c.personalStash, w, slot, paused)
	if err != nil {
		return meta, err
	}
	a, b, err := readHome(w.PrimaryHome())
	if err != nil {
		return meta, err
	}
	if id, _, _, ok := personalIdentity(a); !ok || id != slot {
		return meta, c.conflict(w.PrimaryHome(), changedLogin)
	}
	c.life.Baselines[w.PrimaryHome()] = baseline(a, b)
	return meta, c.saveLife()
}
