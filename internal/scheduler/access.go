package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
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

// autoGrantMinutes uses the tenant expiry when set; expires_at == 0 means
// long-lived, so grant 30 days and renew before they run out.
func autoGrantMinutes(tenantExp, now int64) int {
	if tenantExp > now {
		return int(min(max((tenantExp-now)/60, 1), autoGrantMaxMinutes))
	}
	return autoGrantMaxMinutes
}

// EnsureTenantDeviceAutoGrant makes sure a device of a single/pool_managed
// tenant holds (and has been pushed) the tenant's target account. pool_free
// tenants are left untouched. It reports whether credentials or a state
// update were sent to the device.
func (c *Coordinator) EnsureTenantDeviceAutoGrant(ctx context.Context, deviceID string) (bool, error) {
	t, err := c.store.GetTenantAccessForDevice(deviceID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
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
	if err != nil || t.AccessMode == store.AccessPoolFree {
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

// AfterLeaseReturned lets a waiting single/managed device pick up its account.
func (c *Coordinator) AfterLeaseReturned(ctx context.Context, deviceID string) {
	t, err := c.store.GetTenantAccessForDevice(deviceID)
	if err != nil || t.AccessMode == store.AccessPoolFree {
		return
	}
	c.SyncTenantDevices(ctx, t.TenantID)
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

func (c *Coordinator) pushAfterChange(deviceID string, g store.Grant) bool {
	if g.Status == store.GrantStatusStandby {
		c.hub.Send(deviceID, hub.ServerMessage{Type: "grants_updated"})
		return true
	}
	return c.PushCurrentStateToDevice(deviceID)
}

// ensureDeviceLocked requires the tenant lock.
func (c *Coordinator) ensureDeviceLocked(ctx context.Context, tenantID, deviceID string) (bool, error) {
	t, err := c.store.GetTenantAccess(tenantID)
	if err != nil {
		return false, err
	}
	now := c.store.Now().Unix()
	if !t.Active(now) || t.AccessMode == store.AccessPoolFree {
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
			picked, err := c.store.PickManagedAccount(tenantID)
			if err != nil {
				return false, nil // nothing dispatchable yet
			}
			if err := c.store.SetTenantCurrentAccount(tenantID, "", picked, autoActor); err != nil {
				return false, err
			}
			target = picked
		}
	}
	if target == "" {
		return false, nil
	}
	acc, err := c.store.GetAccount(target)
	if err != nil {
		return false, err
	}
	grants, err := c.store.ListDeviceOpenGrants(deviceID)
	if err != nil {
		return false, err
	}
	minutes := autoGrantMinutes(t.ExpiresAt, now)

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
				status, rg, err := c.store.ReleaseGrant(g.GrantID, "", false, autoActor)
				if err == nil {
					c.notifyReleased(status, rg, "")
				}
			}
			continue
		}
		if onTarget == nil && acc.DispatchMode == store.GrantShare && (g.Status == store.GrantStatusActive || !hasActive) {
			ng, _, err := c.store.RotateShareGrant(g.GrantID, target, "", autoActor)
			if err == nil {
				onTarget = &store.TenantDeviceGrant{GrantID: ng.ID, AccountID: target, Kind: ng.Kind, Status: ng.Status, EndsAt: ng.EndsAt}
				pushed = c.pushAfterChange(deviceID, ng) || pushed
				continue
			}
		}
		status, rg, err := c.store.ReleaseGrant(g.GrantID, "", false, autoActor)
		if err == nil {
			c.notifyReleased(status, rg, "账号已切换")
			pushed = true
		}
	}
	if onTarget != nil {
		if onTarget.Kind == store.GrantShare && !onTarget.FollowPoolExpiry && onTarget.EndsAt > 0 && onTarget.EndsAt-now < autoGrantRenewWithin {
			if end := now + int64(minutes)*60; end > onTarget.EndsAt {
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
	term := store.GrantTerm{Minutes: minutes}
	if t.AccessMode == store.AccessPoolManaged {
		term = store.GrantTerm{FollowPoolExpiry: true}
	}
	switch acc.DispatchMode {
	case store.GrantShare:
		if acc.RefreshOwner != store.RefreshOwnerServer || (acc.Mode != store.ModeIdle && acc.Mode != store.ModeShared) {
			return pushed, nil
		}
		_, _, ok, err := c.IssueGrantTerm(ctx, target, deviceID, store.GrantShare, "", term, autoActor)
		return pushed || ok, err
	case store.GrantLease:
		// Never take a B account from another device, and only hand the real
		// RT to a device that is connected right now.
		if acc.Mode != store.ModeIdle || acc.RefreshOwner != store.RefreshOwnerServer || !c.hub.IsOnline(deviceID) {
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

// SwapOutcome is returned to the portal and the desktop client.
type SwapOutcome struct {
	Status          string       `json:"status"` // auto_approved | pending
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

func autoSwapAllowed(t store.TenantAccess, status string, count int) (trigger, limitOK bool) {
	return t.TriggerAllowed(status), t.SwapDailyLimit == 0 || count < t.SwapDailyLimit
}

// RequestSwap handles a user-initiated swap: probe the current account (L2,
// then L3 when L2 looks healthy), swap automatically when policy allows,
// otherwise file a pending request for the administrator.
func (c *Coordinator) RequestSwap(ctx context.Context, tenantID, deviceID, source, reason string) (SwapOutcome, error) {
	t, err := c.store.GetTenantAccess(tenantID)
	if err != nil {
		return SwapOutcome{}, err
	}
	if t.AccessMode != store.AccessPoolManaged {
		return SwapOutcome{}, ErrSwapUnsupported
	}
	defer c.lockTenant(tenantID)()
	if t, err = c.store.GetTenantAccess(tenantID); err != nil {
		return SwapOutcome{}, err
	}
	if !t.Active(c.store.Now().Unix()) {
		return SwapOutcome{}, fmt.Errorf("%w: 租户已暂停或已到期", store.ErrForbidden)
	}
	if p, err := c.store.FindPendingSwapRequest(tenantID); err != nil {
		return SwapOutcome{}, err
	} else if p != nil {
		return SwapOutcome{Status: store.SwapPending, Duplicate: true, RequestID: p.ID, Message: "换号申请审批中"}, nil
	}
	current := t.CurrentAccountID
	if current == "" {
		if deviceID != "" {
			_, _ = c.ensureDeviceLocked(ctx, tenantID, deviceID)
		}
		return SwapOutcome{}, fmt.Errorf("%w: 当前未分配账号", store.ErrConflict)
	}

	probe, perr := c.probeAccount(ctx, current, true)
	if perr != nil && probe.AccountID == "" {
		probe = ProbeResult{AccountID: current, Level: oauth.ProbeL2Usage, Status: oauth.HealthProbeError, Code: "probe_failed", Reason: "体检失败"}
	}
	req := store.SwapRequest{
		TenantID: tenantID, DeviceID: deviceID, OldAccountID: current, Reason: reason, TriggerSource: source,
		ProbeLevel: probe.Level, ProbeHealthStatus: probe.Status, ProbeHealthCode: probe.Code, ProbeDetail: probe.Detail(),
	}
	count, err := c.store.CountAutoSwaps(tenantID)
	if err != nil {
		return SwapOutcome{}, err
	}
	trigger, limitOK := autoSwapAllowed(t, probe.Status, count)
	out := SwapOutcome{Probe: &probe}
	if t.SwapPolicy == store.SwapPolicyAuto && trigger {
		if !limitOK {
			req.ProbeDetail += "；已达每日自动换号上限"
		} else if newID, err := c.store.PickManagedAccount(tenantID, current); err != nil {
			req.ProbeDetail += "；池内暂无可用备选账号"
		} else if err := c.switchManagedLocked(ctx, tenantID, current, newID, deviceID, autoActor); err != nil {
			req.ProbeDetail += "；自动换号失败"
			log.Printf("auto swap %s: %s", tenantID, oauth.SanitizeError(err))
		} else {
			req.Status, req.NewAccountID, req.ReviewedBy = store.SwapAutoApproved, newID, autoActor
		}
	}
	saved, err := c.store.CreateSwapRequest(req)
	if err != nil {
		return SwapOutcome{}, err
	}
	out.RequestID, out.Status = saved.ID, saved.Status
	c.notifyTenantDevices(tenantID)
	if saved.Status == store.SwapAutoApproved {
		out.AutoSwapped, out.NewAccountID = true, saved.NewAccountID
		if acc, err := c.store.GetAccount(saved.NewAccountID); err == nil {
			out.NewAccountLabel = acc.Label
		}
		out.Message = "已自动换号"
	} else {
		out.Message = "已提交换号申请，等待管理员审批"
	}
	return out, nil
}

// switchManagedLocked moves a managed tenant to next and re-dispatches every
// affected device. Requires the tenant lock.
func (c *Coordinator) switchManagedLocked(ctx context.Context, tenantID, old, next, extraDevice, actor string) error {
	acc, err := c.store.GetAccount(next)
	if err != nil {
		return err
	}
	if acc.RefreshOwner != store.RefreshOwnerServer || (acc.Mode != store.ModeIdle && acc.Mode != store.ModeShared) ||
		(acc.DispatchMode == store.GrantLease && acc.Mode != store.ModeIdle) {
		return fmt.Errorf("%w: 目标账号当前不可分配", store.ErrConflict)
	}
	if err := c.store.SetTenantCurrentAccount(tenantID, old, next, actor); err != nil {
		return err
	}
	c.syncTenantDevicesLocked(ctx, tenantID, extraDevice)
	return nil
}

// ApproveSwap performs an administrator-approved swap. An empty target picks
// the healthiest account from the tenant's pools.
func (c *Coordinator) ApproveSwap(ctx context.Context, requestID, target, note, actor string) (SwapOutcome, error) {
	r, err := c.store.GetSwapRequest(requestID)
	if err != nil {
		return SwapOutcome{}, err
	}
	if r.Status != store.SwapPending {
		return SwapOutcome{}, fmt.Errorf("%w: 申请不存在或已处理", store.ErrConflict)
	}
	defer c.lockTenant(r.TenantID)()
	t, err := c.store.GetTenantAccess(r.TenantID)
	if err != nil {
		return SwapOutcome{}, err
	}
	if t.AccessMode != store.AccessPoolManaged {
		return SwapOutcome{}, fmt.Errorf("%w: 租户已不是托管号池模式", store.ErrConflict)
	}
	current := t.CurrentAccountID
	target = strings.TrimSpace(target)
	if target == "" {
		exclude := []string{r.OldAccountID}
		if current != "" && !slices.Contains(exclude, current) {
			exclude = append(exclude, current)
		}
		if target, err = c.store.PickManagedAccount(r.TenantID, exclude...); err != nil {
			return SwapOutcome{}, err
		}
	} else if target == current {
		return SwapOutcome{}, fmt.Errorf("%w: 目标账号与当前账号相同", store.ErrInvalid)
	}
	if err := c.switchManagedLocked(ctx, r.TenantID, current, target, r.DeviceID, actor); err != nil {
		return SwapOutcome{}, err
	}
	if err := c.store.ResolveSwapRequest(requestID, store.SwapApproved, target, note, actor); err != nil {
		return SwapOutcome{}, err
	}
	c.notifyTenantDevices(r.TenantID)
	out := SwapOutcome{Status: store.SwapApproved, RequestID: requestID, NewAccountID: target, Message: "已批准换号"}
	if acc, err := c.store.GetAccount(target); err == nil {
		out.NewAccountLabel = acc.Label
	}
	return out, nil
}

// RejectSwap closes a pending request without changing the account.
func (c *Coordinator) RejectSwap(requestID, note, actor string) error {
	r, err := c.store.GetSwapRequest(requestID)
	if err != nil {
		return err
	}
	if err := c.store.ResolveSwapRequest(requestID, store.SwapRejected, "", note, actor); err != nil {
		return err
	}
	c.notifyTenantDevices(r.TenantID)
	return nil
}

// notifyTenantDevices asks every connected device of a tenant to re-read its
// state (pending swap badge, grant list).
func (c *Coordinator) notifyTenantDevices(tenantID string) {
	devices, err := c.store.ListTenantActiveDevices(tenantID)
	if err != nil {
		return
	}
	for _, d := range devices {
		c.hub.Send(d, hub.ServerMessage{Type: "grants_updated"})
	}
}

// RunSilentSwapPass replaces the current account of every pool_managed tenant
// with silent auto swap whose account a background check found unusable.
func (c *Coordinator) RunSilentSwapPass(ctx context.Context) {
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
		c.silentSwapTenant(ctx, t.TenantID, t.CurrentAccountID, states[i])
	}
}

func (c *Coordinator) silentSwapTenant(ctx context.Context, tenantID, old, state string) {
	defer c.lockTenant(tenantID)()
	t, err := c.store.GetTenantAccess(tenantID)
	if err != nil || t.CurrentAccountID != old || t.AccessMode != store.AccessPoolManaged || !t.SwapSilentAuto {
		return
	}
	h, _ := c.store.GetAccountHealth(old)
	req := store.SwapRequest{
		TenantID: tenantID, OldAccountID: old, TriggerSource: store.SwapSourceSilent, Reason: "后台体检发现异常",
		ProbeLevel: h.ProbeLevel, ProbeHealthStatus: state, ProbeHealthCode: h.Code,
		ProbeDetail: ProbeResult{Level: h.ProbeLevel, Status: state, Code: h.Code, Reason: h.Reason}.Detail(),
	}
	count, err := c.store.CountAutoSwaps(tenantID)
	if err != nil {
		return
	}
	if _, limitOK := autoSwapAllowed(t, state, count); !limitOK {
		req.ProbeDetail += "；已达每日自动换号上限"
	} else if next, err := c.store.PickManagedAccount(tenantID, old); err != nil {
		req.ProbeDetail += "；池内暂无可用备选账号"
	} else if err := c.switchManagedLocked(ctx, tenantID, old, next, "", autoActor); err != nil {
		req.ProbeDetail += "；自动换号失败"
	} else {
		req.Status, req.NewAccountID, req.ReviewedBy = store.SwapAutoApproved, next, autoActor
	}
	if _, err := c.store.CreateSwapRequest(req); err != nil {
		log.Printf("silent swap record %s: %s", tenantID, oauth.SanitizeError(err))
	}
	c.notifyTenantDevices(tenantID)
}
