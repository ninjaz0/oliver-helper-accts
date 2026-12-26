package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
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

type accountLock struct {
	sync.Mutex
	refs int // guarded by locksMu, includes waiters
}

// Coordinator serializes per-account token operations and runs background maintenance loops.
type Coordinator struct {
	exclusiveQueued atomic.Int64
	Recorder        interface {
		Record(context.Context, string, string, string, map[string]string)
		RecoverGo(string)
	}
	// OnQuotaSample, when set, receives every quota snapshot persisted from a
	// successful L2 /wham/usage probe. It must never block (e.g. hand off to
	// usagestore.EnqueueQuotaSample); panics are recovered. It is observation
	// only: it never triggers upstream calls, refreshes or health changes.
	OnQuotaSample func(accountID string, sampledAt int64, q store.QuotaSnapshot)

	store *store.Store
	oauth *oauth.Client
	hub   *hub.Hub
	cfg   Config

	revokeWake chan struct{}
	locksMu    sync.Mutex
	accLocks   map[string]*accountLock

	backoffMu sync.Mutex
	backoffs  map[string]backoffState

	usageMu     sync.Mutex
	usageActive map[string]struct{}

	wantedMu sync.Mutex
	wanted   map[string]quotaWait // cards whose quota the administrator asked for

	soonMu   sync.Mutex
	soon     []soonRead // exclusive cards to read now, see wantReading
	soonWake chan struct{}

	checkWake  chan struct{} // see WakeLoginChecks
	checkMu    sync.Mutex
	checkFrom  time.Time // the present round of CheckOwnLogins
	checkAsked int       // how often it has asked in that round

	healthOnce   sync.Once
	health       *healthState
	afterL2Probe func() // test hook invoked between L2 and L3 in probeAccount
}

func New(st *store.Store, oa *oauth.Client, h *hub.Hub, cfg Config) *Coordinator {
	st.SetOAuthRedactors(oauth.SanitizeText, oauth.RedactProxyURL)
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
	st.SetLeaseOfflineTimeout(int64(cfg.LeaseOfflineTimeout.Seconds()))
	c := &Coordinator{
		store:       st,
		oauth:       oa,
		hub:         h,
		cfg:         cfg,
		accLocks:    make(map[string]*accountLock),
		revokeWake:  make(chan struct{}, 1),
		backoffs:    make(map[string]backoffState),
		usageActive: make(map[string]struct{}),
		soonWake:    make(chan struct{}, exclusiveConcurrency),
		checkWake:   make(chan struct{}, 1),
	}
	st.OnExclusiveDelivery = c.deliverExclusive
	st.OnExclusiveWanted = c.wantReading
	return c
}

func (c *Coordinator) lockAccount(accountID string) func() {
	return c.lockKey("account:" + accountID)
}

func (c *Coordinator) lockKey(key string) func() {
	c.locksMu.Lock()
	mu, ok := c.accLocks[key]
	if !ok {
		mu = &accountLock{}
		c.accLocks[key] = mu
	}
	mu.refs++
	c.locksMu.Unlock()
	mu.Lock()
	return func() {
		mu.Unlock()
		c.locksMu.Lock()
		mu.refs--
		if mu.refs == 0 {
			delete(c.accLocks, key)
		}
		c.locksMu.Unlock()
	}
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

// UpsertReauthAccount serializes all replacements with refresh and grant issuance.
// Forced imports preflight the original token before consuming it upstream.
func (c *Coordinator) UpsertReauthAccount(in store.AccountUpsertInput) (string, string, []string, error) {
	// A stale ID token must not conceal the identity of a different access
	// token in an imported auth.json. Check before consuming its RT.
	if in.SourceKind == "import" {
		access := oauth.ExtractUserInfo("", in.Bundle.AccessToken)
		if (access.ChatGPTAccountID != "" && in.ChatGPTAccountID != "" && access.ChatGPTAccountID != in.ChatGPTAccountID) ||
			(access.ChatGPTUserID != "" && in.ChatGPTUserID != "" && access.ChatGPTUserID != in.ChatGPTUserID) {
			return "", "", nil, fmt.Errorf("%w: 导入的访问令牌与身份令牌不属于同一账号", store.ErrConflict)
		}
	}
	if in.SourceKind == "import" && in.Bundle.HasRefreshToken() {
		defer c.lockLogin(in.Bundle.RefreshToken)()
	}
	if in.ReauthAccountID != "" {
		defer c.lockAccount(in.ReauthAccountID)()
	}
	if in.Login != nil {
		if err := c.store.CheckLogin(*in.Login, in.ReauthAccountID); err != nil {
			return "", "", nil, err
		}
	}
	var pf store.ImportPreflight
	var refreshRes *oauth.AuthResult
	if in.ForceRefresh && in.Bundle.HasRefreshToken() {
		var err error
		pf, err = c.store.PreflightAccountImport(in)
		if err != nil {
			return "", "", nil, err
		}
		in.SourceRTFingerprint = pf.SourceFingerprint
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		res, err := c.oauth.Refresh(ctx, in.Bundle.RefreshToken, in.ProxyURL)
		cancel()
		if err != nil {
			return "", "", nil, fmt.Errorf("%w: %s", ErrImportRefresh, oauth.SanitizeError(err))
		}
		// Keep the answer as it came. The ID token added below is only from the
		// submitted form, which may still be rejected.
		answer := *res
		refreshRes = &answer
		in.Email = cmp.Or(res.UserInfo.Email, in.Email)
		in.ChatGPTAccountID = cmp.Or(res.UserInfo.ChatGPTAccountID, in.ChatGPTAccountID)
		in.ChatGPTUserID = cmp.Or(res.UserInfo.ChatGPTUserID, in.ChatGPTUserID)
		in.OrgID = cmp.Or(res.UserInfo.OrgID, in.OrgID)
		in.PlanType = cmp.Or(res.UserInfo.PlanType, in.PlanType)
		res.Bundle.IDToken = cmp.Or(res.Bundle.IDToken, in.Bundle.IDToken)
		in.Bundle, in.ATExpiresAt = res.Bundle, res.ATExpiresAt
	}
	var standbyDevices []string
	in.OnStandbyDevices = func(ids []string) { standbyDevices = append([]string{}, ids...) }
	id, prev, devices, err := c.store.UpsertAccount(in)
	if err != nil {
		if pf.Managed && refreshRes != nil && refreshRes.RotatedRT && refreshRes.Bundle.HasRefreshToken() {
			// A forced reauth already rotated this account's live server-owned RT.
			// Never drop the new RT: either preserve it on the still-active account
			// (keeping concurrent metadata edits intact) or queue revocation if deleted.
			if pf.ChatGPTUserID == "" || refreshRes.UserInfo.ChatGPTUserID == "" || refreshRes.UserInfo.ChatGPTUserID == pf.ChatGPTUserID {
				preserved, pErr := c.store.PreserveManagedRotation(
					in.ReauthAccountID, pf.Generation, pf.SourceFingerprint, pf.ChatGPTAccountID, pf.ChatGPTUserID,
					refreshRes.Bundle, refreshRes.UserInfo.Email, refreshRes.UserInfo.ChatGPTAccountID, refreshRes.UserInfo.PlanType, refreshRes.ATExpiresAt,
				)
				if pErr != nil {
					c.reportError(in.ReauthAccountID, "未能保存强制重登期间的轮换令牌")
				}
				if !preserved {
					c.revokeDeletedRotation(in.ReauthAccountID, pf.Generation, pf.ChatGPTAccountID, pf.ChatGPTUserID, in.ProxyURL, refreshRes)
				}
			}
		}
		return id, prev, devices, err
	}
	if in.ReauthAccountID != "" {
		c.clearFailure(id)
		c.invalidateL3(id)
		if err := c.store.ResetAccountHealth(id); err != nil {
			c.reportError("", oauth.SanitizeError(err))
			log.Printf("reset health for %s: %s", id, oauth.SanitizeError(err))
		}
	}
	for _, did := range standbyDevices {
		c.hub.Send(did, hub.ServerMessage{Type: "grants_updated"})
	}
	return id, prev, devices, nil
}

var ErrImportRefresh = errors.New("导入强刷失败")

// RefreshAccount is the explicit administrator operation. Automated callers
// recheck their eligibility after acquiring the same lock.
func (c *Coordinator) RefreshAccount(ctx context.Context, accountID, reason string) (int64, int64, error) {
	defer c.lockAccount(accountID)()
	acc, bundle, err := c.store.GetAccountTokens(accountID)
	if err != nil {
		return 0, 0, err
	}
	gen, res, err := c.refreshLocked(ctx, acc, bundle, reason)
	if err != nil {
		return 0, 0, err
	}
	return gen, res.ATExpiresAt, nil
}

// refreshLocked retains server ownership until the upstream result is durable.
// Once a rotation starts, a cancelled HTTP request must not lose its response.
func (c *Coordinator) refreshLocked(ctx context.Context, acc store.Account, bundle vault.TokenBundle, reason string) (int64, *oauth.AuthResult, error) {
	if acc.RefreshOwner != store.RefreshOwnerServer || (acc.Mode != store.ModeIdle && acc.Mode != store.ModeShared) {
		return 0, nil, fmt.Errorf("%w: 当前账号状态不允许服务端刷新", store.ErrConflict)
	}
	if !bundle.HasRefreshToken() {
		return 0, nil, fmt.Errorf("%w: 该账号缺少 refresh_token，仅支持 AT 导入", store.ErrConflict)
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	res, err := c.oauth.Refresh(refreshCtx, bundle.RefreshToken, acc.ProxyURL)
	c.recordRefreshHealth(acc, err)
	if err != nil {
		msg := oauth.SanitizeError(err)
		var saveErr error
		if errors.Is(err, oauth.ErrTerminalAuth) {
			saveErr = c.store.MarkAccountNeedsRelogin(acc.ID, acc.Generation, msg)
			c.clearFailure(acc.ID)
		} else {
			saveErr = c.store.RecordAccountTransientError(acc.ID, acc.Generation, msg)
			if saveErr == nil {
				c.recordFailure(acc.ID)
			}
		}
		if saveErr != nil && !errors.Is(saveErr, store.ErrGenerationConflict) {
			log.Printf("record refresh failure for %s: %s", acc.ID, oauth.SanitizeError(saveErr))
		}
		return 0, nil, err
	}
	res.Bundle.IDToken = cmp.Or(res.Bundle.IDToken, bundle.IDToken)
	res.Bundle.ChatGPTAccountID = cmp.Or(res.Bundle.ChatGPTAccountID, bundle.ChatGPTAccountID)
	gen, err := c.store.CommitServerRefresh(acc.ID, acc.Generation, res.Bundle, res.UserInfo.Email,
		res.UserInfo.ChatGPTAccountID, res.UserInfo.PlanType, res.ATExpiresAt, reason)
	if err != nil {
		if errors.Is(err, store.ErrGenerationConflict) {
			c.revokeDeletedRotation(acc.ID, acc.Generation, acc.ChatGPTAccountID, acc.ChatGPTUserID, acc.ProxyURL, res)
		}
		return 0, nil, err
	}
	c.clearFailure(acc.ID)
	// Even a successful response can contain an AT shorter than RefreshLead.
	// Coalesce queued pulls until the next normal refresh opportunity.
	if res.ATExpiresAt > 0 && res.ATExpiresAt-c.store.Now().Unix() <= int64(c.cfg.RefreshLead/time.Second) {
		c.backoffMu.Lock()
		c.backoffs[acc.ID] = backoffState{nextTry: c.store.Now().Add(30 * time.Second)}
		c.backoffMu.Unlock()
	}
	if acc.Mode == store.ModeShared {
		if updated, err := c.store.GetAccount(acc.ID); err == nil && updated.Generation == gen {
			c.broadcastModeATokens(updated, res.Bundle)
		}
	}
	return gen, res, nil
}

// PullRefreshModeA merges concurrent pulls by checking the current generation,
// expiry and backoff again under the account lock.
func (c *Coordinator) PullRefreshModeA(ctx context.Context, deviceID string) error {
	g, valid, err := c.store.CheckActiveGrantValid(deviceID)
	if err != nil || !valid || g.Kind != store.GrantShare || g.Status != store.GrantStatusActive {
		return err
	}
	defer c.lockAccount(g.AccountID)()
	acc, bundle, err := c.store.DeliveryTokens(g.AccountID, g.TenantID, deviceID)
	if err != nil {
		return err
	}
	current, valid, err := c.store.CheckActiveGrantValid(deviceID)
	if err != nil || !valid || current.ID != g.ID {
		return err
	}
	if !store.IsExclusiveID(acc.ID) && c.canAttempt(acc.ID) && c.refreshDue(acc) {
		_, _, err = c.refreshLocked(ctx, acc, bundle, "响应设备兜底拉取请求")
		if err == nil || errors.Is(err, oauth.ErrTerminalAuth) {
			return err // A successful refresh already broadcast the fresh AT.
		}
	}
	if acc.OwnLogin || acc.ATExpiresAt == 0 || acc.ATExpiresAt > c.store.Now().Unix() {
		c.sendTokens(*g, acc, bundle)
	}
	return err
}

func (c *Coordinator) refreshDue(acc store.Account) bool {
	if !acc.HasRefreshToken || acc.RefreshOwner != store.RefreshOwnerServer || (acc.Mode != store.ModeShared && acc.Mode != store.ModeIdle) {
		return false
	}
	now := c.store.Now().Unix()
	if acc.ATExpiresAt == 0 {
		return now-acc.LastRefreshAt >= 600
	}
	lead := max(int64(c.cfg.RefreshLead/time.Second), (acc.ATExpiresAt-acc.LastRefreshAt)/3)
	return acc.ATExpiresAt-now <= lead
}

func (c *Coordinator) broadcastModeATokens(acc store.Account, bundle vault.TokenBundle) int {
	grants, err := c.store.ListActiveShareGrantsForAccount(acc.ID)
	if err != nil {
		return 0
	}
	pushed := 0
	for _, g := range grants {
		if c.sendTokens(g, acc, bundle) {
			pushed++
		}
	}
	return pushed
}

// sendTokens revalidates the exact grant after loading credentials. Never
// substitute a replacement grant or replay an acknowledged lease backup.
func (c *Coordinator) sendTokens(g store.Grant, acc store.Account, bundle vault.TokenBundle) bool {
	return c.sendTokensWithStatus(g, acc, bundle) == hub.SendQueued
}

func (c *Coordinator) sendTokensWithStatus(g store.Grant, acc store.Account, bundle vault.TokenBundle) hub.SendStatus {
	session := c.hub.Current(g.DeviceID)
	d, err := c.store.DispatchState(g.DeviceID)
	if err != nil || !d.Enabled || !session.Activated || d.Excluded == acc.ID {
		return hub.SendOffline
	}
	cur, valid, err := c.store.CheckActiveGrantValid(g.DeviceID)
	if err != nil || !valid || cur.ID != g.ID || cur.AccountID != acc.ID || cur.Status != store.GrantStatusActive {
		return hub.SendMismatch
	}
	if session.GrantID != cur.ID || session.Seq != cur.DeviceSeq {
		// A renewal may advance the device sequence without replacing the login.
		if session.GrantID == cur.ID && c.hub.OfferChange(session, cur.ID, *cur) {
			return hub.SendQueued
		}
		// A different ID needs an explicit rotation from PushReplacement.
		c.hub.SendTo(g.DeviceID, session.ID, hub.ServerMessage{Type: "grants_updated", DeviceSeq: cur.DeviceSeq})
		c.hub.Retire(g.DeviceID, session)
		return hub.SendMismatch
	}
	if cur.Kind == store.GrantLease {
		if acc.RefreshOwner != store.DeviceOwner(g.DeviceID) || acc.Mode != store.ModeLeased {
			return hub.SendMismatch
		}
		if cur.LastAckGeneration > 0 {
			if _, err := c.store.CheckDelivery(g.DeviceID, g.ID, cur.DeviceSeq, acc.Generation, true); err != nil {
				return hub.SendMismatch
			}
			return c.hub.SendToWithStatus(g.DeviceID, session.ID, hub.BuildGrantState(*cur, acc))
		}
	} else if acc.Mode != store.ModeShared || acc.RefreshOwner != store.RefreshOwnerServer {
		return hub.SendMismatch
	}
	if err := c.store.PreparePush(g.DeviceID, g.ID, cur.DeviceSeq, acc.Generation); err != nil {
		return hub.SendMismatch
	}
	return c.hub.SendToWithStatus(g.DeviceID, session.ID, hub.BuildTokenPush(*cur, acc, bundle))
}

// GrantIssueResult separates the committed grant state from the subsequent
// device delivery outcome so a post-commit delivery issue never hides a commit.
type GrantIssueResult struct {
	Grant          store.Grant
	Account        store.Account
	Pushed         bool
	DeliveryState  string // standby | queued | offline | queue_full | prep_failed
	DeliveryReason string
}

// IssueGrant issues a custom-duration grant; see IssueGrantTerm.
func (c *Coordinator) IssueGrant(ctx context.Context, accountID, deviceID, kind, scopeTenantID string, minutes int, actor string) (store.Grant, store.Account, bool, error) {
	return c.IssueGrantTerm(ctx, accountID, deviceID, kind, scopeTenantID, store.GrantTerm{Minutes: minutes}, actor)
}

// IssueGrantTerm is IssueGrantTermWithStatus without the details of delivery.
func (c *Coordinator) IssueGrantTerm(ctx context.Context, accountID, deviceID, kind, scopeTenantID string, term store.GrantTerm, actor string) (store.Grant, store.Account, bool, error) {
	res, err := c.IssueGrantTermWithStatus(ctx, accountID, deviceID, kind, scopeTenantID, term, actor)
	return res.Grant, res.Account, res.Pushed, err
}

// IssueGrantTermWithStatus commits the grant and reports post-commit delivery
// separately instead of failing the HTTP request after the database commit.
// The kind is the account's dispatch mode: 'lease' rents it to this computer.
func (c *Coordinator) IssueGrantTermWithStatus(ctx context.Context, accountID, deviceID, kind, scopeTenantID string, term store.GrantTerm, actor string) (GrantIssueResult, error) {
	defer c.lockAccount(accountID)()
	var g store.Grant
	var acc store.Account
	var err error
	switch kind {
	case store.GrantShare:
		g, acc, err = c.store.CreateShareGrantTerm(accountID, deviceID, scopeTenantID, term, actor)
	case store.GrantLease:
		g, acc, err = c.rentLocked(ctx, accountID, deviceID, scopeTenantID, term, actor)
	default:
		err = fmt.Errorf("%w: 无效的授权模式，仅支持 share 或 lease", store.ErrInvalid)
	}
	if err != nil {
		return GrantIssueResult{}, err
	}
	if g.Status == store.GrantStatusStandby {
		c.hub.Send(g.DeviceID, hub.ServerMessage{Type: "grants_updated"})
		return GrantIssueResult{Grant: g, Account: acc, Pushed: false, DeliveryState: "standby"}, nil
	}
	loaded, bundle, err := c.store.GetAccountTokens(accountID)
	if err != nil {
		c.reportError(accountID, "授权已提交但读取下发材料失败: "+oauth.SanitizeError(err))
		return GrantIssueResult{
			Grant:          g,
			Account:        acc,
			Pushed:         false,
			DeliveryState:  "prep_failed",
			DeliveryReason: "授权已提交，但设备下发准备失败，请稍后刷新核对",
		}, nil
	}
	acc = loaded
	status := c.sendTokensWithStatus(g, acc, bundle)
	pushed := status == hub.SendQueued
	if g.DemotedGrantID != "" {
		c.hub.Send(g.DeviceID, hub.ServerMessage{Type: "grants_updated"})
	}
	deliveryState := "offline"
	deliveryReason := ""
	switch status {
	case hub.SendQueued:
		deliveryState = "queued"
	case hub.SendQueueFull:
		deliveryState = "queue_full"
		deliveryReason = "授权已提交，但设备消息队列已满，请稍后确认同步状态"
		c.reportError(accountID, "授权已提交但设备消息队列已满")
	case hub.SendMismatch:
		deliveryState = "offline"
		deliveryReason = "授权已提交，等待设备同步最新会话"
	default:
		deliveryState = "offline"
	}
	return GrantIssueResult{
		Grant:          g,
		Account:        acc,
		Pushed:         pushed,
		DeliveryState:  deliveryState,
		DeliveryReason: deliveryReason,
	}, nil
}

// rentLocked gives an idle account to one computer. The server keeps renewing
// it, so only an expired token has to be renewed first.
func (c *Coordinator) rentLocked(ctx context.Context, accountID, deviceID, scopeTenantID string, term store.GrantTerm, actor string) (store.Grant, store.Account, error) {
	_, acc, err := c.store.ValidateGrantPreconditionsTerm(accountID, deviceID, store.GrantLease, scopeTenantID, term)
	if err != nil {
		return store.Grant{}, acc, err
	}
	if acc.ATExpiresAt > 0 && acc.ATExpiresAt <= c.store.Now().Unix() {
		current, bundle, err := c.store.GetAccountTokens(accountID)
		if err == nil {
			_, _, err = c.refreshLocked(ctx, current, bundle, "单设备租用发放前续签")
		}
		if err != nil {
			return store.Grant{}, acc, err
		}
	}
	return c.store.CreateRentalGrantTerm(accountID, deviceID, scopeTenantID, term, actor)
}

// PushCurrentStateToDevice sends no credentials for invalid or returning grants.
func (c *Coordinator) PushCurrentStateToDevice(deviceID string) bool {
	return c.PushCurrentStateToDeviceWithStatus(deviceID) == hub.SendQueued
}

func (c *Coordinator) PushCurrentStateToDeviceWithStatus(deviceID string) hub.SendStatus {
	g, valid, err := c.store.CheckActiveGrantValid(deviceID)
	if err != nil || g == nil {
		return hub.SendOffline
	}
	if g.Status == store.GrantStatusReturning {
		return c.sendLeaseReturnWithStatus(*g)
	}
	if !valid {
		return hub.SendMismatch
	}
	if g.Kind == store.GrantLease && g.LastAckGeneration > 0 {
		acc, err := c.store.GetAccount(g.AccountID)
		if err != nil {
			return hub.SendOffline
		}
		return c.sendTokensWithStatus(*g, acc, vault.TokenBundle{})
	}
	acc, bundle, err := c.store.DeliveryTokens(g.AccountID, g.TenantID, deviceID)
	if err != nil {
		return hub.SendOffline
	}
	return c.sendTokensWithStatus(*g, acc, bundle)
}

// SyncGrantTerms tells devices whose grant end time changed (pool renewal or
// shortening) to refresh: the active grant is re-sent with its new end time
// and the grant list is refreshed for standby entries.
func (c *Coordinator) SyncGrantTerms(deviceIDs []string) {
	for _, id := range deviceIDs {
		c.PushCurrentStateToDevice(id)
		c.hub.Send(id, hub.ServerMessage{Type: "grants_updated"})
	}
}

func (c *Coordinator) sendLeaseReturn(g store.Grant) bool {
	return c.sendLeaseReturnWithStatus(g) == hub.SendQueued
}

func (c *Coordinator) sendLeaseReturnWithStatus(g store.Grant) hub.SendStatus {
	acc, err := c.store.GetAccount(g.AccountID)
	if err != nil || acc.RefreshOwner != store.DeviceOwner(g.DeviceID) {
		return hub.SendMismatch
	}
	msg := hub.BuildGrantState(g, acc)
	msg.Type = "lease_return"
	msg.Reason = "租约已到期或被管理员收回，请上传最新凭据并清空本地文件"
	return c.hub.SendWithStatus(g.DeviceID, msg)
}

// CheckAccountUsage probes /backend-api/wham/usage (L2), persists the quota
// snapshot and the unified health classification.
func (c *Coordinator) CheckAccountUsage(ctx context.Context, accountID string) (store.QuotaSnapshot, error) {
	return c.checkUsageHealth(ctx, accountID)
}

// RefreshUsageBatch preserves the original counters for existing callers.
func (c *Coordinator) RefreshUsageBatch(ctx context.Context, accountIDs []string, minAge time.Duration) (int, int) {
	checked, failed, _, _ := c.RefreshUsageBatchResult(ctx, accountIDs, minAge)
	return checked, failed
}

// RefreshUsageBatchResult treats only a nil scope as platform-wide. Skipped
// includes ineligible, fresh or busy IDs within an explicit tenant scope.
func (c *Coordinator) RefreshUsageBatchResult(ctx context.Context, accountIDs []string, minAge time.Duration) (checked, failed, skipped int, err error) {
	if accountIDs != nil && len(accountIDs) == 0 {
		return 0, 0, 0, nil
	}
	staleSec := int64(minAge.Seconds())
	if staleSec < 0 {
		staleSec = 0
	}
	candidates, err := c.store.ListQuotaCandidates(staleSec)
	if err != nil {
		c.reportError("", "查额候选列表读取失败")
		return 0, 0, 0, err
	}
	var allow map[string]struct{}
	if accountIDs != nil {
		allow = make(map[string]struct{}, len(accountIDs))
		for _, id := range accountIDs {
			allow[id] = struct{}{}
		}
	}
	var ids []string
	for _, acc := range candidates {
		if allow != nil {
			if _, ok := allow[acc.ID]; !ok {
				continue
			}
		}
		ids = append(ids, acc.ID)
	}
	total := len(ids)
	if allow != nil {
		total = len(allow)
	}

	sem := make(chan struct{}, 4)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		c.usageMu.Lock()
		if _, busy := c.usageActive[id]; busy {
			c.usageMu.Unlock()
			continue
		}
		c.usageActive[id] = struct{}{}
		c.usageMu.Unlock()

		sem <- struct{}{}
		wg.Go(func() {
			if c.Recorder != nil {
				defer c.Recorder.RecoverGo("scheduler")
			}
			defer func() {
				<-sem
				c.usageMu.Lock()
				delete(c.usageActive, id)
				c.usageMu.Unlock()
			}()
			pctx, cancel := context.WithTimeout(ctx, 12*time.Second)
			_, err := c.CheckAccountUsage(pctx, id)
			cancel()
			if errors.Is(err, store.ErrAccountDeleted) {
				return
			}
			mu.Lock()
			if err != nil {
				failed++
			} else {
				checked++
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	return checked, failed, total - checked - failed, nil
}

// RunTick executes one refresh + expiry cycle (exported for deterministic tests).
func (c *Coordinator) RunTick(ctx context.Context) {
	c.runRefreshPass(ctx)
	c.runExpiryPass(ctx)
	c.runExclusivePass(ctx)
}

func (c *Coordinator) runRefreshPass(ctx context.Context) {
	candidates, err := c.store.ListRefreshCandidates(int64(c.cfg.RefreshLead.Seconds()))
	if err != nil {
		c.reportError("", oauth.SanitizeError(err))
		log.Printf("scheduler refresh list error: %s", oauth.SanitizeError(err))
		return
	}
	for _, acc := range candidates {
		if ctx.Err() != nil {
			return
		}
		if err := c.refreshCandidate(ctx, acc); err != nil && !errors.Is(err, store.ErrAccountDeleted) && !errors.Is(err, store.ErrGenerationConflict) {
			log.Printf("scheduler refresh account %s failed: %s", acc.ID, oauth.SanitizeError(err))
		}
	}
}

func (c *Coordinator) refreshCandidate(ctx context.Context, candidate store.Account) error {
	defer c.lockAccount(candidate.ID)()
	if ctx.Err() != nil || !c.canAttempt(candidate.ID) {
		return nil
	}
	acc, bundle, err := c.store.GetAccountTokens(candidate.ID)
	if err != nil || acc.Generation != candidate.Generation || !c.refreshDue(acc) {
		return err
	}
	_, _, err = c.refreshLocked(ctx, acc, bundle, "定时提前续签")
	return err
}

func (c *Coordinator) runExpiryPass(ctx context.Context) {
	if err := c.ExpireGrants(); err != nil {
		c.reportError("", oauth.SanitizeError(err))
		log.Printf("scheduler expiry pass error: %s", oauth.SanitizeError(err))
		return
	}
	if ended, err := c.store.EndDeviceLogins(); err != nil {
		c.reportError("", "无法结束独享账号在电脑上的登录")
	} else if ended {
		c.WakeRevocations()
	}
	c.endServerLogins()
	c.ReconcileManagedTenants(ctx)
}

// ExpireGrants also runs synchronously after tenant, pool, or account
// membership changes so lapsed pool entitlements are reclaimed immediately.
func (c *Coordinator) ExpireGrants() error {
	// Offer a replacement before generic expiry can wipe the old share.
	tenants, err := c.store.ExclusiveAutoTenants()
	if err != nil {
		return err
	}
	for _, tenant := range tenants {
		if err := c.store.EvaluateExclusive(tenant); err != nil {
			c.reportError("", "独享自动换号评估失败")
		}
	}
	expiredShares, returningLeases, lostLeases, err := c.store.ExpireGrants(int64(c.cfg.LeaseOfflineTimeout.Seconds()))
	if err != nil {
		return err
	}
	for _, g := range expiredShares {
		if store.IsExclusiveID(g.AccountID) {
			c.hub.Send(g.DeviceID, hub.ServerMessage{Type: "grants_updated"})
		}
		if g.PreviousStatus == store.GrantStatusStandby {
			c.hub.Send(g.DeviceID, hub.ServerMessage{Type: "grants_updated"})
			continue
		}
		c.hub.Send(g.DeviceID, hub.ServerMessage{
			Type:      "wipe",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "共享授权已到期",
		})
	}
	for _, g := range returningLeases {
		c.sendLeaseReturn(g)
	}
	for _, g := range lostLeases {
		c.hub.Send(g.DeviceID, hub.ServerMessage{
			Type:      "lease_return",
			GrantID:   g.ID,
			AccountID: g.AccountID,
			Reason:    "租约失联已失效，请清除本地凭据",
		})
	}
	if _, err := c.store.ClearStaleManagedTargets(""); err != nil {
		c.reportError("", oauth.SanitizeError(err))
		log.Printf("clear stale managed targets: %s", oauth.SanitizeError(err))
	}
	return nil
}

// ReconcileManagedTenants clears stale pool_managed bindings and re-dispatches
// managed tenants whose bound account lapsed or whose pools gained capacity.
func (c *Coordinator) ReconcileManagedTenants(ctx context.Context) {
	cleared, err := c.store.ClearStaleManagedTargets("")
	if err != nil {
		c.reportError("", oauth.SanitizeError(err))
		log.Printf("reconcile managed clear: %s", oauth.SanitizeError(err))
	}
	needing, err := c.store.ListManagedTenantsNeedingDispatch()
	if err != nil {
		c.reportError("", oauth.SanitizeError(err))
		log.Printf("reconcile managed list: %s", oauth.SanitizeError(err))
	}
	seen := map[string]bool{}
	for _, tid := range append(cleared, needing...) {
		if ctx.Err() != nil {
			return
		}
		if seen[tid] {
			continue
		}
		seen[tid] = true
		c.SyncTenantDevices(ctx, tid)
		c.notifyTenantDevices(tid)
	}
}

func (c *Coordinator) runQuotaPass(ctx context.Context) {
	candidates, err := c.store.ListQuotaCandidates(int64(c.cfg.QuotaStaleAfter.Seconds()))
	if err != nil {
		c.reportError("", "定时查额候选列表读取失败")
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
	var wg sync.WaitGroup
	wg.Go(func() { c.runRevocations(ctx) })
	start := func(interval time.Duration, pass func()) {
		wg.Go(func() {
			if c.Recorder != nil {
				defer c.Recorder.RecoverGo("scheduler")
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					// RecoverGo records and flushes a panic before rethrowing it.
					pass()
				}
			}
		})
	}
	start(time.Hour, func() {
		if err := c.store.PruneErrors(); err != nil {
			c.reportError("", err.Error())
		}
	})
	start(c.cfg.RefreshInterval, func() { c.runRefreshPass(ctx) })
	start(c.cfg.RefreshInterval, func() { c.runExclusivePass(ctx) })
	wg.Go(func() {
		if c.Recorder != nil {
			defer c.Recorder.RecoverGo("scheduler")
		}
		c.runLoginChecks(ctx)
	})
	for range exclusiveConcurrency {
		wg.Go(func() {
			if c.Recorder != nil {
				defer c.Recorder.RecoverGo("scheduler")
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-c.soonWake:
					c.readSoon(ctx)
				}
			}
		})
	}
	start(c.cfg.ExpiryInterval, func() { c.runExpiryPass(ctx) })
	start(c.cfg.QuotaInterval, func() { c.runQuotaPass(ctx) })
	start(c.cfg.RefreshInterval, func() { c.runHealthPass(ctx) })
	wg.Wait()
}

func (c *Coordinator) reportError(id, msg string) {
	if c.Recorder != nil {
		c.Recorder.Record(context.Background(), "error", "scheduler", msg, map[string]string{"accountId": id})
	}
}

func (c *Coordinator) ExclusiveQueued() int64 { return c.exclusiveQueued.Load() }
