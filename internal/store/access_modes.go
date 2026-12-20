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
// ExpiresAt == 0 always means "no expiry".
type TenantAccess struct {
	TenantID         string
	Name             string
	Status           string
	ExpiresAt        int64
	AccessMode       string
	SingleAccountID  string
	CurrentAccountID string
	SwapPolicy       string
	SwapAutoTriggers []string
	SwapSilentAuto   bool
	SwapDailyLimit   int
}

// Active reports whether the tenant can currently receive grants.
func (t TenantAccess) Active(now int64) bool {
	return t.Status == "active" && (t.ExpiresAt == 0 || t.ExpiresAt > now)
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

const tenantAccessCols = `id, name, status, expires_at, access_mode, single_account_id, current_account_id,
	swap_policy, swap_auto_triggers, swap_silent_auto, swap_daily_limit`

func scanTenantAccess(row interface{ Scan(...any) error }) (TenantAccess, error) {
	var t TenantAccess
	var triggers string
	var silent int
	err := row.Scan(&t.TenantID, &t.Name, &t.Status, &t.ExpiresAt, &t.AccessMode, &t.SingleAccountID, &t.CurrentAccountID,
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
// current account is in a severe health state or needs an administrator.
func (s *Store) ListSilentSwapTenants() ([]TenantAccess, []string, error) {
	now := s.now().Unix()
	rows, err := s.db.Query(`SELECT t.id, t.name, t.status, t.expires_at, t.access_mode, t.single_account_id, t.current_account_id,
		t.swap_policy, t.swap_auto_triggers, t.swap_silent_auto, t.swap_daily_limit,
		CASE WHEN a.health_status='healthy' OR a.health_status='probe_error' THEN
			CASE WHEN a.mode IN ('needs_relogin','lease_lost') THEN 'auth_invalid' ELSE a.health_status END
		ELSE a.health_status END
		FROM tenants t JOIN accounts a ON a.id=t.current_account_id
		WHERE t.access_mode='pool_managed' AND t.swap_silent_auto=1 AND t.status='active' AND (t.expires_at=0 OR t.expires_at>?)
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
		if err := rows.Scan(&t.TenantID, &t.Name, &t.Status, &t.ExpiresAt, &t.AccessMode, &t.SingleAccountID, &t.CurrentAccountID,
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
		if single == "" {
			return fmt.Errorf("%w: 固定单账号模式请选择账号", ErrInvalid)
		}
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM accounts WHERE id=?)`, single).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: 指定的账号不存在", ErrInvalid)
		}
	}
	// A managed tenant keeps its current account only while it stays in an unexpired assigned pool.
	_, err := tx.Exec(`UPDATE tenants SET access_mode=?, single_account_id=?, swap_policy=?, swap_auto_triggers=?, swap_silent_auto=?, swap_daily_limit=?,
		current_account_id=CASE WHEN ?='pool_managed' AND EXISTS(
			SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
			WHERE tp.tenant_id=tenants.id AND pa.account_id=tenants.current_account_id
			  AND (tp.expires_at=0 OR tp.expires_at>?)) THEN current_account_id ELSE '' END
		WHERE id=?`, mode, single, policy, triggers, boolToInt(cfg.SwapSilentAuto), cfg.SwapDailyLimit, mode, now, tenantID)
	return err
}

// HasValidPoolForAccount reports whether an unexpired pool of tenantID currently covers accountID.
func (s *Store) HasValidPoolForAccount(tenantID, accountID string) (bool, error) {
	has, _, err := effectivePoolExpiryTx(s.db, tenantID, accountID, s.now().Unix())
	return has, err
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
	}
	res, err := tx.Exec(`UPDATE tenants SET current_account_id=? WHERE id=? AND access_mode='pool_managed' AND current_account_id=?`, next, tenantID, expected)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("%w: 当前账号已变更，请重试", ErrConflict)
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
func (s *Store) PickManagedAccount(tenantID string, exclude ...string) (string, error) {
	now := s.now().Unix()
	rows, err := s.db.Query(`SELECT DISTINCT a.id, a.dispatch_mode, a.health_status, a.quota_json,
		(SELECT count(*) FROM grants g WHERE g.account_id=a.id AND g.status IN ('active','standby','returning')) AS cur
		FROM accounts a
		JOIN pool_accounts pa ON pa.account_id=a.id
		JOIN tenant_pools tp ON tp.pool_id=pa.pool_id
		WHERE tp.tenant_id=? AND (tp.expires_at=0 OR tp.expires_at>?)
		  AND a.refresh_owner='server' AND a.mode IN ('idle','shared')
		  AND (a.at_expires_at=0 OR a.at_expires_at>? OR a.has_refresh_token=1)
		  AND NOT `+unhealthySQL, tenantID, now, now, now)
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
// for pool_free, the bound account for single and the current one for pool_managed.
func (s *Store) ListTenantVisibleAccountIDs(tenantID string) ([]string, error) {
	t, err := s.GetTenantAccess(tenantID)
	if err != nil {
		return nil, err
	}
	if id := t.TargetAccountID(); t.AccessMode != AccessPoolFree {
		if id == "" {
			return nil, nil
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
}

// ListDeviceOpenGrants returns every open grant of a device.
func (s *Store) ListDeviceOpenGrants(deviceID string) ([]TenantDeviceGrant, error) {
	rows, err := s.db.Query(`SELECT id, account_id, kind, status, ends_at, via_pool, follow_pool_expiry FROM grants
		WHERE device_id=? AND status IN ('active','standby','returning') ORDER BY created_at`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TenantDeviceGrant
	for rows.Next() {
		var g TenantDeviceGrant
		var viaPool, follow int
		if err := rows.Scan(&g.GrantID, &g.AccountID, &g.Kind, &g.Status, &g.EndsAt, &viaPool, &follow); err != nil {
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

// ExtendShareGrant pushes an open custom-duration share grant's end forward (auto-dispatch renewal).
func (s *Store) ExtendShareGrant(grantID string, endsAt int64) error {
	_, err := s.db.Exec(`UPDATE grants SET ends_at=? WHERE id=? AND kind='share' AND status IN ('active','standby') AND follow_pool_expiry=0 AND ends_at>0 AND ends_at<?`, endsAt, grantID, endsAt)
	return err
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
