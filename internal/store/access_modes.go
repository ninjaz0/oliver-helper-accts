package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Tenant access modes.
const (
	UserKindPool      = "pool"
	UserKindExclusive = "exclusive"

	AccessSingle      = "single"
	AccessPoolFree    = "pool_free"
	AccessPoolManaged = "pool_managed"

	SwapPolicyManual = "manual"
	SwapPolicyAuto   = "auto"

	DefaultSwapTriggers = "banned,auth_invalid,downgraded"
)

var validSwapTriggers = []string{HealthBanned, HealthAuthInvalid, HealthDowngraded, HealthRateLimited}

// TenantModeConfig is the optional access-mode section of TenantInput.
// A nil config keeps the stored values (update) or uses defaults (create).
type TenantModeConfig struct {
	AccessMode       string
	SingleAccountID  string
	SwapPolicy       string
	SwapAutoTriggers []string
	SwapSilentAuto   bool
	SwapDailyLimit   int
}

// TenantAccess is the access-mode view of a tenant used by dispatch logic.
type TenantAccess struct {
	UserKind         string
	TenantID         string
	Name             string
	Username         string
	Status           string
	AccessMode       string
	SingleAccountID  string
	CurrentAccountID string
	SwapPolicy       string
	SwapAutoTriggers []string
	SwapSilentAuto   bool
	SwapDailyLimit   int
}

// Active reports whether the tenant is currently active.
func (t TenantAccess) Active(_ int64) bool {
	return t.Status == "active"
}

// TargetAccountID is the account a single/managed tenant's devices must use.
func (t TenantAccess) TargetAccountID() string {
	switch t.AccessMode {
	case AccessSingle:
		return t.SingleAccountID
	case AccessPoolManaged:
		return t.CurrentAccountID
	}
	return ""
}

// TriggerAllowed reports whether a health status may trigger an automatic swap.
func (t TenantAccess) TriggerAllowed(status string) bool {
	return slices.Contains(t.SwapAutoTriggers, status)
}

// NormalizeSwapTriggers validates and de-duplicates trigger states.
func NormalizeSwapTriggers(in []string) []string {
	out := []string{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if slices.Contains(validSwapTriggers, v) && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return slices.Index(validSwapTriggers, a) - slices.Index(validSwapTriggers, b) })
	return out
}

func splitTriggers(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	return NormalizeSwapTriggers(strings.Split(raw, ","))
}

const tenantAccessCols = `id, name, username, status, user_kind, access_mode, single_account_id, current_account_id,
	swap_policy, swap_auto_triggers, swap_silent_auto, swap_daily_limit`

func scanTenantAccess(row interface{ Scan(...any) error }) (TenantAccess, error) {
	var t TenantAccess
	var triggers string
	var silent int
	err := row.Scan(&t.TenantID, &t.Name, &t.Username, &t.Status, &t.UserKind, &t.AccessMode, &t.SingleAccountID, &t.CurrentAccountID,
		&t.SwapPolicy, &triggers, &silent, &t.SwapDailyLimit)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	t.SwapAutoTriggers = splitTriggers(triggers)
	t.SwapSilentAuto = silent != 0
	return t, err
}

// GetTenantAccess loads a tenant's access-mode configuration.
func (s *Store) GetTenantAccess(tenantID string) (TenantAccess, error) {
	return scanTenantAccess(s.db.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants WHERE id=?`, tenantID))
}

// GetTenantAccessForDevice loads the access configuration of an active device's tenant.
func (s *Store) GetTenantAccessForDevice(deviceID string) (TenantAccess, error) {
	return scanTenantAccess(s.db.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants
		WHERE id=(SELECT tenant_id FROM devices WHERE id=? AND status='active')`, deviceID))
}

// ListManagedTenantsForAccount lists pool_managed tenants currently bound to accountID.
func (s *Store) ListManagedTenantsForAccount(accountID string) ([]TenantAccess, error) {
	rows, err := s.db.Query(`SELECT `+tenantAccessCols+` FROM tenants WHERE access_mode='pool_managed' AND current_account_id=?`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TenantAccess
	for rows.Next() {
		t, err := scanTenantAccess(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListSilentSwapTenants lists pool_managed tenants with silent auto swap whose
// current account is still covered by a valid pool and is in a severe health state.
func (s *Store) ListSilentSwapTenants() ([]TenantAccess, []string, error) {
	now := s.now().Unix()
	rows, err := s.db.Query(`SELECT t.id, t.name, t.username, t.status, t.user_kind, t.access_mode, t.single_account_id, t.current_account_id,
		t.swap_policy, t.swap_auto_triggers, t.swap_silent_auto, t.swap_daily_limit,
		CASE WHEN a.health_status='healthy' OR a.health_status='probe_error' THEN
			CASE WHEN a.mode IN ('needs_relogin','lease_lost') THEN 'auth_invalid' ELSE a.health_status END
		ELSE a.health_status END
		FROM tenants t JOIN accounts a ON a.id=t.current_account_id
		WHERE t.access_mode='pool_managed' AND t.swap_silent_auto=1 AND t.status='active'
		  AND EXISTS(SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
		    WHERE tp.tenant_id=t.id AND pa.account_id=t.current_account_id AND (tp.expires_at=0 OR tp.expires_at>?))
		  AND (a.mode IN ('needs_relogin','lease_lost') OR `+unhealthySQL+`)`, now, now)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []TenantAccess
	var states []string
	for rows.Next() {
		var t TenantAccess
		var triggers, state string
		var silent int
		if err := rows.Scan(&t.TenantID, &t.Name, &t.Username, &t.Status, &t.UserKind, &t.AccessMode, &t.SingleAccountID, &t.CurrentAccountID,
			&t.SwapPolicy, &triggers, &silent, &t.SwapDailyLimit, &state); err != nil {
			return nil, nil, err
		}
		t.SwapAutoTriggers, t.SwapSilentAuto = splitTriggers(triggers), silent != 0
		out = append(out, t)
		states = append(states, state)
	}
	return out, states, rows.Err()
}

// applyTenantModeTx validates and stores the access-mode section.
func applyTenantModeTx(tx *sql.Tx, tenantID string, cfg *TenantModeConfig, now int64) error {
	if cfg == nil {
		return nil
	}
	mode := strings.TrimSpace(cfg.AccessMode)
	if mode == "" {
		mode = AccessPoolFree
	}
	if mode != AccessSingle && mode != AccessPoolFree && mode != AccessPoolManaged {
		return fmt.Errorf("%w: 无效的使用模式", ErrInvalid)
	}
	policy := strings.TrimSpace(cfg.SwapPolicy)
	if policy == "" {
		policy = SwapPolicyManual
	}
	if policy != SwapPolicyManual && policy != SwapPolicyAuto {
		return fmt.Errorf("%w: 无效的换号策略", ErrInvalid)
	}
	if cfg.SwapDailyLimit < 0 || cfg.SwapDailyLimit > 1000 {
		return fmt.Errorf("%w: 每日自动换号上限须为 0-1000", ErrInvalid)
	}
	triggers := DefaultSwapTriggers
	if cfg.SwapAutoTriggers != nil {
		triggers = strings.Join(NormalizeSwapTriggers(cfg.SwapAutoTriggers), ",")
	}
	single := ""
	if mode == AccessSingle {
		single = strings.TrimSpace(cfg.SingleAccountID)
		var valid bool
		if single == "" {
			// Deletion can leave a fixed account unassigned. Editing unrelated
			// tenant settings must still work, but creating this state cannot.
			if err := tx.QueryRow(`SELECT access_mode='single' AND single_account_id='' FROM tenants WHERE id=?`, tenantID).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return fmt.Errorf("%w: 固定单账号模式请选择账号", ErrInvalid)
			}
		} else {
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?)`, single).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				if errors.Is(deletedOrMissing(tx, single), ErrAccountDeleted) {
					return errDeletedReference
				}
				return fmt.Errorf("%w: 指定的账号不存在", ErrInvalid)
			}
		}
		// Single-account mode is standalone; never leave stale pool bindings attached.
		if _, err := tx.Exec(`DELETE FROM tenant_pools WHERE tenant_id = ?`, tenantID); err != nil {
			return err
		}
	}
	// A managed tenant keeps its current account only while it stays in an unexpired assigned pool.
	_, err := tx.Exec(`UPDATE tenants SET access_mode=?, single_account_id=?, swap_policy=?, swap_auto_triggers=?, swap_silent_auto=?, swap_daily_limit=?,
		current_account_id=CASE WHEN ?='pool_managed' AND EXISTS(
			SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
			WHERE tp.tenant_id=tenants.id AND pa.account_id=tenants.current_account_id
			  AND (tp.expires_at=0 OR tp.expires_at>?)) THEN current_account_id ELSE '' END
		WHERE id=?`, mode, single, policy, triggers, boolToInt(cfg.SwapSilentAuto), cfg.SwapDailyLimit, mode, now, tenantID)
	if err != nil {
		return err
	}
	return applyBudgetModeTx(tx, tenantID, mode, now)
}

// applyBudgetModeTx keeps a mode change from bypassing an enforced pool
// budget: leaving pool_managed cancels any waiting resume, and a managed
// tenant keeps its current account only inside the enforced pool and within
// its personal account budget.
func applyBudgetModeTx(tx *sql.Tx, tenantID, mode string, now int64) error {
	if mode != AccessPoolManaged {
		if err := cancelBudgetResumesTx(tx, tenantID); err != nil {
			return err
		}
		return deleteBudgetWaitTx(tx, tenantID)
	}
	var current string
	if err := tx.QueryRow(`SELECT current_account_id FROM tenants WHERE id=?`, tenantID).Scan(&current); err != nil || current == "" {
		return err
	}
	switch err := budgetTargetCheckQ(tx, tenantID, current, now); {
	case errors.Is(err, ErrBudgetOutsidePool), errors.Is(err, ErrAccountBudget):
		_, err = tx.Exec(`UPDATE tenants SET current_account_id='' WHERE id=? AND current_account_id=?`, tenantID, current)
		return err
	case err != nil && !errors.Is(err, ErrForbidden):
		return err
	}
	// Pool exhaustion or unverifiable usage keeps the binding; dispatch and
	// the budget cleanup refuse service until the budget allows it again.
	return nil
}

// retireDisallowedSingleGrantsTx converts open standalone grants on oldSingle
// after a single-mode tenant switches to a pool-based mode. If the new pools do
// not cover oldSingle, ends_at is set to now so ExpireGrants reclaims them via
// protocol (Mode A wipe, Mode B two-phase return); if covered, via_pool becomes
// 1 so reconcilePoolGrantsTx aligns them with the pool expiry.
func (s *Store) retireDisallowedSingleGrantsTx(tx *sql.Tx, tenantID, oldSingle string, now int64) error {
	if oldSingle == "" {
		return nil
	}
	covered, _, err := effectivePoolExpiryTx(tx, tenantID, oldSingle, now)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE devices SET grant_seq=grant_seq+1,device_seq=device_seq+1
 WHERE id IN (SELECT device_id FROM grants WHERE tenant_id=? AND account_id=? AND via_pool=0 AND status IN ('active','standby'))`, tenantID, oldSingle); err != nil {
		return err
	}
	if covered {
		_, err = tx.Exec(`UPDATE grants SET via_pool=1 WHERE tenant_id=? AND account_id=? AND via_pool=0 AND status IN ('active','standby')`,
			tenantID, oldSingle)
		return err
	}
	_, err = tx.Exec(`UPDATE grants SET via_pool=1, ends_at=? WHERE tenant_id=? AND account_id=? AND via_pool=0 AND status IN ('active','standby')`,
		now, tenantID, oldSingle)
	return err
}

// ClearStaleManagedTargets clears current_account_id for any pool_managed tenant
// whose bound account is no longer covered by an unexpired pool, and returns those tenant IDs
// plus any active pool_managed tenants with empty current_account_id that have active devices and a valid pool.
func (s *Store) ClearStaleManagedTargets(tenantID string) ([]string, error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`UPDATE tenants SET current_account_id=''
		WHERE access_mode='pool_managed' AND current_account_id<>''
		  AND (?='' OR id=?)
		  AND NOT EXISTS(
		    SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
		    WHERE tp.tenant_id=tenants.id AND pa.account_id=tenants.current_account_id
		      AND (tp.expires_at=0 OR tp.expires_at>?))
		RETURNING id`, tenantID, tenantID, now)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var affected []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if !seen[id] {
			seen[id] = true
			affected = append(affected, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// An enforced pool budget narrows coverage to that pool only.
	var bound [][2]string
	rows, err = tx.Query(`SELECT id, current_account_id FROM tenants
		WHERE access_mode='pool_managed' AND current_account_id<>'' AND (?='' OR id=?)`, tenantID, tenantID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, cur string
		if err := rows.Scan(&id, &cur); err != nil {
			rows.Close()
			return nil, err
		}
		bound = append(bound, [2]string{id, cur})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, b := range bound {
		pool, err := budgetPoolQ(tx, b[0])
		if err != nil {
			return nil, err
		}
		if pool == "" {
			continue
		}
		in, err := accountInPoolQ(tx, b[0], pool, b[1], now)
		if err != nil {
			return nil, err
		}
		if in {
			continue
		}
		if _, err := tx.Exec(`UPDATE tenants SET current_account_id='' WHERE id=? AND current_account_id=?`, b[0], b[1]); err != nil {
			return nil, err
		}
		if !seen[b[0]] {
			seen[b[0]] = true
			affected = append(affected, b[0])
		}
	}
	return affected, tx.Commit()
}

// ListManagedTenantsNeedingDispatch lists active pool_managed tenants with an
// empty current_account_id that have at least one active device and one valid pool.
func (s *Store) ListManagedTenantsNeedingDispatch() ([]string, error) {
	now := s.now().Unix()
	return s.queryIDs(`SELECT t.id FROM tenants t
		WHERE t.status='active' AND t.access_mode='pool_managed' AND t.current_account_id=''
		  AND EXISTS(SELECT 1 FROM devices d WHERE d.tenant_id=t.id AND d.status='active')
		  AND EXISTS(SELECT 1 FROM tenant_pools tp WHERE tp.tenant_id=t.id AND (tp.expires_at=0 OR tp.expires_at>?))`, now)
}

// BindGrantToPoolExpiry converts an open Mode A grant of a pool_managed tenant
// to follow its covering pool expiry (via_pool=1, follow_pool_expiry=1).
func (s *Store) BindGrantToPoolExpiry(grantID string) (Grant, error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return Grant{}, err
	}
	defer tx.Rollback()
	var g Grant
	var via, follow int
	err = tx.QueryRow(`SELECT id, tenant_id, account_id, device_id, kind, status, starts_at, ends_at, via_pool, follow_pool_expiry, rental
		FROM grants WHERE id=? AND status IN ('active','standby')`, grantID).
		Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.StartsAt, &g.EndsAt, &via, &follow, &g.Rental)
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}
	if err != nil {
		return g, err
	}
	if err := budgetCheckQ(tx, g.TenantID, g.AccountID, g.quotaKind(), now); err != nil {
		return g, err
	}
	has, effExp, err := effectivePoolExpiryTx(tx, g.TenantID, g.AccountID, now)
	if err != nil {
		return g, err
	}
	if !has {
		return g, fmt.Errorf("%w: 该账号不在租户的有效号池中", ErrConflict)
	}
	if via == 1 && follow == 1 && g.EndsAt == effExp {
		g.ViaPool, g.FollowPoolExpiry = true, true
		return g, tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE grants SET via_pool=1, follow_pool_expiry=1, ends_at=? WHERE id=?`, effExp, g.ID); err != nil {
		return g, err
	}
	if err := tx.QueryRow(`UPDATE devices SET grant_seq = grant_seq + 1, device_seq=device_seq+1 WHERE id=? RETURNING device_seq`, g.DeviceID).Scan(&g.DeviceSeq); err != nil {
		return g, err
	}
	g.EndsAt, g.ViaPool, g.FollowPoolExpiry = effExp, true, true
	return g, tx.Commit()
}

// HasValidPoolForAccount reports whether an unexpired pool of tenantID
// currently covers accountID. A pool_managed tenant with an enforced pool
// budget is covered only by that pool.
func (s *Store) HasValidPoolForAccount(tenantID, accountID string) (bool, error) {
	now := s.now().Unix()
	has, _, err := effectivePoolExpiryTx(s.db, tenantID, accountID, now)
	if err != nil || !has {
		return has, err
	}
	pool, err := budgetPoolQ(s.db, tenantID)
	if err != nil || pool == "" {
		return has, err
	}
	return accountInPoolQ(s.db, tenantID, pool, accountID, now)
}

// SetTenantCurrentAccount atomically moves a managed tenant from expected to next.
func (s *Store) SetTenantCurrentAccount(tenantID, expected, next, actor string) error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if next != "" {
		var allowed bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
			WHERE tp.tenant_id=? AND pa.account_id=? AND (tp.expires_at=0 OR tp.expires_at>?))`, tenantID, next, now).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("%w: 目标账号不在本租户的有效号池中或号池已过期", ErrForbidden)
		}
		if err := budgetAssignmentQ(tx, tenantID, next, now); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`UPDATE tenants SET current_account_id=? WHERE id=? AND access_mode='pool_managed' AND current_account_id=?`, next, tenantID, expected)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("%w: 当前账号已变更，请重试", ErrConflict)
	}
	if next != "" {
		// Served again: a waiting budget tenant has resumed.
		if err := deleteBudgetWaitTx(tx, tenantID); err != nil {
			return err
		}
	}
	var label string
	_ = tx.QueryRow(`SELECT label FROM accounts WHERE id=?`, next).Scan(&label)
	if err := s.recordAuditTx(tx, tenantID, actor, "托管号池切换当前账号", "tenant", tenantID, label, now); err != nil {
		return err
	}
	return tx.Commit()
}

// PickManagedAccount selects the healthiest dispatchable account from the
// tenant's pools: healthy before diagnostic states, then the fewest open
// grants, then the most 5h quota left. Leased or busy B accounts are skipped.
// With an enforced pool budget only that pool is used (see pickBudgetAccountQ).
func (s *Store) PickManagedAccount(tenantID string, exclude ...string) (string, error) {
	return pickManagedAccountQ(s.db, tenantID, s.now().Unix(), exclude...)
}

func pickManagedAccountQ(q BudgetQuery, tenantID string, now int64, exclude ...string) (string, error) {
	pool, err := budgetPoolQ(q, tenantID)
	if err != nil {
		return "", err
	}
	if pool != "" {
		target, stop, err := pickBudgetAccountQ(q, tenantID, pool, now, "", exclude...)
		if stop != nil {
			return "", stop
		}
		return target, err
	}
	rows, err := q.Query(`SELECT DISTINCT a.id, a.dispatch_mode, a.health_status, a.quota_json,
		(SELECT count(*) FROM grants g WHERE g.account_id=a.id AND g.status IN ('active','standby','returning')) AS cur
		FROM accounts a
		JOIN pool_accounts pa ON pa.account_id=a.id
		JOIN tenant_pools tp ON tp.pool_id=pa.pool_id
		WHERE tp.tenant_id=? AND (tp.expires_at=0 OR tp.expires_at>?)
		  AND a.refresh_owner='server' AND a.mode IN ('idle','shared')
		  AND (a.at_expires_at=0 OR a.at_expires_at>? OR a.has_refresh_token=1)
		  AND NOT `+unhealthySQL+`
		  AND NOT (a.dispatch_mode='lease' AND EXISTS(
		    SELECT 1 FROM tenants t2 WHERE t2.id<>? AND t2.status='active'
		      AND ((t2.access_mode='pool_managed' AND t2.current_account_id=a.id)
		        OR (t2.access_mode='single' AND t2.single_account_id=a.id))))`, tenantID, now, now, now, tenantID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type cand struct {
		id      string
		rank    int
		cur     int
		usedPct float64
	}
	var cands []cand
	for rows.Next() {
		var id, dispatch, health, qjson string
		var cur int
		if err := rows.Scan(&id, &dispatch, &health, &qjson, &cur); err != nil {
			return "", err
		}
		if slices.Contains(exclude, id) {
			continue
		}
		if dispatch == GrantLease && cur > 0 {
			continue
		}
		c := cand{id: id, cur: cur, usedPct: 50}
		if health != HealthHealthy && health != HealthRateLimited {
			c.rank = 1
		}
		if qjson != "" {
			var q QuotaSnapshot
			if json.Unmarshal([]byte(qjson), &q) == nil {
				if !q.Allowed || q.LimitReached || q.PrimaryUsedPercent >= 100 || q.SecondaryUsedPercent >= 100 {
					continue
				}
				c.usedPct = q.PrimaryUsedPercent
			}
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(cands) == 0 {
		return "", fmt.Errorf("%w: 池内暂无可用备选账号", ErrConflict)
	}
	slices.SortStableFunc(cands, func(a, b cand) int {
		if a.rank != b.rank {
			return a.rank - b.rank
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
	return cands[0].id, nil
}

// ListTenantVisibleAccountIDs returns the accounts a tenant may see: its pools
// for pool_free, the bound account for single and the current valid one for pool_managed.
func (s *Store) ListTenantVisibleAccountIDs(tenantID string) ([]string, error) {
	t, err := s.GetTenantAccess(tenantID)
	if err != nil {
		return nil, err
	}
	if id := t.TargetAccountID(); t.AccessMode != AccessPoolFree {
		if id == "" {
			return nil, nil
		}
		if t.AccessMode == AccessPoolManaged {
			ok, err := s.HasValidPoolForAccount(tenantID, id)
			if err != nil || !ok {
				return nil, err
			}
		}
		return []string{id}, nil
	}
	return s.ListTenantAccountIDs(tenantID)
}

// TenantDeviceGrant is an open grant of a device used by auto dispatch.
type TenantDeviceGrant struct {
	GrantID          string
	AccountID        string
	Kind             string
	Status           string
	EndsAt           int64
	ViaPool          bool
	FollowPoolExpiry bool
	Rental           bool
}

// ListDeviceOpenGrants returns every open grant of a device.
func (s *Store) ListDeviceOpenGrants(deviceID string) ([]TenantDeviceGrant, error) {
	rows, err := s.db.Query(`SELECT id, account_id, kind, status, ends_at, via_pool, follow_pool_expiry, rental FROM grants
		WHERE device_id=? AND status IN ('active','standby','returning') ORDER BY created_at`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TenantDeviceGrant
	for rows.Next() {
		var g TenantDeviceGrant
		var viaPool, follow int
		if err := rows.Scan(&g.GrantID, &g.AccountID, &g.Kind, &g.Status, &g.EndsAt, &viaPool, &follow, &g.Rental); err != nil {
			return nil, err
		}
		g.ViaPool, g.FollowPoolExpiry = viaPool != 0, follow != 0
		out = append(out, g)
	}
	return out, rows.Err()
}

// ListTenantDevicesOnAccount lists active devices of a tenant holding an open grant on accountID.
func (s *Store) ListTenantDevicesOnAccount(tenantID, accountID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT g.device_id FROM grants g JOIN devices d ON d.id=g.device_id
		WHERE g.tenant_id=? AND g.account_id=? AND g.status IN ('active','standby','returning') AND d.status='active'`, tenantID, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ExtendShareGrant pushes an open non-expired custom-duration share grant's end forward (auto-dispatch renewal).
func (s *Store) ExtendShareGrant(grantID string, endsAt int64) error {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var deviceID string
	var g Grant
	err = tx.QueryRow(`UPDATE grants SET ends_at=? WHERE id=? AND kind='share' AND status IN ('active','standby') AND follow_pool_expiry=0 AND ends_at>? AND ends_at<? RETURNING device_id,tenant_id,account_id,kind,rental`, endsAt, grantID, now, endsAt).Scan(&deviceID, &g.TenantID, &g.AccountID, &g.Kind, &g.Rental)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = budgetCheckQ(tx, g.TenantID, g.AccountID, g.quotaKind(), now); err != nil {
		return err
	}
	if err = bumpDevice(tx, deviceID); err != nil {
		return err
	}
	return tx.Commit()
}

// SetPoolShowActiveUsers toggles whether tenants see per-account concurrent users.
func (s *Store) SetPoolShowActiveUsers(poolID string, show bool) error {
	res, err := s.db.Exec(`UPDATE pools SET show_active_users=? WHERE id=?`, boolToInt(show), poolID)
	return requireOneRow(res, err)
}

func requireOneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListTenantActiveDevices lists every active device of a tenant.
func (s *Store) ListTenantActiveDevices(tenantID string) ([]string, error) {
	return s.queryIDs(`SELECT id FROM devices WHERE tenant_id=? AND status='active' ORDER BY created_at`, tenantID)
}

// ListAutoRenewDevices lists devices of single/managed tenants whose custom-duration
// share on the tenant's bound account ends within `within` seconds and can be extended.
// Permanent (ends_at=0) and pool-following grants do not need periodic renewal.
func (s *Store) ListAutoRenewDevices(within int64) ([]string, error) {
	now := s.now().Unix()
	return s.queryIDs(`SELECT DISTINCT g.device_id FROM grants g
		JOIN tenants t ON t.id=g.tenant_id
		JOIN devices d ON d.id=g.device_id AND d.status='active'
		WHERE t.status='active' AND t.access_mode IN ('single','pool_managed')
		  AND g.account_id = CASE t.access_mode WHEN 'single' THEN t.single_account_id ELSE t.current_account_id END
		  AND g.kind='share' AND g.status IN ('active','standby') AND g.follow_pool_expiry=0
		  AND g.ends_at > ? AND g.ends_at - ? < ?`, now, now, within)
}

func (s *Store) queryIDs(query string, args ...any) ([]string, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
