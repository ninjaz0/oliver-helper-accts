package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

var errDesktopBusy = errors.New("ChatGPT 尚未退出，退出后将自动重试")

// A resumed change normally reopens the app itself once it is installed. If
// the server takes longer than this to answer, reopen without waiting for it.
const desktopReopenGrace = 10 * time.Second

// All fields except io and asked are protected by lifeMu. Relaunch requests are deliberately
// process-local: a new login session must never replay an old request to open an app.
type desktopTransition struct {
	firstLease  *leaseDelivery
	asked       atomic.Bool   // An explicit account/hosting change by the user is running. Set with opMu held.
	chosen      bool          // The user started the current stream and is waiting for its login.
	waitRelease bool          // Retry can ask the app to quit, but cannot turn a pause into a stop.
	waitConfirm *confirmation // Retains serverEndsAt while waiting_cleanup defers an offline timeout.
	io          sync.Mutex
	phase       string
	retry       bool
	personal    string
	cloud       string
	pending     []DesktopApp
	reopenAt    time.Time
	keptAt      time.Time // when a cleanup in waiting was last given up, see keepWaitingLogin
	hold        bool      // The login that is being taken back may return in a moment.
	follow      bool      // Another card may take its place in a moment, see followsLocked.
	followAt    time.Time // since when, by the clock of sentAt.mono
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
	wanted := func() bool {
		c.lifeMu.Lock()
		defer c.lifeMu.Unlock()
		return epoch == c.life.Epoch && ctx.Err() == nil && request.Err() == nil && !c.handoff.Load()
	}
	var stopped []DesktopApp
	var err error
	if wanted() && (running || c.DesktopRunning()) {
		stopped, err = c.Desktop.stop(interrupt, wanted)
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
		// the initial cold-start reconciliation. Only wait for the network if the
		// same login is likely to return: that would close the app once more.
		if t.hold && phase == "cleanup" && err == nil {
			c.scheduleReopenLocked(desktopReopenGrace)
		} else {
			c.reopenSoonLocked()
		}
		t.io.Unlock()
	}
	if epoch != c.life.Epoch || ctx.Err() != nil || request.Err() != nil || c.handoff.Load() {
		finish()
		return nil, context.Canceled
	}
	if err != nil {
		t.phase = "waiting_" + phase
		t.reopenAt = time.Time{}
		finish()
		return nil, errDesktopBusy
	}
	return finish, nil
}

// scheduleReopenLocked arranges the one outstanding reopen, at most wait from
// now. There is none while a change is running or waits for the app to quit:
// whatever ends that change calls this again.
func (c *Core) scheduleReopenLocked(wait time.Duration) {
	t := &c.desk
	if t.phase != "" || len(t.pending) == 0 {
		return
	}
	if at := time.Now().Add(wait); t.reopenAt.IsZero() || at.Before(t.reopenAt) {
		t.reopenAt = at
	}
}

func (c *Core) reopenSoonLocked() {
	if len(c.desk.pending) > 0 {
		c.scheduleReopenLocked(c.Desktop.Debounce)
	}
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
		if t.reopenAt.IsZero() {
			c.scheduleReopenLocked(desktopReopenGrace)
		}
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
	t := &c.desk
	switch t.phase {
	case "waiting_cleanup":
		c.lifeMu.Unlock()
		return errDesktopBusy
	case "waiting_install", "waiting_personal", "open_failed":
		// Nothing was written yet, and leaving gives the change up. Only the
		// app that was closed for it remains to be opened.
		t.phase, t.personal, t.cloud, t.retry = "", "", "", false
	}
	c.scheduleReopenLocked(0)
	c.lifeMu.Unlock()
	c.reopenDesktop(ctx)
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if t.phase == "open_failed" {
		return errors.New("未能重新打开 ChatGPT")
	}
	if len(t.pending) > 0 {
		// It has not quite quit, or there was no time left. desktopLoop goes on.
		return cmp.Or(ctx.Err(), errDesktopBusy)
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
	t.reopenAt, t.follow = time.Time{}, false
	c.lifeMu.Unlock()
	err := c.Desktop.ctrl.Relaunch(apps)
	c.lifeMu.Lock()
	if errors.Is(err, errDesktopBusy) && t.phase == "" {
		// Part of it still runs and would keep the old login. Try again.
		t.pending = mergeDesktopApps(apps, t.pending)
		c.scheduleReopenLocked(time.Second)
		c.lifeMu.Unlock()
		return
	}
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
	streaming := false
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
			err = c.cleanupFor(c.daemon, retry, t.waitRelease)
			if t.phase == "waiting_cleanup" {
				t.personal = slot
			}
		}
		resume := err == nil && c.life.Epoch == epoch && c.permitted() && c.life.TargetGrant != nil
		c.lifeMu.Unlock()
		if resume {
			err = c.startStream("")
			streaming = err == nil
		}
	}
	switching := slot != "" || cloud != ""
	if err == nil && (slot != "" || cloud != "") && c.lifecycleSnapshot().DesktopPhase != "waiting_cleanup" {
		source := "personal"
		if cloud != "" {
			source, slot = "cloud", cloud
		}
		raw, _ := json.Marshal(map[string]string{"source": source, "id": slot})
		_, err = c.switchAccount(ctx, raw)
	}
	t.asked.Store(false)
	if err != nil || !streaming && !switching {
		// Nothing is left that could still install a login and reopen the app.
		c.lifeMu.Lock()
		c.reopenSoonLocked()
		c.lifeMu.Unlock()
	}
	c.opMu.Unlock()
	if err != nil && !errors.Is(err, errDesktopBusy) {
		c.mu.Lock()
		c.lastError = UserErrorText(err.Error())
		c.mu.Unlock()
	}
	c.emit("snapshot", c.Snapshot())
}

// activeTerm returns when an active grant in the list ends, zero for never.
func activeTerm(grants []store.DeviceGrantView, id string) (time.Time, bool) {
	for _, g := range grants {
		if g.ID != id {
			continue
		}
		if g.Status != store.GrantStatusActive {
			break
		}
		if g.EndsAt == "" {
			return time.Time{}, true
		}
		end, err := time.Parse(time.RFC3339, g.EndsAt)
		return end, err == nil
	}
	return time.Time{}, false
}

// waitingVerdictLocked tells whether an accepted server answer ended the grant
// that a deferred cleanup belongs to. Called with lifeMu held.
func (c *Core) waitingVerdictLocked(read grantRead) (ended, returning bool) {
	if c.desk.phase != "waiting_cleanup" || c.life.TargetGrant == nil {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if read.gen != c.identityGen || read.seq != c.appliedStateRefreshSeq {
		return false, false // the next read decides
	}
	switch read.answer {
	case grantsRefused:
		return read.certain, false
	case grantsListed:
		for _, g := range c.cloudGrants {
			if g.ID == c.life.TargetGrant.GrantID {
				returning = g.Status == store.GrantStatusReturning
				return g.Status != store.GrantStatusActive, returning
			}
		}
		return true, false
	}
	return false, false
}

// escalateWaitingCleanup upgrades an offline-deferred cleanup to an
// interrupting cleanup once a read-only server check confirms the grant has
// been revoked, deleted, expired, or placed into returning state. A check that
// was not made, failed, or was overtaken confirms nothing.
func (c *Core) escalateWaitingCleanup(ctx context.Context, read grantRead) bool {
	c.lifeMu.Lock()
	ended, _ := c.waitingVerdictLocked(read)
	c.lifeMu.Unlock()
	if !ended {
		return false
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.lifeMu.Lock()
	// Another command may have changed the target or read a newer list.
	ended, returning := c.waitingVerdictLocked(read)
	c.mu.Lock()
	d := c.daemon
	c.mu.Unlock()
	if !ended || d == nil {
		c.lifeMu.Unlock()
		return false
	}
	target := *c.life.TargetGrant
	st := d.CurrentState()
	// For an installed Mode B lease, a missing/deleted grant must still run the
	// two-phase late return path so the server records device cleanup evidence.
	leaseReturn := read.answer == grantsListed && (returning || (target.Mode == "lease" && st.Mode == "lease" && st.GrantID == target.GrantID))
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
