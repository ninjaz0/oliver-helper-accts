package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Config tunes background refresh, expiry, and quota intervals.
type Config struct {
	RefreshInterval     time.Duration
	RefreshLead         time.Duration
	ExpiryInterval      time.Duration
	LeaseOfflineTimeout time.Duration
	QuotaInterval       time.Duration
	QuotaStaleAfter     time.Duration
}

// DefaultConfig returns production defaults aligned with docs/design.md.
func DefaultConfig() Config {
	return Config{
		RefreshInterval:     30 * time.Second,
		RefreshLead:         60 * time.Minute,
		ExpiryInterval:      15 * time.Second,
		LeaseOfflineTimeout: 2 * time.Hour,
		QuotaInterval:       2 * time.Minute,
		QuotaStaleAfter:     10 * time.Minute,
	}
}

type backoffState struct {
	failures int
	nextTry  time.Time
}

// Coordinator serializes per-account token operations and runs background maintenance loops.
type Coordinator struct {
	store *store.Store
	oauth *oauth.Client
	hub   *hub.Hub
	cfg   Config

	locksMu  sync.Mutex
	accLocks map[string]*sync.Mutex

	backoffMu sync.Mutex
	backoffs  map[string]backoffState
}

func New(st *store.Store, oa *oauth.Client, h *hub.Hub, cfg Config) *Coordinator {
	def := DefaultConfig()
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = def.RefreshInterval
	}
	if cfg.RefreshLead <= 0 {
		cfg.RefreshLead = def.RefreshLead
	}
	if cfg.ExpiryInterval <= 0 {
		cfg.ExpiryInterval = def.ExpiryInterval
	}
	if cfg.LeaseOfflineTimeout <= 0 {
		cfg.LeaseOfflineTimeout = def.LeaseOfflineTimeout
	}
	if cfg.QuotaInterval <= 0 {
		cfg.QuotaInterval = def.QuotaInterval
	}
	if cfg.QuotaStaleAfter <= 0 {
		cfg.QuotaStaleAfter = def.QuotaStaleAfter
	}
	return &Coordinator{
		store:    st,
		oauth:    oa,
		hub:      h,
		cfg:      cfg,
		accLocks: make(map[string]*sync.Mutex),
		backoffs: make(map[string]backoffState),
	}
}

func (c *Coordinator) lockAccount(accountID string) func() {
	c.locksMu.Lock()
	mu, ok := c.accLocks[accountID]
	if !ok {
		mu = &sync.Mutex{}
		c.accLocks[accountID] = mu
	}
	c.locksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (c *Coordinator) canAttempt(accountID string) bool {
	c.backoffMu.Lock()
	defer c.backoffMu.Unlock()
	b, ok := c.backoffs[accountID]
	if !ok {
		return true
	}
	return !c.store.Now().Before(b.nextTry)
}

func (c *Coordinator) recordFailure(accountID string) {
	c.backoffMu.Lock()
	defer c.backoffMu.Unlock()
	b := c.backoffs[accountID]
	b.failures++
	delay := 30 * time.Second
	for i := 1; i < b.failures && delay < 15*time.Minute; i++ {
		delay *= 2
	}
	if delay > 15*time.Minute {
		delay = 15 * time.Minute
	}
	b.nextTry = c.store.Now().Add(delay)
	c.backoffs[accountID] = b
}

func (c *Coordinator) clearFailure(accountID string) {
	c.backoffMu.Lock()
	delete(c.backoffs, accountID)
	c.backoffMu.Unlock()
}

// RefreshAccount refreshes a server-owned account and broadcasts the new AT to all online Mode A devices.
func (c *Coordinator) RefreshAccount(ctx context.Context, accountID, reason string) (int64, int64, error) {
	unlock := c.lockAccount(accountID)
	defer unlock()

	acc, bundle, err := c.store.GetAccountTokens(accountID)
	if err != nil {
		return 0, 0, err
	}
	if acc.RefreshOwner != store.RefreshOwnerServer {
		return 0, 0, fmt.Errorf("%w: 当前刷新权由 %s 持有，服务端禁止刷新", store.ErrConflict, acc.RefreshOwner)
	}
	if acc.Mode != store.ModeIdle && acc.Mode != store.ModeShared {
		return 0, 0, fmt.Errorf("%w: 当前状态 (%s) 不可刷新", store.ErrConflict, acc.Mode)
	}
	if !bundle.HasRefreshToken() {
		return 0, 0, fmt.Errorf("%w: 该账号缺少 refresh_token，仅支持 AT 导入", store.ErrConflict)
	}

	res, err := c.oauth.Refresh(ctx, bundle.RefreshToken, acc.ProxyURL)
	if err != nil {
		if errors.Is(err, oauth.ErrTerminalAuth) {
			_ = c.store.MarkAccountNeedsRelogin(accountID, err.Error())
			c.clearFailure(accountID)
			return 0, 0, err
		}
		_ = c.store.RecordAccountTransientError(accountID, err.Error())
		c.recordFailure(accountID)
		return 0, 0, err
	}

	if res.Bundle.IDToken == "" {
		res.Bundle.IDToken = bundle.IDToken
	}
	if res.Bundle.ChatGPTAccountID == "" {
		res.Bundle.ChatGPTAccountID = bundle.ChatGPTAccountID
	}

	nextGen, err := c.store.CommitServerRefresh(
		accountID, acc.Generation, res.Bundle,
		res.UserInfo.Email, res.UserInfo.ChatGPTAccountID, res.UserInfo.PlanType,
		res.ATExpiresAt, reason,
	)
	if err != nil {
		return 0, 0, err
	}
	c.clearFailure(accountID)

	// Push updated AT to all online Mode A share devices immediately.
	if acc.Mode == store.ModeShared {
		updatedAcc, err := c.store.GetAccount(accountID)
		if err == nil {
			c.broadcastModeATokens(updatedAcc, res.Bundle)
		}
	}
	return nextGen, res.ATExpiresAt, nil
}

func (c *Coordinator) broadcastModeATokens(acc store.Account, bundle vault.TokenBundle) int {
	grants, err := c.store.ListActiveShareGrantsForAccount(acc.ID)
	if err != nil {
		return 0
	}
	pushed := 0
	for _, g := range grants {
		msg := hub.BuildTokenPush(g, acc, bundle)
		if c.hub.Send(g.DeviceID, msg) {
			_ = c.store.RecordGrantPush(g.ID)
			pushed++
		}
	}
	return pushed
}

// IssueGrant dispatches either Mode A (share) or Mode B (exclusive lease with mandatory pre-rotation).
func (c *Coordinator) IssueGrant(ctx context.Context, accountID, deviceID, kind, scopeTenantID string, minutes int, actor string) (store.Grant, store.Account, bool, error) {
	unlock := c.lockAccount(accountID)
	defer unlock()

	if kind == store.GrantShare {
		g, acc, err := c.store.CreateShareGrant(accountID, deviceID, scopeTenantID, minutes, actor)
		if err != nil {
			return g, acc, false, err
		}
		_, bundle, err := c.store.GetAccountTokens(accountID)
		if err != nil {
			return g, acc, false, err
		}
		pushed := c.hub.Send(deviceID, hub.BuildTokenPush(g, acc, bundle))
		if pushed {
			_ = c.store.RecordGrantPush(g.ID)
		}
		return g, acc, pushed, nil
	}

	// Mode B (Exclusive Lease): validate fast, force-rotate RT once on server, then transfer refresh_owner to device.
	_, acc, err := c.store.ValidateGrantPreconditions(accountID, deviceID, store.GrantLease, scopeTenantID, minutes)
	if err != nil {
		return store.Grant{}, acc, false, err
	}
	_, oldBundle, err := c.store.GetAccountTokens(accountID)
	if err != nil {
		return store.Grant{}, acc, false, err
	}
	res, err := c.oauth.Refresh(ctx, oldBundle.RefreshToken, acc.ProxyURL)
	if err != nil {
		if errors.Is(err, oauth.ErrTerminalAuth) {
			_ = c.store.MarkAccountNeedsRelogin(accountID, "租约发放前强刷失败: "+err.Error())
		} else {
			_ = c.store.RecordAccountTransientError(accountID, "租约发放前强刷失败: "+err.Error())
		}
		return store.Grant{}, acc, false, fmt.Errorf("租约发放前强制刷新 RT 失败: %w", err)
	}
	if res.Bundle.IDToken == "" {
		res.Bundle.IDToken = oldBundle.IDToken
	}
	if res.Bundle.ChatGPTAccountID == "" {
		res.Bundle.ChatGPTAccountID = oldBundle.ChatGPTAccountID
	}

	g, leasedAcc, err := c.store.CreateLeaseGrant(accountID, deviceID, scopeTenantID, minutes, acc.Generation, res.Bundle, res.ATExpiresAt, actor)
	if err != nil {
		return g, leasedAcc, false, err
	}
	pushed := c.hub.Send(deviceID, hub.BuildTokenPush(g, leasedAcc, res.Bundle))
	if pushed {
		_ = c.store.RecordGrantPush(g.ID)
	}
	return g, leasedAcc, pushed, nil
}

// PushCurrentStateToDevice sends the device's current active token or returning lease_return command.
func (c *Coordinator) PushCurrentStateToDevice(deviceID string) bool {
	g, err := c.store.GetActiveGrantForDevice(deviceID)
	if err != nil || g == nil {
		return false
	}
	if g.Status == store.GrantStatusReturning {
		return c.hub.Send(deviceID, hub.ServerMessage{
			Type:      "lease_return",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "租约已到期或被管理员收回，请上传最新凭据并清空本地文件",
		})
	}
	acc, bundle, err := c.store.GetAccountTokens(g.AccountID)
	if err != nil {
		return false
	}
	if c.hub.Send(deviceID, hub.BuildTokenPush(*g, acc, bundle)) {
		_ = c.store.RecordGrantPush(g.ID)
		return true
	}
	return false
}

// CheckAccountUsage probes /backend-api/wham/usage and persists the quota snapshot.
func (c *Coordinator) CheckAccountUsage(ctx context.Context, accountID string) (store.QuotaSnapshot, error) {
	acc, bundle, err := c.store.GetAccountTokens(accountID)
	if err != nil {
		return store.QuotaSnapshot{}, err
	}
	cgAccID := bundle.ChatGPTAccountID
	if cgAccID == "" {
		cgAccID = acc.ChatGPTAccountID
	}
	q, err := c.oauth.FetchUsage(ctx, bundle.AccessToken, cgAccID, acc.ProxyURL)
	if err != nil {
		return store.QuotaSnapshot{}, err
	}
	if err := c.store.SaveAccountQuota(accountID, q); err != nil {
		return store.QuotaSnapshot{}, err
	}
	return q, nil
}

// RunTick executes one refresh + expiry cycle (exported for deterministic tests).
func (c *Coordinator) RunTick(ctx context.Context) {
	c.runRefreshPass(ctx)
	c.runExpiryPass()
}

func (c *Coordinator) runRefreshPass(ctx context.Context) {
	candidates, err := c.store.ListRefreshCandidates(int64(c.cfg.RefreshLead.Seconds()))
	if err != nil {
		log.Printf("scheduler refresh list error: %v", err)
		return
	}
	for _, acc := range candidates {
		if ctx.Err() != nil {
			return
		}
		if !c.canAttempt(acc.ID) {
			continue
		}
		if _, _, err := c.RefreshAccount(ctx, acc.ID, "定时提前续签"); err != nil {
			log.Printf("scheduler refresh account %s failed: %v", acc.ID, err)
		}
	}
}

func (c *Coordinator) runExpiryPass() {
	expiredShares, returningLeases, lostLeases, err := c.store.ExpireGrants(int64(c.cfg.LeaseOfflineTimeout.Seconds()))
	if err != nil {
		log.Printf("scheduler expiry pass error: %v", err)
		return
	}
	for _, g := range expiredShares {
		c.hub.Send(g.DeviceID, hub.ServerMessage{
			Type:      "wipe",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "共享授权已到期",
		})
	}
	for _, g := range returningLeases {
		c.hub.Send(g.DeviceID, hub.ServerMessage{
			Type:      "lease_return",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "独占租约已到期或已发起收回，请回传最新凭据并清空本地文件",
		})
	}
	for _, g := range lostLeases {
		c.hub.Send(g.DeviceID, hub.ServerMessage{
			Type:      "wipe",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "租约失联已失效，请清除本地凭据",
		})
	}
}

func (c *Coordinator) runQuotaPass(ctx context.Context) {
	candidates, err := c.store.ListQuotaCandidates(int64(c.cfg.QuotaStaleAfter.Seconds()))
	if err != nil {
		return
	}
	for _, acc := range candidates {
		if ctx.Err() != nil {
			return
		}
		_, _ = c.CheckAccountUsage(ctx, acc.ID)
	}
}

// Run starts the background refresh, lease expiry, and quota polling goroutines until ctx is cancelled.
func (c *Coordinator) Run(ctx context.Context) {
	refreshTicker := time.NewTicker(c.cfg.RefreshInterval)
	expiryTicker := time.NewTicker(c.cfg.ExpiryInterval)
	quotaTicker := time.NewTicker(c.cfg.QuotaInterval)
	defer refreshTicker.Stop()
	defer expiryTicker.Stop()
	defer quotaTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-refreshTicker.C:
			c.runRefreshPass(ctx)
		case <-expiryTicker.C:
			c.runExpiryPass()
		case <-quotaTicker.C:
			c.runQuotaPass(ctx)
		}
	}
}
