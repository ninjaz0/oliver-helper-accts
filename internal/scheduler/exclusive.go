package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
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
	if a.Generation != generation || a.ServerLogin == "active" || a.ServerLogin == "expired" || a.Status == "expired" {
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

const (
	// How long the administrator waits for a computer to read its quota.
	quotaPatience = 12 * time.Second
	// A computer that was heard from this recently renews its own login.
	ownLoginPresence = 3 * 60
)

// InspectExclusive reads a card's quota for the administrator. A computer with
// its own login does it if it is there. Otherwise the server uses the access
// token that this computer uploaded, which does not disturb its owner.
func (c *Coordinator) InspectExclusive(ctx context.Context, id string) (store.ExclusiveCard, error) {
	a, err := c.store.Exclusive(id)
	if err != nil {
		return a, err
	}
	logins, err := c.store.OwnLogins(id)
	if err != nil {
		return a, err
	}
	if len(logins) == 0 {
		return c.CheckExclusive(ctx, id)
	}
	var answer <-chan struct{}
	for _, l := range logins {
		if c.hub.IsOnline(l.DeviceID) {
			answer = c.wantQuota(id)
			c.hub.Send(l.DeviceID, hub.ServerMessage{Type: "grants_updated"})
		}
	}
	if answer != nil {
		select {
		case <-ctx.Done():
			return a, ctx.Err()
		case <-answer:
			return c.store.Exclusive(id)
		case <-time.After(quotaPatience):
		}
	}
	defer c.lockAccount(id)()
	now := c.store.Now().Unix()
	for _, l := range logins {
		if l.ATExpiresAt <= now {
			continue
		}
		if err = c.readOwnQuota(ctx, l); err != nil {
			return a, err
		}
		return c.store.Exclusive(id)
	}
	return a, fmt.Errorf("%w: 电脑不在线，上传的登录也已过期。可以先代为续签再查", store.ErrConflict)
}

// readOwnQuota asks OpenAI from here with a computer's access token.
func (c *Coordinator) readOwnQuota(ctx context.Context, l store.OwnLogin) error {
	began := c.store.Now().UnixMilli()
	res, err := c.oauth.FetchUsageResult(ctx, l.Bundle.AccessToken, l.AccountID, "")
	res.Quota.ReadAt = began
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if blocked(err) {
			if stands, err := c.store.ConfirmFault(l, "blocked"); err != nil || !stands {
				return err
			}
		}
		if wait := askedToWait(err, c.store.Now()); wait > 0 {
			if err := c.store.LoginChecked(l, false, wait); err != nil {
				return err
			}
		}
		return c.store.SaveOwnQuota(l, res.Quota, "额度暂时读取失败，请稍后重试")
	}
	switch {
	case namesAccount(res, l.Email):
		if err := c.store.LoginChecked(l, true, 0); err != nil {
			return err
		}
	case res.Email != "":
		return c.store.SaveOwnQuota(l, res.Quota, "额度与登录的账号不匹配，请重新登录")
	}
	if res.PlanType != "" && store.ExclusivePlan(res.PlanType) != l.Plan {
		if stands, err := c.store.ConfirmFault(l, "plan"); err != nil || !stands {
			return err
		}
		return c.store.SaveOwnQuota(l, res.Quota, "订阅和购买的不同，请确认订阅")
	}
	return c.store.SaveOwnQuota(l, res.Quota, "")
}

// VerifyOwnPlan checks a computer's report that the subscription changed. Only
// the server's own answer takes the card out of use.
func (c *Coordinator) VerifyOwnPlan(ctx context.Context, card, device string) error {
	defer c.lockAccount(card)()
	logins, err := c.store.OwnLogins(card)
	if err != nil {
		return err
	}
	for _, l := range logins {
		if l.DeviceID == device && l.ATExpiresAt > c.store.Now().Unix() {
			return c.readOwnQuota(ctx, l)
		}
	}
	return nil
}

// RenewOwnLogin renews a computer's login from here. That invalidates the
// refresh token which the computer has, so it is only for one that is away and
// whose access token has run out. The computer fetches the new login later.
func (c *Coordinator) RenewOwnLogin(ctx context.Context, card, login, actor string) error {
	defer c.lockAccount(card)()
	logins, err := c.store.OwnLogins(card)
	if err != nil {
		return err
	}
	for _, l := range logins {
		if l.ID != login {
			continue
		}
		now := c.store.Now().Unix()
		if c.hub.IsOnline(l.DeviceID) || l.LastSeen > now-ownLoginPresence {
			return fmt.Errorf("%w: 这台电脑在线，会自己续签", store.ErrConflict)
		}
		if l.ATExpiresAt > now {
			return fmt.Errorf("%w: 这份登录还没有过期，不需要代为续签", store.ErrConflict)
		}
		exchange, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
		defer cancel()
		res, err := c.oauth.Refresh(exchange, l.Bundle.RefreshToken, "")
		if blocked(err) {
			stands, err := c.store.ConfirmRenewalFault(l, "blocked")
			if err != nil {
				return err
			}
			if !stands {
				return fmt.Errorf("%w: 登录或账号资料已更新，请刷新列表", store.ErrConflict)
			}
			return fmt.Errorf("%w: %s", store.ErrConflict, store.NoteBlocked)
		}
		if errors.Is(err, oauth.ErrTerminalAuth) {
			if err := c.store.LoseDeviceLogin(l.TenantID, l.DeviceID, card, l.Version); err != nil {
				return err
			}
			return fmt.Errorf("%w: 这份登录已失效，需要用户在电脑上重新登录", store.ErrConflict)
		}
		if err != nil {
			return fmt.Errorf("%w: 暂时无法续签，请稍后重试", store.ErrConflict)
		}
		in := OwnLoginInput(res)
		named := strings.EqualFold(in.Email, l.Email)
		in.Email = cmp.Or(in.Email, l.Email)
		in.AccountID, in.UserID = cmp.Or(in.AccountID, l.AccountID), cmp.Or(in.UserID, l.UserID)
		in.Bundle.IDToken = cmp.Or(in.Bundle.IDToken, l.Bundle.IDToken)
		in.Bundle.ChatGPTAccountID = cmp.Or(in.Bundle.ChatGPTAccountID, l.AccountID)
		// The new login counts in any case. The old one is used up.
		if err = c.store.RenewOwnLogin(l, in, actor); err != nil {
			return err
		}
		if l.Version++; named {
			// These tokens come from OpenAI itself.
			if err = c.store.LoginChecked(l, true, 0); err != nil {
				return err
			}
		}
		if in.PlanType == "" || store.ExclusivePlan(in.PlanType) == l.Plan {
			return nil
		}
		_, err = c.store.ConfirmFault(l, "plan")
		return err
	}
	return fmt.Errorf("%w: 这份登录已经结束，请刷新列表", store.ErrNotFound)
}

// OwnLoginInput takes the identity from the tokens themselves.
func OwnLoginInput(res *oauth.AuthResult) store.DeviceLoginInput {
	return store.DeviceLoginInput{Bundle: res.Bundle, Email: res.UserInfo.Email, AccountID: res.UserInfo.ChatGPTAccountID, UserID: res.UserInfo.ChatGPTUserID,
		PlanType: res.UserInfo.PlanType, ATExpiresAt: res.ATExpiresAt}
}

type quotaWait struct {
	done  chan struct{}
	until time.Time
}

// wantQuota asks the computers of a card for a reading. The channel closes when
// one arrives.
func (c *Coordinator) wantQuota(card string) <-chan struct{} {
	c.wantedMu.Lock()
	defer c.wantedMu.Unlock()
	now := time.Now()
	for id, w := range c.wanted {
		if now.After(w.until) {
			delete(c.wanted, id)
		}
	}
	w, ok := c.wanted[card]
	if !ok {
		w.done = make(chan struct{})
	}
	w.until = now.Add(quotaPatience)
	if c.wanted == nil {
		c.wanted = map[string]quotaWait{}
	}
	c.wanted[card] = w
	return w.done
}

// WantedQuotas tells a computer which cards it has to read with its own login
// at once: the one that switching waits for, and those that the administrator
// is waiting for.
func (c *Coordinator) WantedQuotas(state store.ExclusiveState) []string {
	c.wantedMu.Lock()
	defer c.wantedMu.Unlock()
	var out []string
	for _, a := range state.ExclusiveAccounts {
		w, ok := c.wanted[a.ID]
		if a.Login == store.LoginDevice && (ok && time.Now().Before(w.until) || state.Wanted != nil && state.Wanted.ID == a.ID) {
			out = append(out, a.ID)
		}
	}
	return out
}

// QuotaArrived ends the wait for a reading.
func (c *Coordinator) QuotaArrived(card string) {
	c.wantedMu.Lock()
	defer c.wantedMu.Unlock()
	if w, ok := c.wanted[card]; ok {
		close(w.done)
		delete(c.wanted, card)
	}
}

type soonRead struct {
	card  string
	asked int64
}

// wantReading has a card read now, so that a computer can go on when its own
// one runs out.
func (c *Coordinator) wantReading(device, card string, itself bool) {
	if itself {
		// Its next look at the state names the card, see WantedQuotas.
		if c.hub != nil {
			c.hub.Send(device, hub.ServerMessage{Type: "grants_updated"})
		}
		return
	}
	c.soonMu.Lock()
	if !slices.ContainsFunc(c.soon, func(r soonRead) bool { return r.card == card }) {
		c.soon = append(c.soon, soonRead{card, c.store.Now().Unix()})
	}
	c.soonMu.Unlock()
	select {
	case c.soonWake <- struct{}{}:
	default:
	}
}

// readSoon reads the cards that wantReading has noted. What it finds can add
// the next one.
func (c *Coordinator) readSoon(ctx context.Context) {
	for ctx.Err() == nil {
		c.soonMu.Lock()
		if len(c.soon) == 0 {
			c.soonMu.Unlock()
			return
		}
		r := c.soon[0]
		c.soon = c.soon[1:]
		c.soonMu.Unlock()
		if c.canAttempt(r.card) {
			c.maintained(ctx, r.card, c.readUnless(ctx, r))
		}
	}
}

// readUnless reads a card if nobody has done so since it was asked for.
func (c *Coordinator) readUnless(ctx context.Context, r soonRead) error {
	defer c.lockAccount(r.card)()
	a, err := c.store.Exclusive(r.card)
	if err != nil || a.CheckedSince(r.asked) {
		return err
	}
	return c.checkExclusiveLocked(ctx, r.card, true)
}

// maintained deals with the outcome of a check that nobody waits for.
func (c *Coordinator) maintained(ctx context.Context, id string, err error) {
	if err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrAccountDeleted) {
		c.recordFailure(id)
		c.reportError(id, "独享账号维护失败")
	}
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
	var began int64 // the check, zero before that
	save := func(plan string, quota store.QuotaSnapshot, reason string, relogin bool) error {
		quota.ReadAt = began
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
				if blocked(err) {
					return fail(store.NoteBlocked, true)
				}
				if errors.Is(err, oauth.ErrTerminalAuth) {
					return fail("授权已失效，请重新授权", true)
				}
				return fail("暂时无法续签，稍后重试", false)
			}
			if plan := res.UserInfo.PlanType; plan != "" && store.ExclusivePlan(plan) == "" {
				return save(plan, store.QuotaSnapshot{}, "续签身份无法确认，请重新授权", true)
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
			if plan := res.UserInfo.PlanType; plan != "" && store.ExclusivePlan(plan) != a.PlanType {
				return save(plan, store.QuotaSnapshot{}, "", true)
			}
			b = res.Bundle
			mayRefresh = false
			refresh = false
		}
		began = c.store.Now().UnixMilli()
		usage, err := c.oauth.FetchUsageResult(ctx, b.AccessToken, a.AccountID, "")
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return context.Canceled
			}
			if blocked(err) {
				return fail(store.NoteBlocked, true)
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
			return save(usage.PlanType, store.QuotaSnapshot{}, store.NoteOtherPlan, true)
		}
		return save(usage.PlanType, usage.Quota, "", false)
	}
}

func (c *Coordinator) runExclusivePass(ctx context.Context) {
	since := c.store.Now().Unix()
	ids, err := c.store.ExclusiveDue(int64(c.cfg.RefreshLead/time.Second), int64(c.cfg.QuotaStaleAfter/time.Second))
	if err != nil {
		c.reportError("", "无法读取独享账号维护列表")
		return
	}
	c.exclusiveWorkers(ctx, ids, func(id string) {
		if c.canAttempt(id) {
			// The list can be a while old when a card's turn comes.
			c.maintained(ctx, id, c.readUnless(ctx, soonRead{id, since + 1}))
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
