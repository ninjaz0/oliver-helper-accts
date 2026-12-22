package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// DefaultL3Cooldown bounds deep /codex/responses probes per account.
const DefaultL3Cooldown = 60 * time.Second

// ProbeResult is the outcome of a health probe returned to callers and the UI.
type ProbeResult struct {
	AccountID string               `json:"accountId"`
	Level     string               `json:"level"`
	Status    string               `json:"status"`
	Code      string               `json:"code"`
	Reason    string               `json:"reason"`
	CheckedAt string               `json:"checkedAt"`
	Cached    bool                 `json:"cached"`
	Quota     *store.QuotaSnapshot `json:"quota,omitempty"`
}

// Detail is the one-line diagnostic stored with swap requests.
func (r ProbeResult) Detail() string {
	level := map[string]string{oauth.ProbeL1Refresh: "L1", oauth.ProbeL2Usage: "L2", oauth.ProbeL3Responses: "L3"}[r.Level]
	if level == "" {
		level = r.Level
	}
	out := fmt.Sprintf("%s · %s", level, r.Status)
	if r.Code != "" {
		out += " · " + r.Code
	}
	if r.Reason != "" {
		out += " · " + r.Reason
	}
	return out
}

type l3Entry struct {
	at         time.Time
	generation int64
	result     ProbeResult
}

type healthState struct {
	mu       sync.Mutex
	cooldown time.Duration
	l3       map[string]l3Entry
}

func (c *Coordinator) healthState() *healthState {
	c.healthOnce.Do(func() {
		c.health = &healthState{cooldown: DefaultL3Cooldown, l3: map[string]l3Entry{}}
	})
	return c.health
}

// SetL3Cooldown overrides the per-account deep probe cooldown (tests, ops).
func (c *Coordinator) SetL3Cooldown(d time.Duration) {
	h := c.healthState()
	h.mu.Lock()
	h.cooldown = d
	h.mu.Unlock()
}

func (c *Coordinator) cachedL3(accountID string, generation int64) (ProbeResult, bool) {
	h := c.healthState()
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.l3[accountID]
	if !ok || h.cooldown <= 0 || e.generation != generation || c.store.Now().Sub(e.at) >= h.cooldown {
		return ProbeResult{}, false
	}
	r := e.result
	r.Cached = true
	return r, true
}

func (c *Coordinator) rememberL3(r ProbeResult, generation int64) {
	h := c.healthState()
	h.mu.Lock()
	h.l3[r.AccountID] = l3Entry{at: c.store.Now(), generation: generation, result: r}
	h.mu.Unlock()
}

func (c *Coordinator) invalidateL3(accountID string) {
	h := c.healthState()
	h.mu.Lock()
	delete(h.l3, accountID)
	h.mu.Unlock()
}

// probeFn performs one probe with the given access token. A nil error with
// usage set means a successful L2 response.
type probeFn func(ctx context.Context, accessToken, chatgptAccountID, proxyURL string) (*oauth.UsageResult, error)

func (c *Coordinator) usageProbe(ctx context.Context, at, cg, proxy string) (*oauth.UsageResult, error) {
	res, err := c.oauth.FetchUsageResult(ctx, at, cg, proxy)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Coordinator) responsesProbe(ctx context.Context, at, cg, proxy string) (*oauth.UsageResult, error) {
	return nil, c.oauth.ProbeCodexResponses(ctx, at, cg, proxy)
}

func chatgptID(acc store.Account, bundle vault.TokenBundle) string {
	if bundle.ChatGPTAccountID != "" {
		return bundle.ChatGPTAccountID
	}
	return acc.ChatGPTAccountID
}

// probeLocked runs one probe level under the account lock, verifying plain
// 401s with a single refresh when (and only when) the server owns the RT.
// It returns both the persisted ProbeResult and rawStatus (this level's own
// classification before merging with deeper persisted verdicts).
func (c *Coordinator) probeLocked(ctx context.Context, acc store.Account, bundle vault.TokenBundle, level string) (ProbeResult, string, *oauth.UsageResult, error) {
	fn := c.usageProbe
	if level == oauth.ProbeL3Responses {
		fn = c.responsesProbe
	}
	now := c.store.Now()
	pctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	usage, probeErr := fn(pctx, bundle.AccessToken, chatgptID(acc, bundle), acc.ProxyURL)
	cancel()

	var cl oauth.Classification
	count401 := false
	if probeErr == nil {
		cl = oauth.Classification{Status: oauth.HealthHealthy}
	} else {
		cl = oauth.ClassifyError(probeErr, now)
		if cl.NeedsRefreshVerify {
			count401 = true
			switch {
			case acc.RefreshOwner != store.RefreshOwnerServer:
				// Mode B: the device owns the RT. Never refresh; record only.
				cl = oauth.Classification{Status: oauth.HealthProbeError, Code: "http_401_leased", Reason: "独占租约期间仅记录，待归还后复核", HTTPStatus: 401}
			case acc.HasRefreshToken && (acc.Mode == store.ModeIdle || acc.Mode == store.ModeShared):
				_, refreshed, rerr := c.refreshLocked(ctx, acc, bundle, "健康探测 401 刷新复核", false)
				if rerr != nil {
					rcl := oauth.ClassifyError(rerr, now)
					if rcl.Status == oauth.HealthAuthInvalid || rcl.Status == oauth.HealthBanned {
						cl, level = rcl, oauth.ProbeL1Refresh
					} else {
						cl = oauth.Classification{Status: oauth.HealthProbeError, Code: "refresh_verify_failed", Reason: "刷新复核失败，暂不判定"}
					}
					break
				}
				if fresh, err := c.store.GetAccount(acc.ID); err == nil {
					acc = fresh
				}
				pctx, cancel := context.WithTimeout(ctx, 25*time.Second)
				usage, probeErr = fn(pctx, refreshed.Bundle.AccessToken, chatgptID(acc, refreshed.Bundle), acc.ProxyURL)
				cancel()
				if probeErr == nil {
					cl, count401 = oauth.Classification{Status: oauth.HealthHealthy}, false
				} else if cl = oauth.ClassifyError(probeErr, now); cl.HTTPStatus == 401 {
					cl = oauth.Classification{Status: oauth.HealthAuthInvalid, Code: "http_401_after_refresh", Reason: "刷新后仍鉴权失败", HTTPStatus: 401}
				}
			}
		}
		if acc.RefreshOwner != store.RefreshOwnerServer && cl.Status == oauth.HealthAuthInvalid {
			cl = oauth.Classification{Status: oauth.HealthProbeError, Code: cl.Code, Reason: "独占租约期间仅记录，待归还后复核", HTTPStatus: cl.HTTPStatus}
		}
	}

	if cl.Status == oauth.HealthProbeError && (cl.HTTPStatus == 0 || cl.HTTPStatus >= 500) {
		c.reportError(acc.ID, cl.Code+" "+cl.Reason)
	}
	h, _ := c.store.GetAccountHealth(acc.ID)
	upd := store.HealthUpdate{AccountID: acc.ID, ProbeLevel: level, Count401: count401}
	if usage != nil {
		if err := c.store.SaveAccountQuota(acc.ID, usage.Quota); err != nil {
			return ProbeResult{}, "", usage, err
		}
		sample := usage.Quota
		sample.SamplePlanType = usage.PlanType
		c.emitQuotaSample(acc.ID, c.store.Now().Unix(), sample)
		expected := h.ExpectedPlanType
		if expected == "" && oauth.IsPaidPlan(acc.PlanType) {
			expected = acc.PlanType
		}
		cl = oauth.ClassifyUsage(*usage, expected, now)
		upd.ObservedPlan = usage.PlanType
		if upd.ObservedPlan == "" {
			upd.ObservedPlan = acc.PlanType
		}
	}
	upd.Status, upd.Code, upd.Reason, upd.ResetAt, upd.Strike403 = cl.Status, cl.Code, cl.Reason, cl.ResetAt, cl.Strike403
	saved, err := c.store.ApplyAccountHealth(upd)
	if err != nil {
		return ProbeResult{}, "", usage, err
	}
	if cl.TeamLinked {
		if ids, err := c.store.MarkTeamLinkedBanned(acc.ChatGPTAccountID, acc.ID, cl.Code, "同工作区账号已停用"); err != nil {
			if errors.Is(err, store.ErrAccountDeleted) {
				return ProbeResult{}, "", nil, err
			}
			c.reportError("", oauth.SanitizeError(err))
			log.Printf("team-linked ban for %s: %s", acc.ID, oauth.SanitizeError(err))
		} else if len(ids) > 0 {
			log.Printf("account %s: workspace deactivated, linked %d accounts", acc.ID, len(ids))
		}
	}
	res := ProbeResult{AccountID: acc.ID, Level: level, Status: saved.Status, Code: saved.Code, Reason: saved.Reason, CheckedAt: store.FormatTime(saved.CheckedAt)}
	if usage != nil {
		q := usage.Quota
		res.Quota = &q
	}
	return res, cl.Status, usage, probeErr
}

// emitQuotaSample hands a persisted quota snapshot to the optional
// OnQuotaSample observer. The observer is non-blocking by contract; a panic
// in it is recovered so it can never affect probing, health or locking.
func (c *Coordinator) emitQuotaSample(accountID string, sampledAt int64, q store.QuotaSnapshot) {
	fn := c.OnQuotaSample
	if fn == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("quota sample hook panic for %s: %v", accountID, r)
		}
	}()
	fn(accountID, sampledAt, q)
}

// recordRefreshHealth is the L1 hook called from every server-side refresh.
func (c *Coordinator) recordRefreshHealth(acc store.Account, err error) {
	upd := store.HealthUpdate{AccountID: acc.ID, ProbeLevel: oauth.ProbeL1Refresh}
	if err == nil {
		upd.Status, upd.SoftRecover = oauth.HealthHealthy, true
	} else {
		if errors.Is(err, context.Canceled) {
			return
		}
		cl := oauth.ClassifyError(err, c.store.Now())
		// Terminal account outcomes (invalid_grant, revoked, banned) are account
		// state, not server faults; only transport and upstream 5xx failures belong
		// in the error inbox, matching probeLocked.
		if cl.Status == oauth.HealthProbeError && (cl.HTTPStatus == 0 || cl.HTTPStatus >= 500) {
			c.reportError(acc.ID, oauth.SanitizeError(err))
		}
		if cl.NeedsRefreshVerify && cl.Status == oauth.HealthProbeError {
			cl.Code, cl.Reason = "refresh_http_401", "刷新被拒绝，待复核"
		}
		if cl.HTTPStatus == 429 && cl.Status == oauth.HealthRateLimited {
			cl.Status, cl.Code, cl.Reason, cl.ResetAt = oauth.HealthProbeError, "oauth_rate_limited", "令牌接口限流，暂不判定账号限流", 0
		}
		upd.Status, upd.Code, upd.Reason, upd.ResetAt = cl.Status, cl.Code, cl.Reason, cl.ResetAt
		if cl.TeamLinked {
			_, _ = c.store.MarkTeamLinkedBanned(acc.ChatGPTAccountID, acc.ID, cl.Code, "同工作区账号已停用")
		}
	}
	if _, err := c.store.ApplyAccountHealth(upd); err != nil && !errors.Is(err, store.ErrNotFound) {
		c.reportError("", oauth.SanitizeError(err))
		log.Printf("record L1 health for %s: %s", acc.ID, oauth.SanitizeError(err))
	}
}

// ProbeAccount runs L2 and, when deep is set and L2 is healthy, L3 (subject
// to the per-account cooldown). triggerSwap runs the silent swap pass after
// the account lock is released when the result is severe.
func (c *Coordinator) ProbeAccount(ctx context.Context, accountID string, deep, triggerSwap bool) (ProbeResult, error) {
	res, err := c.probeAccount(ctx, accountID, deep)
	if err == nil && triggerSwap && store.IsSevereHealth(res.Status) {
		c.RunSilentSwapPass(ctx)
	}
	return res, err
}

func (c *Coordinator) probeAccount(ctx context.Context, accountID string, deep bool) (ProbeResult, error) {
	defer c.lockAccount(accountID)()
	acc, bundle, err := c.store.GetAccountTokens(accountID)
	if err != nil {
		return ProbeResult{}, err
	}
	res, rawStatus, _, err := c.probeLocked(ctx, acc, bundle, oauth.ProbeL2Usage)
	if res.AccountID == "" {
		return res, err
	}
	if !deep || rawStatus != oauth.HealthHealthy {
		return res, nil
	}
	if c.afterL2Probe != nil {
		c.afterL2Probe()
	}
	acc, bundle, err = c.store.GetAccountTokens(accountID)
	if err != nil {
		if errors.Is(err, store.ErrAccountDeleted) {
			return ProbeResult{}, err
		}
		return res, nil
	}
	if cached, ok := c.cachedL3(accountID, acc.Generation); ok {
		return cached, nil
	}
	l3, _, _, err := c.probeLocked(ctx, acc, bundle, oauth.ProbeL3Responses)
	if l3.AccountID == "" {
		return res, err
	}
	l3.Quota = res.Quota
	c.rememberL3(l3, acc.Generation)
	return l3, nil
}

// checkUsageHealth is the L2 path behind CheckAccountUsage.
func (c *Coordinator) checkUsageHealth(ctx context.Context, accountID string) (store.QuotaSnapshot, error) {
	unlock := c.lockAccount(accountID)
	acc, bundle, err := c.store.GetAccountTokens(accountID)
	if err != nil {
		unlock()
		return store.QuotaSnapshot{}, err
	}
	res, _, usage, err := c.probeLocked(ctx, acc, bundle, oauth.ProbeL2Usage)
	unlock()
	if err != nil && usage != nil {
		return store.QuotaSnapshot{}, err
	}
	if store.IsSevereHealth(res.Status) {
		c.RunSilentSwapPass(ctx)
	}
	if usage == nil {
		if err == nil {
			err = errors.New("额度查询失败")
		}
		return store.QuotaSnapshot{}, err
	}
	return usage.Quota, nil
}

// runHealthPass recovers expired rate limits, performs silent swaps for
// managed tenants and renews auto-dispatched shares.
func (c *Coordinator) runHealthPass(ctx context.Context) {
	if _, err := c.store.RecoverExpiredRateLimits(); err != nil {
		c.reportError("", oauth.SanitizeError(err))
		log.Printf("health pass: %s", oauth.SanitizeError(err))
	}
	c.RunSilentSwapPass(ctx)
	c.RenewAutoGrants(ctx)
}
