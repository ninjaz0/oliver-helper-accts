package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Budget pool swaps
//
// A pool_managed tenant whose personal pool budget is enforced (budgetPoolQ
// returns a pool) is served only from that pool. When its current account is
// confirmed banned, has really exhausted a usage window (not a plain 429), or
// the tenant's personal budget on that single account is used up, the tenant
// moves to another account of the same pool. A used-up personal pool budget
// always wins: nothing is picked and the caller's cleanup takes over.
//
// These swaps never consume the rolling 24h automatic swap allowance, still
// respect a pending request (manual approval lock) and a recent explicit
// rejection, and never create a pending request. Without a candidate the
// tenant's current account is cleared and a waiting row records why; any
// later pass (or a device dispatch) resumes once the same pool can serve it.

// budgetSwapSchema is executed by Store.initialize.
const budgetSwapSchema = `
CREATE TABLE IF NOT EXISTS budget_swap_waits (
    tenant_id TEXT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
    pool_id TEXT NOT NULL,
    old_account_id TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    next_check_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
`

// Budget swap triggers.
const (
	BudgetSwapBanned    = "banned"
	BudgetSwapExhausted = "window_exhausted"
	BudgetSwapAccount   = "account_budget"
	BudgetSwapOutside   = "outside_pool"

	// budgetSwapActor marks swap_requests rows written by budget swaps so they
	// stay out of the rolling automatic swap allowance.
	budgetSwapActor = "system:budget"

	budgetWaitRecheck = 15
)

// ErrBudgetOutsidePool means the account is not in the tenant's enforced pool.
var ErrBudgetOutsidePool = fmt.Errorf("%w: 目标账号不在执行个人额度的号池中", ErrForbidden)

// ErrBudgetNoCandidate means the enforced pool has no account to serve the tenant now.
var ErrBudgetNoCandidate = fmt.Errorf("%w: 号池内暂无可用账号", ErrConflict)

// ErrBudgetSwapLocked means a pending request or a recent explicit rejection
// keeps the automatic budget swap away.
var ErrBudgetSwapLocked = fmt.Errorf("%w: 存在人工审批或驳回记录", ErrConflict)

// accountInPoolQ reports whether accountID belongs to poolID and the
// tenant's binding to that pool is unexpired.
func accountInPoolQ(q BudgetQuery, tenantID, poolID, accountID string, now int64) (bool, error) {
	var ok bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
		WHERE tp.tenant_id=? AND tp.pool_id=? AND pa.account_id=? AND (tp.expires_at=0 OR tp.expires_at>?) AND EXISTS(SELECT 1 FROM accounts a WHERE a.id=pa.account_id AND a.dispatch_mode='share'))`,
		tenantID, poolID, accountID, now).Scan(&ok)
	return ok, err
}

// budgetTargetCheckQ enforces the budget restriction on a target account:
// inside the enforced pool (pool_managed only) and within the personal
// budgets. Tenants without rules are unaffected.
func budgetTargetCheckQ(q BudgetQuery, tenantID, target string, now int64) error {
	pool, err := budgetPoolQ(q, tenantID)
	if err != nil {
		return err
	}
	if pool != "" {
		in, err := accountInPoolQ(q, tenantID, pool, target, now)
		if err != nil {
			return err
		}
		if !in {
			return ErrBudgetOutsidePool
		}
	}
	return budgetCheckQ(q, tenantID, target, GrantShare, now)
}

// BudgetSwapPool returns the enforced pool of a pool_managed tenant, "" when
// no pool budget is enforced.
func (s *Store) BudgetSwapPool(tenantID string) (string, error) {
	return budgetPoolQ(s.db, tenantID)
}

// BudgetTargetAllowed reports whether tenantID may be served by accountID
// under its enforced budgets: nil when allowed or when no rule applies.
// errors.Is(err, ErrAccountBudget) means only this account is used up.
func (s *Store) BudgetTargetAllowed(tenantID, accountID string) error {
	return budgetTargetCheckQ(s.db, tenantID, accountID, s.now().Unix())
}

// windowExhausted reports a confirmed usage window exhaustion: a fresh probe
// reported the limit as reached and its reset is still ahead. Plain HTTP 429
// and generic rate limit codes only ask for another review.
func windowExhausted(health, code string, resetAt, now int64) bool {
	return health == HealthRateLimited && code == "usage_limit_reached" && (resetAt == 0 || resetAt > now)
}

// budgetSwapTriggerQ decides why the tenant's current account must leave.
// stop is non-nil when the personal pool budget (or anything other than the
// single account budget) forbids serving the tenant at all.
func budgetSwapTriggerQ(q BudgetQuery, tenantID, poolID, accountID string, now int64) (trigger string, stop error, err error) {
	in, err := accountInPoolQ(q, tenantID, poolID, accountID, now)
	if err != nil {
		return "", nil, err
	}
	switch berr := budgetCheckQ(q, tenantID, accountID, GrantShare, now); {
	case errors.Is(berr, ErrPoolBudget):
		return "", berr, nil
	case !in:
		return BudgetSwapOutside, nil, nil
	case errors.Is(berr, ErrAccountBudget):
		return BudgetSwapAccount, nil, nil
	case berr != nil:
		return "", berr, nil
	}
	var health, code string
	var reset int64
	err = q.QueryRow(`SELECT health_status, health_code, rate_limit_reset_at FROM accounts WHERE id=?`, accountID).Scan(&health, &code, &reset)
	if errors.Is(err, sql.ErrNoRows) {
		return BudgetSwapOutside, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	switch {
	case health == HealthBanned:
		return BudgetSwapBanned, nil, nil
	case windowExhausted(health, code, reset, now):
		return BudgetSwapExhausted, nil, nil
	}
	return "", nil, nil
}

// Bind a new target only after a recent, positive reading. Current accounts
// may be rechecked for temporary failures without churning all their grants.
const budgetCandidateSQL = `a.dispatch_mode='share' AND a.refresh_owner='server' AND a.mode IN ('idle','shared')
    AND (a.at_expires_at=0 OR a.at_expires_at>? OR a.has_refresh_token=1)
    AND a.health_status='healthy' AND a.quota_updated_at>=?`
const budgetCandidateMaxAge = 900

func budgetAvailableQuota(data string) (float64, bool) {
	var q QuotaSnapshot
	if json.Unmarshal([]byte(data), &q) != nil || !q.Allowed || q.LimitReached || (!q.HasPrimaryWindow && !q.HasSecondaryWindow) ||
		q.PrimaryUsedPercent < 0 || q.SecondaryUsedPercent < 0 || q.PrimaryUsedPercent >= 100 || q.SecondaryUsedPercent >= 100 {
		return 0, false
	}
	return max(q.PrimaryUsedPercent, q.SecondaryUsedPercent), true
}

func budgetAssignmentQ(q BudgetQuery, tenantID, accountID string, now int64) error {
	if err := budgetTargetCheckQ(q, tenantID, accountID, now); err != nil {
		return err
	}
	pool, err := budgetPoolQ(q, tenantID)
	if err != nil || pool == "" {
		return err
	}
	var data string
	err = q.QueryRow(`SELECT a.quota_json FROM accounts a WHERE a.id=? AND `+budgetCandidateSQL, accountID, now, now-budgetCandidateMaxAge).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrBudgetNoCandidate
	}
	if err != nil {
		return err
	}
	if _, ok := budgetAvailableQuota(data); !ok {
		return ErrBudgetNoCandidate
	}
	return nil
}

// quotaDenialQ explains which part of the candidate rule an account failed.
func quotaDenialQ(q BudgetQuery, accountID string, now int64) (string, error) {
	var health, data string
	var at int64
	if err := q.QueryRow(`SELECT health_status,quota_json,quota_updated_at FROM accounts WHERE id=?`, accountID).Scan(&health, &data, &at); err != nil {
		return "", err
	}
	_, available := budgetAvailableQuota(data)
	switch {
	case at == 0 || data == "":
		return "没有额度读数，请先测额", nil
	case at < now-budgetCandidateMaxAge:
		return "额度读数已超过 15 分钟，请重新测额", nil
	case !available:
		return "额度窗口已用尽或读数不完整", nil
	case health != HealthHealthy:
		return "健康状态未确认，请先深测", nil
	}
	return "登录即将到期或当前不可分配", nil
}

// pickBudgetAccountQ picks the next account from the enforced pool: Plus
// before Pro among equally healthy accounts, then the lowest load, then the
// most quota left, then the stable ID. Accounts whose personal account budget
// is used up are skipped; any other budget error stops the pick.
func pickBudgetAccountQ(q BudgetQuery, tenantID, poolID string, now int64, prefer string, exclude ...string) (target string, stop error, err error) {
	rows, err := q.Query(`SELECT a.id, a.plan_type, a.quota_json,
		(SELECT count(*) FROM grants g WHERE g.account_id=a.id AND g.status IN ('active','standby','returning')) AS cur
		FROM accounts a
		JOIN pool_accounts pa ON pa.account_id=a.id
		JOIN tenant_pools tp ON tp.pool_id=pa.pool_id
		WHERE tp.tenant_id=? AND tp.pool_id=? AND (tp.expires_at=0 OR tp.expires_at>?)
		  AND `+budgetCandidateSQL, tenantID, poolID, now, now, now-budgetCandidateMaxAge)
	if err != nil {
		return "", nil, err
	}
	type cand struct {
		id string

		plus    bool
		cur     int
		usedPct float64
	}
	var cands []cand
	for rows.Next() {
		var id, plan, qjson string
		var cur int
		if err := rows.Scan(&id, &plan, &qjson, &cur); err != nil {
			rows.Close()
			return "", nil, err
		}
		if slices.Contains(exclude, id) {
			continue
		}
		// A reset timestamp schedules a probe. Require a positive result before reuse.
		used, ok := budgetAvailableQuota(qjson)
		if !ok {
			continue
		}
		c := cand{id: id, cur: cur, usedPct: used, plus: strings.EqualFold(strings.TrimSpace(plan), "plus")}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	// Budget checks run after the cursor is closed: *sql.Tx allows one at a time.
	var deferred error
	ok := cands[:0]
	for _, c := range cands {
		berr := budgetCheckQ(q, tenantID, c.id, GrantShare, now)
		if errors.Is(berr, ErrAccountBudget) {
			continue
		}
		if errors.Is(berr, ErrBudgetData) {
			deferred = berr
			continue
		}
		if berr != nil {
			return "", berr, nil
		}
		ok = append(ok, c)
	}
	cands = ok
	if len(cands) == 0 && deferred != nil {
		return "", deferred, nil
	}
	if len(cands) == 0 {
		return "", nil, ErrBudgetNoCandidate
	}
	// A recovered previous account is reused instead of creating churn.
	if prefer != "" {
		for _, c := range cands {
			if c.id == prefer {
				return c.id, nil, nil
			}
		}
	}
	slices.SortStableFunc(cands, func(a, b cand) int {

		if a.plus != b.plus {
			if a.plus {
				return -1
			}
			return 1
		}
		if a.cur != b.cur {
			return a.cur - b.cur
		}
		switch {
		case a.usedPct < b.usedPct:
			return -1
		case a.usedPct > b.usedPct:
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	return cands[0].id, nil, nil
}

// BudgetSwapTenant is one enforced pool_managed tenant inspected by the pass.
type BudgetSwapTenant struct {
	TenantID         string
	PoolID           string
	CurrentAccountID string
	Trigger          string // "" when the current account still serves
	Stop             bool   // the personal pool budget is used up: never swap
	Deferred         bool   // usage cannot be verified now: retry later
	Waiting          bool
}

// ListBudgetSwapTenants inspects every active pool_managed tenant with an
// enforced pool budget. Unenforced tenants are never returned.
func (s *Store) ListBudgetSwapTenants() ([]BudgetSwapTenant, error) {
	now := s.now().Unix()
	rows, err := s.db.Query(`SELECT t.id, t.current_account_id, b.target_id, EXISTS(SELECT 1 FROM budget_swap_waits w WHERE w.tenant_id=t.id)
		FROM tenants t JOIN budget_rules b ON b.tenant_id=t.id AND b.scope='pool' AND b.state='enforce' WHERE t.status='active' AND t.access_mode='pool_managed' ORDER BY t.id`)
	if err != nil {
		return nil, err
	}
	var all []BudgetSwapTenant
	for rows.Next() {
		var t BudgetSwapTenant
		if err := rows.Scan(&t.TenantID, &t.CurrentAccountID, &t.PoolID, &t.Waiting); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []BudgetSwapTenant
	for _, t := range all {
		if t.CurrentAccountID != "" {
			trigger, stop, err := budgetSwapTriggerQ(s.db, t.TenantID, t.PoolID, t.CurrentAccountID, now)
			if err != nil {
				return nil, err
			}
			t.Trigger = trigger
			t.Stop = errors.Is(stop, ErrPoolBudget)
			t.Deferred = stop != nil && !t.Stop
		}
		out = append(out, t)
	}
	return out, nil
}

// CancelStaleBudgetWaits drops waiting rows whose tenant left pool_managed,
// was suspended, lost its enforced pool, or got an account another way.
func (s *Store) CancelStaleBudgetWaits() error {
	_, err := s.db.Exec(`DELETE FROM budget_swap_waits WHERE NOT EXISTS (
       SELECT 1 FROM tenants t JOIN budget_rules b ON b.tenant_id=t.id
       JOIN tenant_pools tp ON tp.tenant_id=t.id AND tp.pool_id=b.target_id
       WHERE t.id=budget_swap_waits.tenant_id AND t.status='active' AND t.access_mode='pool_managed'
         AND t.current_account_id='' AND b.scope='pool' AND b.target_id=budget_swap_waits.pool_id
         AND b.state='enforce' AND b.frozen=0 AND b.cap>b.spent AND (tp.expires_at=0 OR tp.expires_at>?))`, s.Now().Unix())
	return err
}

// BudgetSwapResult describes what CommitBudgetSwapTx or ResumeBudgetWaitTx did.
type BudgetSwapResult struct {
	Swapped      bool
	Waiting      bool
	Stopped      bool // pool budget or eligibility forbids service; waiting cancelled
	Noop         bool // nothing to do (already moved, recovered or not enforced)
	NewAccountID string
	RequestID    string
	Trigger      string
}

func upsertBudgetWaitTx(tx *sql.Tx, tenantID, poolID, old, reason string, now int64) error {
	_, err := tx.Exec(`INSERT INTO budget_swap_waits(tenant_id, pool_id, old_account_id, reason, attempts, next_check_at, created_at, updated_at)
		VALUES(?,?,?,?,1,?,?,?)
		ON CONFLICT(tenant_id) DO UPDATE SET pool_id=excluded.pool_id,
		  old_account_id=CASE WHEN excluded.old_account_id<>'' THEN excluded.old_account_id ELSE budget_swap_waits.old_account_id END,
		  reason=CASE WHEN excluded.reason<>'' THEN excluded.reason ELSE budget_swap_waits.reason END,
		  attempts=budget_swap_waits.attempts+1, next_check_at=excluded.next_check_at, updated_at=excluded.updated_at
        WHERE excluded.reason<>'' OR budget_swap_waits.next_check_at<=excluded.updated_at`,
		tenantID, poolID, old, reason, now+budgetWaitRecheck, now, now)
	return err
}

func deleteBudgetWaitTx(tx *sql.Tx, tenantID string) error {
	_, err := tx.Exec(`DELETE FROM budget_swap_waits WHERE tenant_id=?`, tenantID)
	return err
}

func budgetSwapLockedTx(tx *sql.Tx, tenantID, old string, now int64) (bool, error) {
	var locked bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM swap_requests WHERE tenant_id=? AND (status='pending'
		OR (old_account_id=? AND old_account_id<>'' AND status='rejected' AND resolved_at>?)))`, tenantID, old, now-86400).Scan(&locked)
	return locked, err
}

var budgetTriggerText = map[string]string{
	BudgetSwapBanned:    "当前账号已确认停用",
	BudgetSwapExhausted: "当前账号用量窗口已用尽",
	BudgetSwapAccount:   "本账号个人额度已用尽",
	BudgetSwapOutside:   "当前账号不在额度号池中",
}

// CommitBudgetSwapTx moves an enforced managed tenant off expectedOld inside
// one transaction, re-verifying the trigger, the manual lock, the pool budget
// and the target. Without a candidate the current account is cleared and the
// tenant waits.
func (s *Store) CommitBudgetSwapTx(tenantID, expectedOld string) (BudgetSwapResult, error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return BudgetSwapResult{}, err
	}
	defer tx.Rollback()
	t, err := scanTenantAccess(tx.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants WHERE id=?`, tenantID))
	if err != nil {
		return BudgetSwapResult{}, err
	}
	if !t.Active(now) || t.AccessMode != AccessPoolManaged || t.CurrentAccountID != expectedOld || expectedOld == "" {
		return BudgetSwapResult{Noop: true}, nil
	}
	pool, err := budgetPoolQ(tx, tenantID)
	if err != nil || pool == "" {
		return BudgetSwapResult{Noop: true}, err
	}
	trigger, stop, err := budgetSwapTriggerQ(tx, tenantID, pool, expectedOld, now)
	if err != nil {
		return BudgetSwapResult{}, err
	}
	if stop != nil {
		return s.budgetStopTx(tx, tenantID, stop)
	}
	if trigger == "" {
		if err := deleteBudgetWaitTx(tx, tenantID); err != nil {
			return BudgetSwapResult{}, err
		}
		return BudgetSwapResult{Noop: true}, tx.Commit()
	}
	res := BudgetSwapResult{Trigger: trigger}
	if locked, err := budgetSwapLockedTx(tx, tenantID, expectedOld, now); err != nil {
		return res, err
	} else if locked {
		return res, ErrBudgetSwapLocked
	}
	target, stop, err := pickBudgetAccountQ(tx, tenantID, pool, now, "", expectedOld)
	switch {
	case stop != nil:
		return s.budgetStopTx(tx, tenantID, stop)
	case errors.Is(err, ErrBudgetNoCandidate):
		if _, err := tx.Exec(`UPDATE tenants SET current_account_id='' WHERE id=? AND current_account_id=?`, tenantID, expectedOld); err != nil {
			return res, err
		}
		if err := upsertBudgetWaitTx(tx, tenantID, pool, expectedOld, trigger, now); err != nil {
			return res, err
		}
		if err := s.recordAuditTx(tx, tenantID, budgetSwapActor, "等待可用账号", "tenant", tenantID, budgetTriggerText[trigger], now); err != nil {
			return res, err
		}
		res.Waiting = true
		return res, tx.Commit()
	case err != nil:
		return res, err
	}
	label, _, err := validateManagedTargetTx(tx, tenantID, target, now)
	if err != nil {
		return res, err
	}
	upd, err := tx.Exec(`UPDATE tenants SET current_account_id=? WHERE id=? AND access_mode='pool_managed' AND current_account_id=?`, target, tenantID, expectedOld)
	if err != nil {
		return res, err
	}
	if n, _ := upd.RowsAffected(); n != 1 {
		return BudgetSwapResult{Noop: true}, nil
	}
	h, _ := getAccountHealth(tx, expectedOld)
	req := SwapRequest{
		ID: NewID("swp"), TenantID: tenantID, OldAccountID: expectedOld, NewAccountID: target,
		Reason: budgetTriggerText[trigger], TriggerSource: SwapSourceSilent, ProbeLevel: h.ProbeLevel,
		ProbeHealthStatus: h.Status, ProbeHealthCode: h.Code, ProbeDetail: s.sanitizeText(cleanSwapText("额度号池自动换号："+trigger, 240)),
		Status: SwapAutoApproved, ReviewedBy: budgetSwapActor, CreatedAt: now, ResolvedAt: now,
	}
	if _, err := tx.Exec(`INSERT INTO swap_requests(id, tenant_id, device_id, old_account_id, new_account_id, reason, trigger_source,
		probe_level, probe_health_status, probe_health_code, probe_detail, status, resolution_note, reviewed_by, created_at, resolved_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		req.ID, req.TenantID, req.DeviceID, req.OldAccountID, req.NewAccountID, req.Reason, req.TriggerSource,
		req.ProbeLevel, req.ProbeHealthStatus, req.ProbeHealthCode, req.ProbeDetail, req.Status, req.ResolutionNote, req.ReviewedBy,
		req.CreatedAt, req.ResolvedAt); err != nil {
		return res, err
	}
	if err := deleteBudgetWaitTx(tx, tenantID); err != nil {
		return res, err
	}
	if err := s.recordAuditTx(tx, tenantID, budgetSwapActor, "托管号池切换当前账号", "tenant", tenantID, label, now); err != nil {
		return res, err
	}
	if err := s.recordAuditTx(tx, tenantID, budgetSwapActor, "自动换号", "swap_request", req.ID, budgetTriggerText[trigger], now); err != nil {
		return res, err
	}
	res.Swapped, res.NewAccountID, res.RequestID = true, target, req.ID
	return res, tx.Commit()
}

// ResumeBudgetWaitTx assigns an account to a waiting enforced tenant once the
// same pool can serve it again (replenished or really recovered). A healthy
// previous account is reused.
func (s *Store) ResumeBudgetWaitTx(tenantID string) (BudgetSwapResult, error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return BudgetSwapResult{}, err
	}
	defer tx.Rollback()
	var poolID, old string
	err = tx.QueryRow(`SELECT pool_id, old_account_id FROM budget_swap_waits WHERE tenant_id=?`, tenantID).Scan(&poolID, &old)
	if errors.Is(err, sql.ErrNoRows) {
		return BudgetSwapResult{Noop: true}, nil
	}
	if err != nil {
		return BudgetSwapResult{}, err
	}
	t, err := scanTenantAccess(tx.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants WHERE id=?`, tenantID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return BudgetSwapResult{}, err
	}
	pool := ""
	if err == nil && t.Active(now) && t.AccessMode == AccessPoolManaged && t.CurrentAccountID == "" {
		if pool, err = budgetPoolQ(tx, tenantID); err != nil {
			return BudgetSwapResult{}, err
		}
	}
	if pool == "" || pool != poolID {
		// Left managed mode, suspended, rule removed or already served: cancel.
		if err := deleteBudgetWaitTx(tx, tenantID); err != nil {
			return BudgetSwapResult{}, err
		}
		return BudgetSwapResult{Noop: true}, tx.Commit()
	}
	if old != "" {
		// The previous account still carries the pool rule even with no candidate.
		if berr := budgetCheckQ(tx, tenantID, old, GrantShare, now); errors.Is(berr, ErrPoolBudget) {
			return s.budgetStopTx(tx, tenantID, berr)
		}
	}
	if locked, err := budgetSwapLockedTx(tx, tenantID, old, now); err != nil {
		return BudgetSwapResult{}, err
	} else if locked {
		return BudgetSwapResult{Waiting: true}, nil
	}
	target, stop, err := pickBudgetAccountQ(tx, tenantID, pool, now, old)
	if stop != nil {
		return s.budgetStopTx(tx, tenantID, stop)
	}
	if errors.Is(err, ErrBudgetNoCandidate) {
		if err := upsertBudgetWaitTx(tx, tenantID, pool, "", "", now); err != nil {
			return BudgetSwapResult{}, err
		}
		return BudgetSwapResult{Waiting: true}, tx.Commit()
	}
	if err != nil {
		return BudgetSwapResult{}, err
	}
	label, _, err := validateManagedTargetTx(tx, tenantID, target, now)
	if err != nil {
		return BudgetSwapResult{}, err
	}
	upd, err := tx.Exec(`UPDATE tenants SET current_account_id=? WHERE id=? AND access_mode='pool_managed' AND current_account_id=''`, target, tenantID)
	if err != nil {
		return BudgetSwapResult{}, err
	}
	if n, _ := upd.RowsAffected(); n != 1 {
		return BudgetSwapResult{Noop: true}, nil
	}
	if err := deleteBudgetWaitTx(tx, tenantID); err != nil {
		return BudgetSwapResult{}, err
	}
	if err := s.recordAuditTx(tx, tenantID, budgetSwapActor, "托管号池切换当前账号", "tenant", tenantID, label, now); err != nil {
		return BudgetSwapResult{}, err
	}
	return BudgetSwapResult{Swapped: true, NewAccountID: target}, tx.Commit()
}

// budgetStopTx handles a budget error that forbids serving the tenant right
// now. A used-up personal pool budget wins over any swap and cancels the
// waiting resume (the user re-enables after a reset or top-up). Unverifiable
// usage only defers: nothing changes and the next pass retries.
func (s *Store) budgetStopTx(tx *sql.Tx, tenantID string, stop error) (BudgetSwapResult, error) {
	if !errors.Is(stop, ErrPoolBudget) {
		return BudgetSwapResult{}, stop
	}
	if err := deleteBudgetWaitTx(tx, tenantID); err != nil {
		return BudgetSwapResult{}, err
	}
	return BudgetSwapResult{Stopped: true}, tx.Commit()
}

// BudgetWaiting reports whether an enforced managed tenant is waiting for an
// account of its pool to become available.
func (s *Store) BudgetWaiting(tenantID string) (bool, error) {
	w, err := s.BudgetWaitState(tenantID)
	return w != nil, err
}

// BudgetWait is the waiting state shown to the user and administrators.
type BudgetWait struct {
	PoolID      string `json:"poolId"`
	Reason      string `json:"reason"`
	Message     string `json:"message"`
	Attempts    int    `json:"attempts"`
	NextCheckAt int64  `json:"nextCheckAt"`
	Since       int64  `json:"since"`
}

// BudgetWaitState returns the tenant's live waiting state, or nil.
func (s *Store) BudgetWaitState(tenantID string) (*BudgetWait, error) {
	var w BudgetWait
	err := s.db.QueryRow(`SELECT w.pool_id, w.reason, w.attempts, w.next_check_at, w.created_at FROM budget_swap_waits w
		JOIN tenants t ON t.id=w.tenant_id
		WHERE w.tenant_id=? AND t.status='active' AND t.access_mode='pool_managed' AND t.current_account_id=''`, tenantID).
		Scan(&w.PoolID, &w.Reason, &w.Attempts, &w.NextCheckAt, &w.Since)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	w.Message = budgetTriggerText[w.Reason]
	return &w, nil
}
