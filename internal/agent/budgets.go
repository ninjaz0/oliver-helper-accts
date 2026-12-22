package agent

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// RemoteBudget deliberately omits account, pool, tenant and calibration
// metadata. Only the device holder's allowances travel over desktop IPC.
type RemoteBudget struct {
	ID            string `json:"id"`
	Scope         string `json:"scope"`
	Name          string `json:"name"`
	Managed       bool   `json:"managed"`
	Mode          string `json:"mode"`
	Plan          string `json:"plan"`
	Source        string `json:"source,omitempty"`
	BasisPoints   int64  `json:"basisPoints"`
	Period        string `json:"period"`
	State         string `json:"state"`
	Limit         int64  `json:"limit"`
	Used          int64  `json:"used"`
	Remaining     int64  `json:"remaining"`
	ResetAt       int64  `json:"resetAt"`
	CheckedAt     int64  `json:"checkedAt"`
	Status        string `json:"status"`
	WaitMessage   string `json:"waitMessage,omitempty"`
	NextCheckAt   int64  `json:"nextCheckAt,omitempty"`
	Warning       int    `json:"warning"`
	ExhaustionSeq int64  `json:"exhaustionSeq,omitempty"`
}

type budgetCleanup struct {
	ID        string `json:"id"`
	GrantID   string `json:"grantId"`
	DeviceSeq int64  `json:"deviceSeq"`
	Status    string `json:"status,omitempty"`
}

// CheckedAt and balances change frequently. Only a newly enforced rule
// starts a collection check on an already running device.
func startsBudgetCheck(previous, current []RemoteBudget) bool {
	for _, b := range current {
		if b.State == "enforce" && !slices.ContainsFunc(previous, func(old RemoteBudget) bool {
			return old.ID == b.ID && old.State == "enforce"
		}) {
			return true
		}
	}
	return false
}

var (
	errBudgetWait        = errors.New("等待同一号池的可用账号")
	errBudgetExhausted   = errors.New("本期个人额度已用尽")
	errBudgetUnavailable = errors.New("用量或个人额度待核对，已暂停托管")
	errBudgetStopped     = errors.New("服务端已根据额度检查结果暂停托管")
)

// Diagnostics use only known codes, never the text of a stream error.
func (s LocalSnapshot) budgetStopReason() string {
	if !s.OfflineWiped || s.ConnectionState != "disconnected" || s.Lifecycle.ProtocolVersion != 2 {
		return ""
	}
	switch s.LastError {
	case errBudgetUnavailable.Error():
		return "budget_unavailable"
	case errBudgetStopped.Error():
		return "budget_check"
	case errBudgetExhausted.Error():
		return "budget_exhausted"
	case errBudgetWait.Error():
		return "budget_wait"
	}
	return ""
}

// Only a matching wipe on an actively verified share can create a wait.
// Viewing a pool's status or enabling a login item can never do so.
type budgetWait struct {
	Previous   TargetGrant `json:"previous"`
	BudgetID   string      `json:"budgetId"`
	Epoch      uint64      `json:"epoch"`
	ResetAt    int64       `json:"resetAt,omitempty"`
	retryAfter time.Time
}

func (w *budgetWait) matches(cfg UIConfig, epoch uint64) bool {
	t := w.Previous
	return w.Epoch == epoch && w.BudgetID != "" && t.Mode == store.GrantShare && t.GrantID != "" &&
		t.ServerURL == cfg.ServerURL && t.TenantID != "" && t.TenantID == cfg.TenantID &&
		t.DeviceID != "" && t.DeviceID == cfg.DeviceID
}

// lifeMu is held, and cleanup will journal the intent before touching disk.
func (c *Core) beginBudgetWait(s *v2Stream) {
	t := c.life.TargetGrant
	if t == nil || t.Mode != store.GrantShare || t.GrantID != s.verified.GrantID || !c.permitted() || s.waitID == "" {
		return
	}
	w := &budgetWait{Previous: *t, BudgetID: s.waitID, Epoch: c.life.Epoch}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.budgets {
		if b.ID == w.BudgetID {
			w.ResetAt = b.ResetAt
		}
	}
	if w.matches(c.cfg, c.life.Epoch) {
		c.life.BudgetWait = w
	}
}

// Called only by the running writer after a successful device state refresh.
// Restore the exact prior user's hosting intent. Do not turn a manual login,
// a fresh budget period or a different pool into permission to start.
func (c *Core) resumeBudget(ctx context.Context) {
	if c.LegacyV1 || !c.opMu.TryLock() {
		return
	}
	defer c.opMu.Unlock()
	c.lifeMu.Lock()
	w := c.life.BudgetWait
	if w == nil || !c.permitted() || c.life.TargetGrant != nil || c.upgradeRequired || c.handoff.Load() || c.desk.phase != "" || ctx.Err() != nil {
		c.lifeMu.Unlock()
		return
	}
	c.mu.Lock()
	d := c.daemon
	cfg := c.cfg
	var b RemoteBudget
	for _, item := range c.budgets {
		if item.ID == w.BudgetID && item.Managed && item.Scope == "pool" && item.State == "enforce" {
			b = item
			break
		}
	}
	idle := c.connectionState == "disconnected" && c.isEnrolledLocked() && c.ready && c.budgetStateFresh
	authorized := c.budgetResumeID == w.BudgetID
	managed := c.swapState.TenantAccessMode == store.AccessPoolManaged
	c.mu.Unlock()
	if !idle || d == nil {
		c.lifeMu.Unlock()
		return
	}
	// A wipe may arrive before the session's first state response. Pin that
	// first period boundary before waiting for the pool to recover.
	if w.ResetAt == 0 && b.ResetAt > 0 {
		w.ResetAt = b.ResetAt
		if c.saveLife() != nil {
			c.lifeMu.Unlock()
			return
		}
	}
	st := d.CurrentState()
	switch {
	case !managed, b.Status == "ok" && !authorized, !w.matches(cfg, c.life.Epoch), b.ID == "", b.Status == "exhausted", b.Status == "frozen",
		w.ResetAt != 0 && w.ResetAt != b.ResetAt, st.GrantID != w.Previous.GrantID,
		st.Mode != store.GrantShare, !st.OfflineWiped:
		c.life.BudgetWait = nil
		_ = c.saveLife()
		c.lifeMu.Unlock()
		return
	case b.Status != "ok" || b.Remaining <= 0 || c.Now().Before(w.retryAfter):
		c.lifeMu.Unlock()
		return
	}
	// Starting a stream is not a user action and therefore must not capture
	// fresh baselines. The handshake repeats this check at activation.
	if c.verifyFiles(d) != nil {
		c.lifeMu.Unlock()
		return
	}
	w.retryAfter = c.Now().Add(ClientPresenceInterval)
	c.lifeMu.Unlock()
	if err := c.startStream(""); err != nil {
		c.triggerGrantsRefresh()
	}
}

// An acknowledgement reports observed local state. No HTTP cleanup task is
// allowed to delete or restore files; only the verified v2 lifecycle does it.
func (c *Core) budgetCleanupStatus(task budgetCleanup, d *Daemon) string {
	if task.ID == "" || task.GrantID == "" || task.DeviceSeq <= 0 || d == nil {
		return ""
	}
	if c.invalidLife || len(c.life.Conflicts) > 0 {
		return "conflict"
	}
	if c.life.Op != nil || c.life.ReplacingGrant == task.GrantID || c.life.TargetGrant != nil && c.life.TargetGrant.GrantID == task.GrantID {
		return ""
	}
	if st := d.CurrentState(); st.GrantID == task.GrantID && (!st.OfflineWiped || st.Mode != store.GrantShare || st.DeviceSeq > task.DeviceSeq) {
		return ""
	}
	for _, h := range c.lifeHomes() {
		marker, err := ReadMarker(h)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || marker.ManagedBy != managedBy || marker.GrantID == "" || marker.GrantID == task.GrantID {
			return "conflict"
		}
	}
	return "clean"
}

func (c *Core) acknowledgeBudgetCleanup(ctx context.Context) {
	if c.LegacyV1 || ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	if len(c.budgetCleanup) == 0 || !c.isEnrolledLocked() {
		c.mu.Unlock()
		return
	}
	tasks := slices.Clone(c.budgetCleanup)
	gen := c.identityGen
	serverURL := c.cfg.ServerURL
	client, _, err := c.buildClientLocked()
	c.mu.Unlock()
	if err != nil {
		return
	}
	defer client.CloseIdleConnections()
	c.lifeMu.Lock()
	c.mu.Lock()
	d := c.daemon
	current := gen == c.identityGen && serverURL == c.cfg.ServerURL
	c.mu.Unlock()
	if !current {
		c.lifeMu.Unlock()
		return
	}
	for i := range tasks {
		tasks[i].Status = c.budgetCleanupStatus(tasks[i], d)
		// The confirmation deadline can expire before the wipe arrives.
		// A receipt for that same grant still explains the stop, but does
		// not tell us whether it was exhaustion or a collection failure.
		if tasks[i].Status == "clean" && d.CurrentState().GrantID == tasks[i].GrantID {
			c.mu.Lock()
			c.budgetCleanedGrant = tasks[i].GrantID
			c.mu.Unlock()
		}
	}
	c.lifeMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, task := range tasks {
		if task.Status == "" {
			continue
		}
		// The server keeps outstanding tasks until the receipt commits.
		// A lost reply is retried by the next state read, never by a wipe.
		if _, err := postJSON(ctx, client, strings.TrimSuffix(serverURL, "/")+"/agent/v1/budget-cleanup", task); err != nil {
			return
		}
	}
}
