package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const (
	autoActor            = "system:auto"
	autoGrantMaxMinutes  = 43200 // 30 days, the grant ceiling
	autoGrantRenewWithin = 7 * 86400
)

func (c *Coordinator) lockTenant(tenantID string) func() { return c.lockKey("tenant:" + tenantID) }

// EnsureTenantDeviceAutoGrant makes sure a device of a single/pool_managed
// tenant holds (and has been pushed) the tenant's target account. pool_free
// tenants are left untouched. It reports whether credentials or a state
// update were sent to the device.
func (c *Coordinator) EnsureTenantDeviceAutoGrant(ctx context.Context, deviceID string) (bool, error) {
	t, err := c.store.GetTenantAccessForDevice(deviceID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err == nil && t.UserKind == store.UserKindExclusive {
		defer c.lockTenant(t.TenantID)()
		return c.EnsureExclusiveDeviceGrant(t.TenantID, deviceID)
	}
	if err != nil || t.AccessMode == store.AccessPoolFree {
		return false, err
	}
	defer c.lockTenant(t.TenantID)()
	return c.ensureDeviceLocked(ctx, t.TenantID, deviceID)
}

// SyncTenantDevices re-runs auto dispatch for every device of a tenant that
// holds a grant or is online (after a mode or single-account change, a swap,
// or a completed lease return).
func (c *Coordinator) SyncTenantDevices(ctx context.Context, tenantID string) {
	defer c.lockTenant(tenantID)()
	c.syncTenantDevicesLocked(ctx, tenantID, "")
}

func (c *Coordinator) syncTenantDevicesLocked(ctx context.Context, tenantID, extraDevice string) {
	t, err := c.store.GetTenantAccess(tenantID)
	if err != nil || t.UserKind == store.UserKindExclusive || t.AccessMode == store.AccessPoolFree {
		return
	}
	devices, err := c.store.ListTenantActiveDevices(tenantID)
	if err != nil {
		log.Printf("tenant %s device sync: %s", tenantID, oauth.SanitizeError(err))
		return
	}
	for _, d := range devices {
		if d != extraDevice && !c.hub.IsOnline(d) {
			if grants, err := c.store.ListDeviceOpenGrants(d); err != nil || len(grants) == 0 {
				continue
			}
		}
		if _, err := c.ensureDeviceLocked(ctx, tenantID, d); err != nil {
			log.Printf("auto dispatch %s: %s", d, oauth.SanitizeError(err))
		}
	}
}

// AfterLeaseReturned continues a managed swap only on the same live session.
func (c *Coordinator) AfterLeaseReturned(ctx context.Context, deviceID, returnedAccountID string) {
	c.AfterSessionReturn(ctx, deviceID, returnedAccountID, c.hub.Current(deviceID).ID)
}

func (c *Coordinator) AfterSessionReturn(ctx context.Context, id, returned string, conn uint64) {
	t, err := c.store.GetTenantAccessForDevice(id)
	if err != nil || t.AccessMode != store.AccessPoolManaged || conn == 0 {
		return
	}
	defer c.lockTenant(t.TenantID)()
	t, err = c.store.GetTenantAccessForDevice(id)
	if err != nil || t.AccessMode != store.AccessPoolManaged || t.TargetAccountID() == "" || t.TargetAccountID() == returned {
		return
	}
	if session := c.hub.Current(id); session.ID == conn && session.Activated {
		_, _ = c.dispatchLocked(ctx, t.TenantID, id, session, false)
	}
}

// Allocate is a single user-initiated selection on a restricted session.
// It never temporarily advertises the device as online.
func (c *Coordinator) Allocate(ctx context.Context, id string, conn uint64, seq int64, gid string) error {
	t, err := c.store.GetTenantAccessForDevice(id)
	if err != nil {
		return err
	}
	defer c.lockTenant(t.TenantID)()
	session := c.hub.Current(id)
	if session.ID != conn || session.Protocol != 2 || session.Activated || session.Stopped {
		return store.ErrForbidden
	}
	if gid != "" {
		return c.store.SelectGrant(id, gid, seq)
	}
	if err = c.store.EnableDispatch(id, seq); err != nil {
		return err
	}
	if t.UserKind == store.UserKindExclusive {
		return c.store.EnsureExclusiveDeviceGrant(t.TenantID, id)
	}
	_, err = c.dispatchLocked(ctx, t.TenantID, id, session, true)
	return err
}

func (c *Coordinator) notifyReleased(status string, g store.Grant, reason string) {
	switch status {
	case store.GrantStatusRevoked:
		if g.PreviousStatus == store.GrantStatusStandby {
			c.hub.Send(g.DeviceID, hub.ServerMessage{Type: "grants_updated"})
		} else {
			c.hub.Send(g.DeviceID, hub.ServerMessage{Type: "wipe", GrantID: g.ID, AccountID: g.AccountID, Reason: reason})
		}
	case store.GrantStatusReturning:
		c.PushCurrentStateToDevice(g.DeviceID)
	}
}

// PushReplacement is called only by the path that actually rotated a share.
// Never infer consent from the contents or order of a device's grant list.
func (c *Coordinator) PushReplacement(previous string, g store.Grant) bool {
	if g.Status == store.GrantStatusActive {
		session := c.hub.Current(g.DeviceID)
		if session.Protocol == 2 && session.Activated && session.GrantID == previous {
			cur, valid, err := c.store.CheckActiveGrantValid(g.DeviceID)
			state, e := c.store.DispatchState(g.DeviceID)
			if err == nil && valid && e == nil && state.Enabled && state.Excluded != g.AccountID && cur.ID == g.ID && cur.AccountID == g.AccountID && c.hub.OfferChange(session, previous, *cur) {
				return true
			}
		}
	}
	return c.pushAfterChange(g.DeviceID, g)
}

func (c *Coordinator) pushAfterChange(deviceID string, g store.Grant) bool {
	if g.Status == store.GrantStatusStandby {
		c.hub.Send(deviceID, hub.ServerMessage{Type: "grants_updated"})
		return true
	}
	return c.PushCurrentStateToDevice(deviceID)
}

// ensureDeviceLocked requires the tenant lock.
func (c *Coordinator) ensureDeviceLocked(ctx context.Context, tenantID, deviceID string) (bool, error) {
	return c.dispatchLocked(ctx, tenantID, deviceID, c.hub.Current(deviceID), false)
}

func (c *Coordinator) dispatchLocked(ctx context.Context, tenantID, deviceID string, session hub.Session, interactive bool) (bool, error) {
	// Legacy v1 login can preassign a share before a socket exists. A v2
	// capability is sticky, including when there is no session in the Hub.
	allowed := func(d store.DispatchState) bool {
		if !d.Enabled || c.hub.Current(deviceID) != session {
			return false
		}
		if session.ID == 0 {
			return d.Protocol == 1 && d.Excluded == ""
		}
		return session.Protocol >= d.Protocol && (session.Activated || interactive)
	}
	d, err := c.store.DispatchState(deviceID)
	if err != nil || !allowed(d) {
		return false, err
	}

	if !interactive && session.GrantID != "" {
		closed, err := c.store.SessionNeedsCleanup(deviceID, session.GrantID)
		if err != nil || closed {
			return false, err
		}
	}
	t, err := c.store.GetTenantAccess(tenantID)
	if err != nil {
		return false, err
	}
	now := c.store.Now().Unix()
	if !t.Active(now) || t.UserKind == store.UserKindExclusive || t.AccessMode == store.AccessPoolFree {
		return false, nil
	}
	target := t.TargetAccountID()
	if t.AccessMode == store.AccessPoolManaged {
		if target != "" {
			if ok, err := c.store.HasValidPoolForAccount(tenantID, target); err == nil && !ok {
				_ = c.store.SetTenantCurrentAccount(tenantID, target, "", autoActor)
				target = ""
			}
		}
		if target == "" {
			picked, err := c.store.PickManagedAccount(tenantID, d.Excluded)
			if err != nil {
				return false, nil // nothing dispatchable yet
			}
			if err := c.store.SetTenantCurrentAccount(tenantID, "", picked, autoActor); err != nil {
				return false, err
			}
			target = picked
		}
	}
	if target == "" || target == d.Excluded {
		return false, nil
	}
	// Enforced personal budgets gate every delivery, renewal, rotation and
	// standby promotion. A used-up single account is replaced by the budget
	// pass; a used-up pool budget or unverifiable usage stops here.
	if err := c.store.BudgetTargetAllowed(tenantID, target); err != nil {
		if errors.Is(err, store.ErrForbidden) {
			return false, nil
		}
		return false, err
	}
	acc, err := c.store.GetAccount(target)
	if err != nil {
		return false, err
	}
	grants, err := c.store.ListDeviceOpenGrants(deviceID)
	if err != nil {
		return false, err
	}

	var onTarget *store.TenantDeviceGrant
	hasActive := false
	for i := range grants {
		if grants[i].AccountID == target {
			onTarget = &grants[i]
		}
		if grants[i].Status == store.GrantStatusActive || grants[i].Status == store.GrantStatusReturning {
			hasActive = true
		}
	}
	pushed := false
	// Retire grants on any other account: stale after a swap or a single-account change.
	waitingReturn := false
	for _, g := range grants {
		if g.AccountID == target {
			continue
		}
		if g.Kind == store.GrantLease {
			waitingReturn = true
			if g.Status == store.GrantStatusActive {
				status, rg, err := c.store.ReleaseForTarget(g.GrantID, tenantID, target, autoActor)
				if err == nil {
					c.notifyReleased(status, rg, "")
				}
			}
			continue
		}
		canRotate := !g.Rental && (t.AccessMode == store.AccessSingle && !g.ViaPool ||
			t.AccessMode == store.AccessPoolManaged && g.ViaPool && g.FollowPoolExpiry)
		if onTarget == nil && canRotate && acc.DispatchMode == store.GrantShare &&
			(acc.ATExpiresAt == 0 || acc.ATExpiresAt > now) &&
			(g.Status == store.GrantStatusActive || !hasActive) {
			ng, _, err := c.store.RotateShareGrant(g.GrantID, target, "", autoActor)
			if err == nil {
				onTarget = &store.TenantDeviceGrant{
					GrantID: ng.ID, AccountID: target, Kind: ng.Kind, Status: ng.Status,
					EndsAt: ng.EndsAt, ViaPool: ng.ViaPool, FollowPoolExpiry: ng.FollowPoolExpiry, Rental: ng.Rental,
				}
				pushed = c.PushReplacement(g.GrantID, ng) || pushed
				continue
			}
		}
		status, rg, err := c.store.ReleaseForTarget(g.GrantID, tenantID, target, autoActor)
		if err == nil {
			c.notifyReleased(status, rg, "账号已切换")
			pushed = true
		}
	}
	if onTarget != nil {
		if t.AccessMode == store.AccessPoolManaged && onTarget.Kind == store.GrantShare && (!onTarget.ViaPool || !onTarget.FollowPoolExpiry) {
			if bg, err := c.store.BindGrantToPoolExpiry(onTarget.GrantID); err == nil {
				onTarget.ViaPool, onTarget.FollowPoolExpiry, onTarget.EndsAt = true, true, bg.EndsAt
				if onTarget.Status == store.GrantStatusActive {
					pushed = c.PushCurrentStateToDevice(deviceID) || pushed
				}
			}
		}
		if onTarget.Kind == store.GrantShare && !onTarget.FollowPoolExpiry && onTarget.EndsAt > 0 && onTarget.EndsAt-now < autoGrantRenewWithin {
			if end := now + int64(autoGrantMaxMinutes)*60; end > onTarget.EndsAt {
				if err := c.store.ExtendShareGrant(onTarget.GrantID, end); err == nil && onTarget.Status == store.GrantStatusActive {
					pushed = c.PushCurrentStateToDevice(deviceID) || pushed
				}
			}
		}
		if onTarget.Status == store.GrantStatusStandby && !waitingReturn {
			if g, _, err := c.store.SwitchActiveGrant(deviceID, onTarget.GrantID); err == nil && g != nil {
				pushed = c.PushCurrentStateToDevice(deviceID) || pushed
			}
		}
		return pushed, nil
	}
	if waitingReturn {
		return pushed, nil // issue once the lease return completes
	}
	term := store.GrantTerm{Minutes: autoGrantMaxMinutes, ForceDirect: true}
	if t.AccessMode == store.AccessPoolManaged {
		term = store.GrantTerm{FollowPoolExpiry: true}
	}
	term.DispatchAllowed = func(current store.DispatchState) bool {
		return allowed(current) && current.Excluded != target && (interactive || session.GrantID == "" || current.Seq == d.Seq)
	}
	switch acc.DispatchMode {
	case store.GrantShare:
		if acc.RefreshOwner != store.RefreshOwnerServer || (acc.Mode != store.ModeIdle && acc.Mode != store.ModeShared) {
			return pushed, nil
		}
		if acc.ATExpiresAt > 0 && acc.ATExpiresAt <= now && acc.HasRefreshToken {
			if _, _, err := c.RefreshAccount(ctx, target, "自动分发前刷新过期令牌"); err != nil {
				return pushed, nil
			}
		}
		_, _, ok, err := c.IssueGrantTerm(ctx, target, deviceID, store.GrantShare, "", term, autoActor)
		return pushed || ok, err
	case store.GrantLease:
		// Never take a rented account from another device, and only give one to
		// a device that is there to use it.
		if acc.Mode != store.ModeIdle || acc.RefreshOwner != store.RefreshOwnerServer || !interactive && !c.hub.IsOnline(deviceID) {
			return pushed, nil
		}
		_, _, ok, err := c.IssueGrantTerm(ctx, target, deviceID, store.GrantLease, "", term, autoActor)
		return pushed || ok, err
	}
	return pushed, nil
}

// RenewAutoGrants extends auto-dispatched shares of long-lived single/managed
// tenants before they expire, so an always-connected device never lapses.
func (c *Coordinator) RenewAutoGrants(ctx context.Context) {
	ids, err := c.store.ListAutoRenewDevices(autoGrantRenewWithin)
	if err != nil {
		log.Printf("auto grant renew: %s", oauth.SanitizeError(err))
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if _, err := c.EnsureTenantDeviceAutoGrant(ctx, id); err != nil {
			log.Printf("auto grant renew %s: %s", id, oauth.SanitizeError(err))
		}
	}
}

// BudgetSwapWaiting is the SwapOutcome status of an enforced budget tenant
// waiting for an account of its pool.
const BudgetSwapWaiting = "waiting"

// SwapOutcome is returned to the portal and the desktop client.
type SwapOutcome struct {
	Status          string       `json:"status"` // auto_approved | pending | waiting
	AutoSwapped     bool         `json:"autoSwapped"`
	Duplicate       bool         `json:"duplicate"`
	RequestID       string       `json:"requestId"`
	NewAccountID    string       `json:"newAccountId,omitempty"`
	NewAccountLabel string       `json:"newAccountLabel,omitempty"`
	Message         string       `json:"message"`
	Probe           *ProbeResult `json:"probe,omitempty"`
}

// ErrSwapUnsupported is returned for tenants outside the pool_managed mode.
var ErrSwapUnsupported = fmt.Errorf("%w: 当前使用模式不支持申请换号", store.ErrForbidden)

// RequestSwap handles a user-initiated swap: probe the current account (L2,
// then L3 when L2 looks healthy) outside the tenant lock so login/reconnect
// stays responsive, then atomically auto-swap or file a pending request.
func (c *Coordinator) RequestSwap(ctx context.Context, tenantID, deviceID, source, reason string) (SwapOutcome, error) {
	t, err := c.store.GetTenantAccess(tenantID)
	if err != nil {
		return SwapOutcome{}, err
	}
	if t.UserKind == store.UserKindExclusive || t.AccessMode != store.AccessPoolManaged {
		return SwapOutcome{}, ErrSwapUnsupported
	}
	if !t.Active(c.store.Now().Unix()) {
		return SwapOutcome{}, fmt.Errorf("%w: 租户已暂停", store.ErrForbidden)
	}
	if p, err := c.store.FindPendingSwapRequest(tenantID); err != nil {
		return SwapOutcome{}, err
	} else if p != nil {
		return SwapOutcome{Status: store.SwapPending, Duplicate: true, RequestID: p.ID, Message: "换号申请审批中"}, nil
	}
	current := t.CurrentAccountID
	if current != "" {
		if err := c.store.CheckBudget(tenantID, current, store.GrantShare); err != nil && !errors.Is(err, store.ErrAccountBudget) {
			return SwapOutcome{}, err
		}
	}
	if current == "" {
		if waiting, err := c.store.BudgetWaiting(tenantID); err != nil {
			return SwapOutcome{}, err
		} else if waiting {
			return SwapOutcome{Status: BudgetSwapWaiting, Message: "号池内暂无可用账号，正在等待"}, nil
		}
		if deviceID != "" {
			unlock := c.lockTenant(tenantID)
			_, _ = c.ensureDeviceLocked(ctx, tenantID, deviceID)
			unlock()
		}
		return SwapOutcome{}, fmt.Errorf("%w: 当前未分配账号", store.ErrConflict)
	}
	if ok, err := c.store.HasValidPoolForAccount(tenantID, current); err != nil {
		return SwapOutcome{}, err
	} else if !ok {
		unlock := c.lockTenant(tenantID)
		_ = c.store.SetTenantCurrentAccount(tenantID, current, "", autoActor)
		c.syncTenantDevicesLocked(ctx, tenantID, deviceID)
		c.notifyTenantDevices(tenantID)
		unlock()
		return SwapOutcome{}, fmt.Errorf("%w: 当前账号所属号池已过期或无可用权限，请刷新后重试", store.ErrConflict)
	}

	// Run L2/L3 network probes outside lockTenant so device logins/streams never stall.
	probe, perr := c.probeAccount(ctx, current, true)
	if perr != nil && probe.AccountID == "" {
		probe = ProbeResult{AccountID: current, Level: oauth.ProbeL2Usage, Status: oauth.HealthProbeError, Code: "probe_failed", Reason: "体检失败"}
	}

	defer c.lockTenant(tenantID)()
	if t, err = c.store.GetTenantAccess(tenantID); err != nil {
		return SwapOutcome{}, err
	}
	if t.UserKind == store.UserKindExclusive || t.AccessMode != store.AccessPoolManaged {
		return SwapOutcome{}, ErrSwapUnsupported
	}
	if !t.Active(c.store.Now().Unix()) {
		return SwapOutcome{}, fmt.Errorf("%w: 租户已暂停", store.ErrForbidden)
	}
	if p, err := c.store.FindPendingSwapRequest(tenantID); err != nil {
		return SwapOutcome{}, err
	} else if p != nil {
		return SwapOutcome{Status: store.SwapPending, Duplicate: true, RequestID: p.ID, Message: "换号申请审批中"}, nil
	}
	if t.CurrentAccountID != current {
		return SwapOutcome{}, fmt.Errorf("%w: 当前账号已变更，请刷新后重试", store.ErrConflict)
	}
	if ok, err := c.store.HasValidPoolForAccount(tenantID, current); err != nil {
		return SwapOutcome{}, err
	} else if !ok {
		_ = c.store.SetTenantCurrentAccount(tenantID, current, "", autoActor)
		c.syncTenantDevicesLocked(ctx, tenantID, deviceID)
		c.notifyTenantDevices(tenantID)
		return SwapOutcome{}, fmt.Errorf("%w: 当前账号所属号池已过期或无可用权限，请刷新后重试", store.ErrConflict)
	}

	// Enforced pool budget: a confirmed ban, a real window exhaustion or a
	// used-up account budget moves within the pool without consuming the
	// automatic allowance; a used-up pool budget refuses any swap.
	pool, err := c.store.BudgetSwapPool(tenantID)
	if err != nil {
		return SwapOutcome{}, err
	} else if pool != "" {
		if err := c.store.BudgetTargetAllowed(tenantID, current); err != nil && !errors.Is(err, store.ErrAccountBudget) {
			return SwapOutcome{}, err
		}
		res, err := c.budgetSwapLocked(ctx, tenantID, current)
		switch {
		case err != nil:
			return SwapOutcome{}, err
		case res.Swapped:
			return SwapOutcome{Status: store.SwapAutoApproved, AutoSwapped: true, RequestID: res.RequestID,
				NewAccountID: res.NewAccountID, Message: "已在号池内自动换号", Probe: &probe}, nil
		case res.Waiting:
			return SwapOutcome{Status: BudgetSwapWaiting, Message: "号池内暂无可用账号，正在等待", Probe: &probe}, nil
		case res.Stopped:
			return SwapOutcome{}, store.ErrPoolBudget
		}
	}

	req := store.SwapRequest{
		TenantID: tenantID, DeviceID: deviceID, OldAccountID: current, Reason: reason, TriggerSource: source,
		ProbeLevel: probe.Level, ProbeHealthStatus: probe.Status, ProbeHealthCode: probe.Code, ProbeDetail: probe.Detail(),
	}
	out := SwapOutcome{Probe: &probe}
	if !budgetLegacySkip(pool, probe.Status) && t.SwapPolicy == store.SwapPolicyAuto && t.TriggerAllowed(probe.Status) {
		req.ReviewedBy = autoActor
		saved, label, err := c.store.CommitAutoSwapTx(req, current, "", t.SwapDailyLimit)
		if err == nil {
			c.syncTenantDevicesLocked(ctx, tenantID, deviceID)
			c.notifyTenantDevices(tenantID)
			out.RequestID, out.Status = saved.ID, saved.Status
			out.AutoSwapped, out.NewAccountID, out.NewAccountLabel = true, saved.NewAccountID, label
			out.Message = "已自动换号"
			return out, nil
		}
		req.ReviewedBy = ""
		switch {
		case errors.Is(err, store.ErrCurrentChanged):
			return SwapOutcome{}, err
		case errors.Is(err, store.ErrSwapDailyLimit):
			req.ProbeDetail += "；已达每日自动换号上限"
		case errors.Is(err, store.ErrConflict):
			if p, _ := c.store.FindPendingSwapRequest(tenantID); p != nil {
				return SwapOutcome{Status: store.SwapPending, Duplicate: true, RequestID: p.ID, Message: "换号申请审批中"}, nil
			}
			req.ProbeDetail += "；池内暂无可用备选账号"
		default:
			req.ProbeDetail += "；自动换号失败"
			log.Printf("auto swap %s: %s", tenantID, oauth.SanitizeError(err))
		}
	}
	saved, err := c.store.CreateSwapRequest(req)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			if p, _ := c.store.FindPendingSwapRequest(tenantID); p != nil {
				return SwapOutcome{Status: store.SwapPending, Duplicate: true, RequestID: p.ID, Message: "换号申请审批中"}, nil
			}
		}
		return SwapOutcome{}, err
	}
	out.RequestID, out.Status = saved.ID, saved.Status
	c.notifyTenantDevices(tenantID)
	out.Message = "已提交换号申请，等待管理员审批"
	return out, nil
}

// ApproveSwap performs an administrator-approved swap atomically. An empty
// target picks the healthiest dispatchable account from the tenant's pools.
func (c *Coordinator) ApproveSwap(ctx context.Context, requestID, target, note, actor string) (SwapOutcome, error) {
	r, err := c.store.GetSwapRequest(requestID)
	if err != nil {
		return SwapOutcome{}, err
	}
	defer c.lockTenant(r.TenantID)()
	approved, label, err := c.store.CommitApprovedSwapTx(requestID, strings.TrimSpace(target), note, actor)
	if err != nil {
		return SwapOutcome{}, err
	}
	c.syncTenantDevicesLocked(ctx, approved.TenantID, approved.DeviceID)
	c.notifyTenantDevices(approved.TenantID)
	return SwapOutcome{
		Status: store.SwapApproved, RequestID: requestID,
		NewAccountID: approved.NewAccountID, NewAccountLabel: label, Message: "已批准换号",
	}, nil
}

// RejectSwap closes a pending request without changing the account.
func (c *Coordinator) RejectSwap(requestID, note, actor string) error {
	r, err := c.store.GetSwapRequest(requestID)
	if err != nil {
		return err
	}
	defer c.lockTenant(r.TenantID)()
	if err := c.store.ResolveSwapRequest(requestID, store.SwapRejected, "", note, actor); err != nil {
		return err
	}
	c.notifyTenantDevices(r.TenantID)
	return nil
}

// NotifyTenantDevices asks every connected device of a tenant to re-read its
// remote state (tenant/device profile, access mode, pending swap badge, grant list).
func (c *Coordinator) NotifyTenantDevices(tenantID string) {
	devices, err := c.store.ListTenantActiveDevices(tenantID)
	if err != nil {
		return
	}
	for _, d := range devices {
		c.hub.Send(d, hub.ServerMessage{Type: "grants_updated"})
	}
}

func (c *Coordinator) notifyTenantDevices(tenantID string) {
	c.NotifyTenantDevices(tenantID)
}

// RunSilentSwapPass replaces the current account of every pool_managed tenant
// with silent auto swap whose account a background check found unusable.
// Enforced pool budget tenants are handled first by RunBudgetSwapPass.
func (c *Coordinator) RunSilentSwapPass(ctx context.Context) {
	c.RunBudgetSwapPass(ctx)
	defer c.lockKey("silent-swap")()
	tenants, states, err := c.store.ListSilentSwapTenants()
	if err != nil {
		log.Printf("silent swap list: %s", oauth.SanitizeError(err))
		return
	}
	for i, t := range tenants {
		if ctx.Err() != nil {
			return
		}
		if !t.TriggerAllowed(states[i]) {
			continue
		}
		if busy, err := c.store.RecentSwapDecision(t.TenantID, t.CurrentAccountID); err != nil || busy {
			continue
		}
		c.silentSwapTenant(ctx, t.TenantID, t.CurrentAccountID)
	}
}

func (c *Coordinator) silentSwapTenant(ctx context.Context, tenantID, old string) {
	defer c.lockTenant(tenantID)()
	t, err := c.store.GetTenantAccess(tenantID)
	if err != nil || !t.Active(c.store.Now().Unix()) || t.CurrentAccountID != old || t.AccessMode != store.AccessPoolManaged || !t.SwapSilentAuto {
		return
	}
	if ok, err := c.store.HasValidPoolForAccount(tenantID, old); err != nil || !ok {
		return
	}
	if busy, err := c.store.RecentSwapDecision(tenantID, old); err != nil || busy {
		return
	}
	// Re-read live account and health status inside the tenant lock so a recent
	// administrator re-login or recovery never gets swapped out on stale data.
	acc, err := c.store.GetAccount(old)
	if err != nil {
		return
	}
	h, err := c.store.GetAccountHealth(old)
	if err != nil {
		return
	}
	state := h.Status
	if (state == store.HealthHealthy || state == store.HealthProbeError) &&
		(acc.Mode == store.ModeNeedsRelogin || acc.Mode == store.ModeLeaseLost) {
		state = store.HealthAuthInvalid
	}
	if !t.TriggerAllowed(state) {
		return
	}
	if pool, err := c.store.BudgetSwapPool(tenantID); err != nil || budgetLegacySkip(pool, state) {
		return
	}
	req := store.SwapRequest{
		TenantID: tenantID, OldAccountID: old, TriggerSource: store.SwapSourceSilent, Reason: "后台体检发现异常",
		ProbeLevel: h.ProbeLevel, ProbeHealthStatus: state, ProbeHealthCode: h.Code,
		ProbeDetail: ProbeResult{Level: h.ProbeLevel, Status: state, Code: h.Code, Reason: h.Reason}.Detail(),
		ReviewedBy:  autoActor,
	}
	if _, _, err := c.store.CommitAutoSwapTx(req, old, "", t.SwapDailyLimit); err == nil {
		c.syncTenantDevicesLocked(ctx, tenantID, "")
		c.notifyTenantDevices(tenantID)
		return
	} else {
		req.ReviewedBy = ""
		switch {
		case errors.Is(err, store.ErrCurrentChanged):
			return
		case errors.Is(err, store.ErrSwapDailyLimit):
			req.ProbeDetail += "；已达每日自动换号上限"
		case errors.Is(err, store.ErrConflict):
			if p, _ := c.store.FindPendingSwapRequest(tenantID); p != nil {
				return
			}
			req.ProbeDetail += "；池内暂无可用备选账号"
		default:
			req.ProbeDetail += "；自动换号失败"
		}
	}
	if _, err := c.store.CreateSwapRequest(req); err != nil && !errors.Is(err, store.ErrConflict) {
		log.Printf("silent swap record %s: %s", tenantID, oauth.SanitizeError(err))
	}
	c.notifyTenantDevices(tenantID)
}
