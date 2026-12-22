package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Commit only results returned directly by the provider's code exchange or
// refresh. Never accept user-supplied token bundles in the exclusive flow.
func (c *Coordinator) saveExclusiveAuth(a store.ExclusiveCard, res *oauth.AuthResult, refresh bool, actor string, guard *store.LoginGuard) error {
	ui := res.UserInfo
	b := res.Bundle
	source := "login"
	if refresh {
		source = "refresh"
		ui.Email = cmp.Or(ui.Email, a.Email)
		ui.ChatGPTUserID = cmp.Or(ui.ChatGPTUserID, a.UserID)
		ui.ChatGPTAccountID = cmp.Or(ui.ChatGPTAccountID, a.AccountID)
		ui.PlanType = cmp.Or(ui.PlanType, a.PlanType)
		b.ChatGPTAccountID = cmp.Or(b.ChatGPTAccountID, a.AccountID)
	}
	access := oauth.ExtractUserInfo("", b.AccessToken)
	if ui.PlanType != "" && store.ExclusivePlan(ui.PlanType) == "" {
		return fmt.Errorf("%w: 当前登录的套餐无法用于独享账号，请确认 Plus 或 Pro 工作区", store.ErrInvalid)
	}
	if (access.ChatGPTAccountID != "" && access.ChatGPTAccountID != ui.ChatGPTAccountID) ||
		(access.ChatGPTUserID != "" && access.ChatGPTUserID != ui.ChatGPTUserID) ||
		(access.PlanType != "" && store.ExclusivePlan(access.PlanType) != store.ExclusivePlan(ui.PlanType)) ||
		(access.Email != "" && !strings.EqualFold(access.Email, ui.Email)) {
		return fmt.Errorf("%w: 授权返回的用户或工作区不一致", store.ErrConflict)
	}
	return c.store.SaveExclusiveLogin(a.ID, a.Generation, store.AccountUpsertInput{
		Email: ui.Email, ChatGPTAccountID: ui.ChatGPTAccountID, ChatGPTUserID: ui.ChatGPTUserID, PlanType: ui.PlanType,
		ATExpiresAt: res.ATExpiresAt, Bundle: b, Actor: actor, SourceKind: source, Login: guard,
	})
}

// CompleteExclusive reports the commit independently from the quota
// probe. Once credentials have rotated, retry only the probe.
func (c *Coordinator) CompleteExclusive(ctx context.Context, id string, generation int64, res *oauth.AuthResult, actor string, guard store.LoginGuard) (saved bool, err error) {
	defer c.lockAccount(id)()
	a, err := c.store.Exclusive(id)
	if err != nil {
		return false, err
	}
	if a.Generation != generation || (a.Status != "pending" && a.Status != "needs_relogin") {
		return false, fmt.Errorf("%w: 该账号已授权、已到期或授权已变更", store.ErrConflict)
	}
	if a.AccountID == "" && store.ExclusivePlan(res.UserInfo.PlanType) == "" {
		return false, fmt.Errorf("%w: 首次授权须确认 Plus 或 Pro 套餐，请核对工作区后重试", store.ErrInvalid)
	}
	if err = c.saveExclusiveAuth(a, res, false, actor, &guard); err != nil {
		return false, err
	}
	c.clearFailure(id)
	return true, c.checkExclusiveLocked(ctx, id, false)
}

func (c *Coordinator) CheckExclusive(ctx context.Context, id string) (store.ExclusiveCard, error) {
	defer c.lockAccount(id)()
	if err := c.checkExclusiveLocked(ctx, id, true); err != nil {
		return store.ExclusiveCard{}, err
	}
	return c.store.Exclusive(id)
}

// How soon a card's quota may be read again at an owner's request.
const exclusiveRefreshInterval = 15

// RefreshExclusive reads a card's quota again for a device of its owner.
// Repeated or simultaneous requests share one upstream read, and a card that
// keeps failing keeps its back-off.
func (c *Coordinator) RefreshExclusive(ctx context.Context, tenant, device, id string) error {
	// Authorize before waiting for the card's lock.
	due, err := c.store.ExclusiveRefreshable(tenant, device, id, exclusiveRefreshInterval)
	if err != nil || !due {
		return err
	}
	defer c.lockAccount(id)()
	due, err = c.store.ExclusiveRefreshable(tenant, device, id, exclusiveRefreshInterval)
	if err != nil || !due || !c.canAttempt(id) {
		return err
	}
	return c.checkExclusiveLocked(ctx, id, true)
}

// Exclusive checks must not call the shared-pool health scanner or its swap
// hooks. Rotation and the immediately following usage check share one lock.
func (c *Coordinator) checkExclusiveLocked(ctx context.Context, id string, mayRefresh bool) error {
	a, err := c.store.Exclusive(id)
	if err != nil {
		return err
	}
	if a.Status == "pending" || a.Status == "expired" || a.Status == "needs_relogin" {
		return fmt.Errorf("%w: 账号未授权、已失效或已到期", store.ErrConflict)
	}
	save := func(plan string, quota store.QuotaSnapshot, reason string, relogin bool) error {
		complete, err := c.store.SaveExclusiveQuota(a, plan, quota, reason, relogin)
		if err == nil {
			if complete || relogin {
				c.clearFailure(id)
			} else {
				c.recordFailure(id)
			}
			if a.TenantID != "" {
				return c.store.EvaluateExclusive(a.TenantID)
			}
		}
		return err
	}
	fail := func(reason string, relogin bool) error {
		return save("", store.QuotaSnapshot{}, reason, relogin)
	}
	b, err := c.store.ExclusiveTokens(a)
	if err != nil {
		return err
	}
	lead := min(int64(c.cfg.RefreshLead/time.Second), max(int64(1), (a.ATExpiresAt-a.AuthorizedAt)/3))
	refresh := mayRefresh && a.ATExpiresAt-c.store.Now().Unix() <= lead
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		if refresh {
			// A disconnect after a successful rotation must not discard its result.
			exchange, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
			res, err := c.oauth.Refresh(exchange, b.RefreshToken, "")
			cancel()
			if err != nil {
				if errors.Is(err, oauth.ErrTerminalAuth) {
					return fail("授权已失效，请重新授权", true)
				}
				return fail("暂时无法续签，稍后重试", false)
			}
			res.Bundle.IDToken = cmp.Or(res.Bundle.IDToken, b.IDToken)
			if err = c.saveExclusiveAuth(a, res, true, "scheduler", nil); err != nil {
				if errors.Is(err, store.ErrAccountDeleted) {
					c.revokeDeletedRotation(a.ID, a.Generation, a.AccountID, a.UserID, "", res)
				}
				if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrInvalid) {
					return fail("续签身份无法确认，请重新授权", true)
				}
				return err
			}
			a, err = c.store.Exclusive(id)
			if err != nil {
				return err
			}
			if a.Status == "expired" {
				return store.ErrConflict
			}
			b = res.Bundle
			mayRefresh = false
			refresh = false
		}
		usage, err := c.oauth.FetchUsageResult(ctx, b.AccessToken, a.AccountID, "")
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return context.Canceled
			}
			var up *oauth.UpstreamError
			if errors.As(err, &up) && up.Status == http.StatusUnauthorized {
				if mayRefresh {
					refresh = true
					continue
				}
				return fail("当前授权无法读取额度，请重新授权", true)
			}
			return fail("额度暂时读取失败，请稍后重试", false)
		}
		if usage.IdentityMalformed {
			return fail("额度响应格式异常，请重新核验", false)
		}
		if (usage.AccountID != "" && usage.AccountID != a.AccountID) || (usage.Email != "" && !strings.EqualFold(usage.Email, a.Email)) {
			return fail("额度与授权账号不匹配，请重新授权", true)
		}
		// An explicit other plan is a verdict, not an outage. Stop delivery
		// until the administrator confirms the subscription again.
		if usage.PlanType != "" && store.ExclusivePlan(usage.PlanType) == "" {
			return fail("额度返回的套餐不是 Plus 或 Pro，请确认订阅后重新授权", true)
		}
		return save(usage.PlanType, usage.Quota, "", false)
	}
}

func (c *Coordinator) runExclusivePass(ctx context.Context) {
	ids, err := c.store.ExclusiveDue(int64(c.cfg.RefreshLead/time.Second), int64(c.cfg.QuotaStaleAfter/time.Second))
	if err != nil {
		c.reportError("", "无法读取独享账号维护列表")
		return
	}
	c.exclusiveWorkers(ctx, ids, func(id string) {
		if !c.canAttempt(id) {
			return
		}
		if _, err := c.CheckExclusive(ctx, id); err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrAccountDeleted) {
			c.recordFailure(id)
			c.reportError(id, "独享账号维护失败")
		}
	})
}

const exclusiveConcurrency = 4

func (c *Coordinator) exclusiveWorkers(ctx context.Context, ids []string, check func(string)) {
	var wg sync.WaitGroup
	jobs := make(chan string)
	c.exclusiveQueued.Store(int64(len(ids)))
	defer c.exclusiveQueued.Store(0)
	for range min(exclusiveConcurrency, len(ids)) {
		wg.Go(func() {
			if c.Recorder != nil {
				defer c.Recorder.RecoverGo("scheduler")
			}
			for id := range jobs {
				c.exclusiveQueued.Add(-1)
				if ctx.Err() == nil {
					check(id)
				}
			}
		})
	}
	defer wg.Wait()
	defer close(jobs)
	for _, id := range ids {
		select {
		case <-ctx.Done():
			return
		case jobs <- id:
		}
	}
}

// The tenant lock is held by the caller. A newly connected socket also
// needs its current credentials when the grant was preassigned at login.
func (c *Coordinator) EnsureExclusiveDeviceGrant(tenant, device string) (bool, error) {
	before, _, err := c.store.CheckActiveGrantValid(device)
	if err != nil {
		return false, err
	}
	if err = c.store.EnsureExclusiveDeviceGrant(tenant, device); err != nil {
		return false, err
	}
	cur, valid, err := c.store.CheckActiveGrantValid(device)
	if err != nil || !valid || cur == nil || !store.IsExclusiveID(cur.AccountID) {
		return false, err
	}
	if before != nil && before.ID == cur.ID {
		return c.PushCurrentStateToDevice(device), nil
	}
	return c.hub.IsOnline(device), nil
}

func (c *Coordinator) deliverExclusive(e store.ExclusiveDelivery) {
	if c.hub == nil {
		return
	}
	// V2 retires the current route when it offers a change or a wipe.
	c.hub.Send(e.DeviceID, hub.ServerMessage{Type: "grants_updated"})
	switch {
	case e.Current.ID != "":
		c.PushReplacement(e.Previous.ID, e.Current)
	case e.Previous.ID != "":
		c.notifyReleased(store.GrantStatusRevoked, e.Previous, "独享账号已到期或授权已失效")
	case e.Refresh:
		c.PushCurrentStateToDevice(e.DeviceID)
	}
}
