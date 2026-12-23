package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Account health states. Kept in sync with internal/oauth/health.go.
const (
	HealthHealthy     = "healthy"
	HealthRateLimited = "rate_limited"
	HealthDowngraded  = "downgraded"
	HealthBanned      = "banned"
	HealthAuthInvalid = "auth_invalid"
	HealthProbeError  = "probe_error"

	strikeWindowSeconds = 3 * 3600
	strikeBanThreshold  = 3
)

// accessHealthColumns are appended to the idempotent column migration list
// in initialize(); every default keeps existing rows behaving as before.
var accessHealthColumns = []struct{ table, name, ddl string }{
	{"pools", "show_active_users", `ALTER TABLE pools ADD COLUMN show_active_users INTEGER NOT NULL DEFAULT 1`},
	{"tenants", "user_kind", `ALTER TABLE tenants ADD COLUMN user_kind TEXT NOT NULL DEFAULT 'pool' CHECK(user_kind IN ('exclusive','pool'))`},
	{"tenants", "exclusive_auto_switch", `ALTER TABLE tenants ADD COLUMN exclusive_auto_switch INTEGER NOT NULL DEFAULT 0`},
	{"tenants", "exclusive_auto_chosen", `ALTER TABLE tenants ADD COLUMN exclusive_auto_chosen INTEGER NOT NULL DEFAULT 0`},
	{"tenants", "exclusive_current_id", `ALTER TABLE tenants ADD COLUMN exclusive_current_id TEXT NOT NULL DEFAULT ''`},
	{"tenants", "access_mode", `ALTER TABLE tenants ADD COLUMN access_mode TEXT NOT NULL DEFAULT 'pool_free' CHECK(access_mode IN ('single','pool_free','pool_managed'))`},
	{"tenants", "single_account_id", `ALTER TABLE tenants ADD COLUMN single_account_id TEXT NOT NULL DEFAULT ''`},
	{"tenants", "current_account_id", `ALTER TABLE tenants ADD COLUMN current_account_id TEXT NOT NULL DEFAULT ''`},
	{"tenants", "swap_policy", `ALTER TABLE tenants ADD COLUMN swap_policy TEXT NOT NULL DEFAULT 'manual' CHECK(swap_policy IN ('manual','auto'))`},
	{"tenants", "swap_auto_triggers", `ALTER TABLE tenants ADD COLUMN swap_auto_triggers TEXT NOT NULL DEFAULT 'banned,auth_invalid,downgraded'`},
	{"tenants", "swap_silent_auto", `ALTER TABLE tenants ADD COLUMN swap_silent_auto INTEGER NOT NULL DEFAULT 0`},
	{"tenants", "swap_daily_limit", `ALTER TABLE tenants ADD COLUMN swap_daily_limit INTEGER NOT NULL DEFAULT 3`},
	{"accounts", "health_status", `ALTER TABLE accounts ADD COLUMN health_status TEXT NOT NULL DEFAULT 'healthy' CHECK(health_status IN ('healthy','rate_limited','downgraded','banned','auth_invalid','probe_error'))`},
	{"accounts", "health_code", `ALTER TABLE accounts ADD COLUMN health_code TEXT NOT NULL DEFAULT ''`},
	{"accounts", "health_reason", `ALTER TABLE accounts ADD COLUMN health_reason TEXT NOT NULL DEFAULT ''`},
	{"accounts", "health_probe_level", `ALTER TABLE accounts ADD COLUMN health_probe_level TEXT NOT NULL DEFAULT ''`},
	{"accounts", "health_checked_at", `ALTER TABLE accounts ADD COLUMN health_checked_at INTEGER NOT NULL DEFAULT 0`},
	{"accounts", "rate_limit_reset_at", `ALTER TABLE accounts ADD COLUMN rate_limit_reset_at INTEGER NOT NULL DEFAULT 0`},
	{"accounts", "consec_403_count", `ALTER TABLE accounts ADD COLUMN consec_403_count INTEGER NOT NULL DEFAULT 0`},
	{"accounts", "consec_403_window_at", `ALTER TABLE accounts ADD COLUMN consec_403_window_at INTEGER NOT NULL DEFAULT 0`},
	{"accounts", "consec_401_count", `ALTER TABLE accounts ADD COLUMN consec_401_count INTEGER NOT NULL DEFAULT 0`},
	{"accounts", "expected_plan_type", `ALTER TABLE accounts ADD COLUMN expected_plan_type TEXT NOT NULL DEFAULT ''`},
}

// unhealthySQL is a SQL predicate (on alias a) excluding accounts that must
// never be selected for dispatch. Expired rate limits count as recovered.
const unhealthySQL = `(a.health_status IN ('banned','auth_invalid','downgraded') OR
	(a.health_status='rate_limited' AND (a.rate_limit_reset_at=0 OR a.rate_limit_reset_at>?)))`

// IsSevereHealth reports a state that blocks dispatch and may trigger a swap.
func IsSevereHealth(status string) bool {
	switch status {
	case HealthBanned, HealthAuthInvalid, HealthDowngraded, HealthRateLimited:
		return true
	}
	return false
}

// AccountHealth is the persisted health classification of one account.
type AccountHealth struct {
	AccountID        string
	Status           string
	Code             string
	Reason           string
	ProbeLevel       string
	CheckedAt        int64
	RateLimitResetAt int64
	Consec403        int
	Consec401        int
	ExpectedPlanType string
	PreviousStatus   string
}

// HealthUpdate describes one probe outcome.
type HealthUpdate struct {
	AccountID    string
	Status       string
	Code         string
	Reason       string
	ProbeLevel   string
	ResetAt      int64
	Strike403    bool   // structured 403 counted in the 3h sliding window
	Count401     bool   // plain 401 observed
	SoftRecover  bool   // a successful L1 refresh only clears credential/diagnostic states
	ObservedPlan string // plan_type reported by upstream, remembered when paid
}

// GetAccountHealth loads the stored classification for one account.
func (s *Store) GetAccountHealth(accountID string) (AccountHealth, error) {
	return getAccountHealth(s.db, accountID)
}

func getAccountHealth(q interface{ QueryRow(string, ...any) *sql.Row }, accountID string) (AccountHealth, error) {
	h := AccountHealth{AccountID: accountID}
	err := q.QueryRow(`SELECT health_status, health_code, health_reason, health_probe_level, health_checked_at,
		rate_limit_reset_at, consec_403_count, consec_401_count, expected_plan_type FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?`, accountID).
		Scan(&h.Status, &h.Code, &h.Reason, &h.ProbeLevel, &h.CheckedAt, &h.RateLimitResetAt, &h.Consec403, &h.Consec401, &h.ExpectedPlanType)
	if errors.Is(err, sql.ErrNoRows) {
		return h, deletedOrMissing(q, accountID)
	}
	return h, err
}

// ApplyAccountHealth persists a probe outcome with the anti-false-positive
// rules: diagnostics never override an account-level failure, structured 403s
// escalate to banned only on the third strike inside 3 hours, and any healthy
// probe clears the counters.
func (s *Store) ApplyAccountHealth(u HealthUpdate) (AccountHealth, error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return AccountHealth{}, err
	}
	defer tx.Rollback()
	cur, err := getAccountHealth(tx, u.AccountID)
	if err != nil {
		return cur, err
	}
	next := cur
	next.PreviousStatus = cur.Status
	next.CheckedAt = now
	if u.ProbeLevel != "" {
		next.ProbeLevel = u.ProbeLevel
	}
	if next.ExpectedPlanType == "" {
		if p := strings.ToLower(strings.TrimSpace(u.ObservedPlan)); p != "" && p != "free" && p != "unknown" {
			next.ExpectedPlanType = p
		}
	}
	status := u.Status
	code, reason := u.Code, truncateErr(u.Reason)
	if u.Strike403 {
		if cur.Consec403 == 0 || now-s.strikeWindow(tx, u.AccountID) > strikeWindowSeconds {
			next.Consec403 = 1
			if _, err := tx.Exec(`UPDATE accounts SET consec_403_window_at=? WHERE id=?`, now, u.AccountID); err != nil {
				return cur, err
			}
		} else {
			next.Consec403 = cur.Consec403 + 1
		}
		if next.Consec403 >= strikeBanThreshold {
			status, code, reason = HealthBanned, "consecutive_403", "3 小时内连续 403，判定账号异常"
		} else {
			status, code = HealthProbeError, fmt.Sprintf("http_403_strike_%d/%d", next.Consec403, strikeBanThreshold)
		}
	}
	if u.Count401 {
		next.Consec401 = cur.Consec401 + 1
	}
	l3Active := cur.ProbeLevel == "l3_responses" && ((cur.Status != HealthHealthy && !(cur.Status == HealthRateLimited && cur.RateLimitResetAt > 0 && cur.RateLimitResetAt <= now)) || cur.Consec403 > 0)
	switch {
	case status == HealthHealthy && u.SoftRecover:
		next.Consec401 = 0
		if !l3Active && cur.Consec403 == 0 && (cur.Status == HealthAuthInvalid || cur.Status == HealthProbeError) {
			next.Status, next.Code, next.Reason = HealthHealthy, "", ""
		} else if cur.ProbeLevel != "" {
			next.ProbeLevel = cur.ProbeLevel
		}
	case status == HealthHealthy && u.ProbeLevel == "l2_usage" && l3Active:
		// L2 (/wham/usage) cannot disprove a deeper L3 (/codex/responses) failure
		// or clear L3 403 strikes; only a clean L3 probe or admin re-login clears it.
		next.ProbeLevel = cur.ProbeLevel
	case status == HealthHealthy:
		next.Status, next.Code, next.Reason = HealthHealthy, "", ""
		next.Consec403, next.Consec401, next.RateLimitResetAt = 0, 0, 0
		if _, err := tx.Exec(`UPDATE accounts SET consec_403_window_at=0 WHERE id=?`, u.AccountID); err != nil {
			return cur, err
		}
	case status == HealthProbeError && IsSevereHealth(cur.Status) && !(cur.Status == HealthRateLimited && cur.RateLimitResetAt > 0 && cur.RateLimitResetAt <= now):
		// Keep the stronger verdict; only the timestamp moves forward.
		if cur.ProbeLevel == "l3_responses" && u.ProbeLevel != "l3_responses" {
			next.ProbeLevel = cur.ProbeLevel
		}
	default:
		next.Status, next.Code, next.Reason = status, code, reason
		if status == HealthRateLimited {
			next.RateLimitResetAt = u.ResetAt
		} else if status != HealthProbeError {
			next.RateLimitResetAt = 0
		}
	}
	if _, err := tx.Exec(`UPDATE accounts SET health_status=?, health_code=?, health_reason=?, health_probe_level=?, health_checked_at=?,
		rate_limit_reset_at=?, consec_403_count=?, consec_401_count=?, expected_plan_type=? WHERE id=?`,
		next.Status, next.Code, next.Reason, next.ProbeLevel, next.CheckedAt, next.RateLimitResetAt,
		next.Consec403, next.Consec401, next.ExpectedPlanType, u.AccountID); err != nil {
		return cur, err
	}
	if next.Status != cur.Status && next.Status != HealthHealthy {
		var gen int64
		_ = tx.QueryRow(`SELECT generation FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?`, u.AccountID).Scan(&gen)
		if err := s.recordTokenEventTx(tx, u.AccountID, gen, "health", "error", fmt.Sprintf("健康状态 %s (%s)", next.Status, next.Code), now); err != nil {
			return cur, err
		}
	}
	return next, tx.Commit()
}

func (s *Store) strikeWindow(tx *sql.Tx, accountID string) int64 {
	var at int64
	_ = tx.QueryRow(`SELECT consec_403_window_at FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?`, accountID).Scan(&at)
	return at
}

// MarkTeamLinkedBanned marks every other account of the same ChatGPT
// workspace as banned after a deactivated_workspace response.
func (s *Store) MarkTeamLinkedBanned(chatgptAccountID, sourceAccountID, code, reason string) ([]string, error) {
	chatgptAccountID = strings.TrimSpace(chatgptAccountID)
	if chatgptAccountID == "" {
		return nil, nil
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var workspace string
	if err := tx.QueryRow(`SELECT chatgpt_account_id FROM accounts WHERE id=? AND deleted_at=0 AND exclusive_id IS NULL`, sourceAccountID).Scan(&workspace); errors.Is(err, sql.ErrNoRows) {
		return nil, deletedOrMissing(tx, sourceAccountID)
	} else if err != nil {
		return nil, err
	}
	if workspace != chatgptAccountID {
		return nil, ErrGenerationConflict
	}
	rows, err := tx.Query(`UPDATE accounts SET health_status='banned', health_code=?, health_reason=?, health_checked_at=?, rate_limit_reset_at=0
		WHERE deleted_at=0 AND chatgpt_account_id=? AND id<>? AND health_status<>'banned' RETURNING id`,
		code, truncateErr(reason), now, chatgptAccountID, sourceAccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, tx.Commit()
}

// ResetAccountHealth clears the classification after an administrator re-login.
func (s *Store) ResetAccountHealth(accountID string) error {
	res, err := s.db.Exec(`UPDATE accounts SET health_status='healthy', health_code='', health_reason='', health_probe_level='',
		health_checked_at=0, rate_limit_reset_at=0, consec_403_count=0, consec_403_window_at=0, consec_401_count=0 WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?`, accountID)
	return requireOne(res, err)
}

// RecoverExpiredRateLimits returns rate-limited accounts to healthy once their reset point passed,
// clearing stale quota snapshots so they become selectable again immediately.
func (s *Store) RecoverExpiredRateLimits() (int64, error) {
	now := s.now().Unix()
	res, err := s.db.Exec(`UPDATE accounts SET health_status='healthy', health_code='', health_reason='', rate_limit_reset_at=0,
		quota_json='', quota_updated_at=0, health_checked_at=?
		WHERE health_status='rate_limited' AND rate_limit_reset_at>0 AND rate_limit_reset_at<=?`, now, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// tenantHealthText is the only health wording shown to tenants: no codes,
// proxies or internal diagnostics.
func tenantHealthText(status string) (string, string) {
	switch status {
	case HealthBanned:
		return HealthBanned, "账号异常"
	case HealthAuthInvalid:
		return HealthAuthInvalid, "账号异常"
	case HealthDowngraded:
		return HealthDowngraded, "会员已降级"
	case HealthRateLimited:
		return HealthRateLimited, "限流中"
	default:
		return HealthHealthy, ""
	}
}

// TenantHealthView is the tenant-safe status and wording for a health state.
func TenantHealthView(status string) (string, string) { return tenantHealthText(status) }
