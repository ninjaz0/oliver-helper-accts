package store

import (
	"database/sql"
	"errors"
	"fmt"
)

func budgetPoolQ(q BudgetQuery, tenant string) (string, error) {
	var pool string
	err := q.QueryRow(`SELECT b.target_id FROM budget_rules b JOIN tenants t ON t.id=b.tenant_id
       WHERE b.tenant_id=? AND b.scope='pool' AND b.state='enforce' AND t.access_mode='pool_managed'`, tenant).Scan(&pool)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return pool, err
}
func (s *Store) CheckBudget(tenant, account, kind string) error {
	return budgetCheckQ(s.db, tenant, account, kind, s.Now().Unix())
}

// AccountEligibility summarizes read-only A-mode grant and swap-out eligibility
// derived from the same health and budget gate rules enforced at write time.
type AccountEligibility struct {
	AccountID  string `json:"accountId"`
	CanGrant   bool   `json:"canGrant"`
	CanSwapOut bool   `json:"canSwapOut"`
	Code       string `json:"code,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// EvaluateAccountEligibility evaluates visible accounts for tenantID without
// disclosing hidden accounts or pool rules.
func (s *Store) EvaluateAccountEligibility(tenantID string, accountIDs []string) (map[string]AccountEligibility, error) {
	out := make(map[string]AccountEligibility, len(accountIDs))
	if tenantID == "" || len(accountIDs) == 0 {
		return out, nil
	}
	now := s.Now().Unix()
	for _, aid := range accountIDs {
		var health, dispatchMode, mode, owner string
		err := s.db.QueryRow(
			`SELECT health_status, dispatch_mode, mode, refresh_owner FROM accounts WHERE exclusive_id IS NULL AND id=?`, aid,
		).Scan(&health, &dispatchMode, &mode, &owner)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		res := AccountEligibility{AccountID: aid, CanGrant: true, CanSwapOut: true}
		if err := checkGrantHealth(health); err != nil {
			res.CanGrant = false
			res.Code = DenialCode(err)
			res.Reason = err.Error()
			out[aid] = res
			continue
		}
		if dispatchMode == GrantShare {
			if _, _, err := budgetGate(s.db, tenantID, aid, now, false); err != nil {
				res.CanGrant = false
				res.Code = DenialCode(err)
				res.Reason = err.Error()
				// Pool-level exhaustion or missing verification blocks swapping too;
				// single-account exhaustion still allows swapping out to another account.
				if errors.Is(err, ErrPoolBudget) || errors.Is(err, ErrBudgetData) || errors.Is(err, ErrForbidden) {
					res.CanSwapOut = false
				}
			}
		}
		out[aid] = res
	}
	return out, nil
}
func budgetCheckQ(q BudgetQuery, tenant, account, kind string, now int64) error {
	if kind != GrantShare {
		return nil
	}
	_, _, err := budgetGate(q, tenant, account, now, false)
	return err
}

// A fault grace is only for heartbeats of previously activated sessions. It
// cannot authorize a new delivery, replacement, activation or reconnect.
func budgetGate(q BudgetQuery, tenant, account string, now int64, heartbeat bool) (bool, int64, error) {
	rows, err := q.Query(`SELECT b.scope,b.cap,b.spent,b.checked_at,b.end_at,b.uncertain,b.frozen,
       b.scope='pool' AND NOT EXISTS(SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
          WHERE tp.tenant_id=b.tenant_id AND pa.account_id=?2 AND tp.pool_id=b.target_id AND (tp.expires_at=0 OR tp.expires_at>?3))
       FROM budget_rules b JOIN tenants t ON t.id=b.tenant_id WHERE b.tenant_id=?1 AND b.state='enforce'
       AND ((b.scope='account' AND b.target_id=?2) OR
       (b.scope='pool' AND (t.access_mode='pool_managed' OR EXISTS(SELECT 1 FROM pool_accounts pa WHERE pa.account_id=?2 AND pa.pool_id=b.target_id))))
       ORDER BY b.scope DESC`, tenant, account, now)
	if err != nil {
		return false, 0, err
	}
	defer rows.Close()
	var applies bool
	var deadline int64
	for rows.Next() {
		applies = true
		var scope string
		var cap, used, at, end int64
		var unknown, frozen, outside bool
		if err = rows.Scan(&scope, &cap, &used, &at, &end, &unknown, &frozen, &outside); err != nil {
			return true, 0, err
		}
		if outside {
			return true, 0, fmt.Errorf("%w: 账号不属于当前有效的计量池", ErrForbidden)
		}
		if frozen || unknown || at == 0 || now < at || end > 0 && now >= end {
			return true, 0, ErrBudgetData
		}
		if used >= cap {
			if scope == "pool" {
				return true, 0, ErrPoolBudget
			}
			return true, 0, ErrAccountBudget
		}
		if now >= at+budgetFresh && (!heartbeat || now >= at+budgetFresh+budgetGrace) {
			return true, 0, ErrBudgetData
		}
		deadline = earlier(deadline, at+budgetFresh+budgetGrace)
	}
	return applies, deadline, rows.Err()
}

func earlier(a, b int64) int64 {
	if a == 0 || b != 0 && b < a {
		return b
	}
	return a
}

func (s *Store) BudgetCapability(device string, capable bool) error {
	_, err := s.db.Exec(`INSERT INTO budget_devices(device_id,capable) VALUES(?,?)
       ON CONFLICT(device_id) DO UPDATE SET capable=excluded.capable WHERE capable<>excluded.capable`, device, capable)
	return err
}

func (s *Store) BudgetDeviceReport(device, state string) error {
	now := s.Now().Unix()
	// A delayed report for a closed grant cannot certify another startup
	// or hide a failed one from the administrator.
	_, err := s.db.Exec(`INSERT INTO budget_devices(device_id,reported_at,health,healthy_at)
       VALUES(?1,?2,?3,CASE WHEN ?3='active' AND EXISTS (
         SELECT 1 FROM grants WHERE device_id=?1 AND kind='share' AND rental=0 AND status='active'
           AND last_push_at>0 AND (ends_at=0 OR ends_at>?2)) THEN ?2 ELSE 0 END)
       ON CONFLICT(device_id) DO UPDATE SET
         reported_at=CASE WHEN ?3 IN ('partial','degraded') AND health IN ('partial','degraded')
                          THEN reported_at ELSE ?2 END,health=?3,
         healthy_at=CASE WHEN excluded.healthy_at>0 THEN excluded.healthy_at ELSE healthy_at END`, device, now, state)
	return err
}

// UsageIncompleteSince tells since when each computer has been reporting that
// its usage is incomplete, in unix seconds. It has no others.
func (s *Store) UsageIncompleteSince() (map[string]int64, error) {
	rows, err := s.db.Query("SELECT device_id,reported_at FROM budget_devices WHERE health IN ('partial','degraded')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	since := map[string]int64{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		since[id] = at
	}
	return since, rows.Err()
}

type BudgetStartupFailure struct {
	TenantID string `json:"tenantId"`
	DeviceID string `json:"deviceId"`
	Name     string `json:"name"`
	FirstAt  int64  `json:"firstAt"`
}

// A collector without an active grant cannot produce an active report.
// Let an administrator approve one more start only after the unverified
// grant is gone. Reconnecting never grants a fresh three-minute interval.
const failedBudgetStartup = ` FROM budget_devices b JOIN devices d ON d.id=b.device_id
	WHERE d.status='active' AND b.first_at>0 AND b.first_at+180<=?1 AND (b.healthy_at<b.first_at OR b.healthy_at+420<=?1)
	AND NOT EXISTS (SELECT 1 FROM grants g WHERE g.device_id=d.id AND g.kind='share' AND g.rental=0
		AND g.status='active' AND g.last_push_at>0)`

func (s *Store) FailedBudgetStarts(tenant string) ([]BudgetStartupFailure, error) {
	rows, err := s.db.Query("SELECT d.tenant_id,d.id,d.name,b.first_at"+failedBudgetStartup+
		" AND (?2='' OR d.tenant_id=?2) ORDER BY b.first_at,d.id", s.Now().Unix(), tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []BudgetStartupFailure
	for rows.Next() {
		var f BudgetStartupFailure
		if err := rows.Scan(&f.TenantID, &f.DeviceID, &f.Name, &f.FirstAt); err != nil {
			return nil, err
		}
		list = append(list, f)
	}
	return list, rows.Err()
}

func (s *Store) RetryBudgetStartup(device string, firstAt int64, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var tenant string
	err = tx.QueryRow("SELECT d.tenant_id"+failedBudgetStartup+" AND d.id=?2 AND b.first_at=?3", now, device, firstAt).Scan(&tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 设备状态已变化，请刷新后核对", ErrConflict)
	}
	if err != nil {
		return err
	}
	if err = requireOne(tx.Exec("UPDATE budget_devices SET first_at=0,healthy_at=0 WHERE device_id=? AND first_at=?", device, firstAt)); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "允许设备重试额度采集", "budget", device, fmt.Sprintf("首次采集时间 %d", firstAt), now); err != nil {
		return err
	}
	return tx.Commit()
}

func budgetDeviceGate(q BudgetQuery, device string, now int64) (int64, error) {
	var capable bool
	var started, healthy, reported int64
	var health string
	err := q.QueryRow("SELECT capable,first_at,healthy_at,reported_at,health FROM budget_devices WHERE device_id=?", device).Scan(&capable, &started, &healthy, &reported, &health)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrBudgetDevice
	}
	if err != nil {
		return 0, err
	}
	if !capable || (health == "unsupported" || health == "paused_by_server") && now-reported < 420 {
		return 0, ErrBudgetDevice
	}
	if started == 0 {
		return now + 180, nil
	}
	// Healthy reports are normally five minutes apart. For a degraded
	// collector measure the two-minute grace from the first failure, never
	// from the preceding good report or a later retry. The original absolute
	// deadline still bounds a device that stops reporting altogether.
	until := max(started+180, healthy+420)
	if reported > 0 && (health == "partial" || health == "degraded") && healthy >= started {
		until = min(until, max(started+180, reported+120))
	}
	if now >= until {
		return 0, ErrBudgetDevice
	}
	return until, nil
}

func grantBudgetGate(q BudgetQuery, gid, device string, now int64, heartbeat bool) (bool, int64, error) {
	var tenant, account, kind string
	var pinned sql.NullString
	var pushed int64
	var rental bool
	err := q.QueryRow(`SELECT g.tenant_id,g.account_id,g.kind,g.rental,g.last_push_at,(SELECT pool_id FROM budget_coverage WHERE grant_id=g.id ORDER BY id DESC LIMIT 1)
		FROM grants g WHERE g.id=? AND g.device_id=?`, gid, device).Scan(&tenant, &account, &kind, &rental, &pushed, &pinned)
	if err != nil || kind != GrantShare || rental || IsExclusiveID(account) {
		return false, 0, err
	}
	applies, deadline, err := budgetGate(q, tenant, account, now, heartbeat)
	if err != nil {
		return applies, 0, err
	}
	if pinned.Valid || pushed > 0 {
		var moved bool
		err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM budget_rules b WHERE b.tenant_id=?1 AND b.state='enforce' AND b.scope='pool'
			AND (b.target_id=?2) <> EXISTS(SELECT 1 FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
				WHERE tp.tenant_id=?1 AND tp.pool_id=b.target_id AND pa.account_id=?3 AND (tp.expires_at=0 OR tp.expires_at>?4)))`,
			tenant, pinned.String, account, now).Scan(&moved)
		if err != nil {
			return true, 0, err
		}
		if moved {
			return true, 0, ErrForbidden
		}
	}
	if !applies {
		return false, 0, nil
	}
	d, err := budgetDeviceGate(q, device, now)
	return true, earlier(d, deadline), err
}

// A queued renewal must pass the current check immediately before write. It
// deliberately does not record presence or extend the grant.
func (s *Store) BudgetConfirmation(device, gid string, seq int64, heartbeat bool) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var current bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants g JOIN devices d ON g.device_id=d.id WHERE g.id=? AND d.id=? AND d.device_seq=?
       AND g.status='active' AND d.status='active' AND d.dispatch_enabled=1 AND d.excluded_account_id<>g.account_id AND `+grantLiveSQL+`)`, gid, device, seq, now, now).Scan(&current)
	if err != nil {
		return 0, err
	}
	if !current {
		return 0, ErrConflict
	}
	_, end, err := grantBudgetGate(tx, gid, device, now, heartbeat)
	return end, err
}

func (s *Store) CanResumeBudget(tenant, device, id string) bool {
	// The period may end while this check waits for the database.
	tx, err := s.db.Begin()
	if err != nil {
		return false
	}
	defer tx.Rollback()
	var ok bool
	now := s.Now().Unix()
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM budget_rules b JOIN tenants t ON t.id=b.tenant_id
      JOIN tenant_pools tp ON tp.tenant_id=t.id AND tp.pool_id=b.target_id
      JOIN budget_resumes r ON r.rule_id=b.id AND r.start_ms=b.start_ms
      JOIN devices d ON d.id=r.device_id AND d.tenant_id=t.id AND d.status='active' AND d.dispatch_enabled=1
      JOIN pool_accounts pa ON pa.pool_id=tp.pool_id AND pa.account_id=t.current_account_id
      JOIN accounts a ON a.id=pa.account_id AND a.dispatch_mode='share'
      WHERE d.id=?5 AND b.id=?1 AND b.tenant_id=?2 AND b.scope='pool' AND b.state='enforce' AND t.access_mode='pool_managed' AND t.status='active'
      AND (tp.expires_at=0 OR tp.expires_at>?3) AND b.cap>b.spent AND b.uncertain=0 AND b.frozen=0 AND b.checked_at+?4>?3 AND (b.end_at=0 OR b.end_at>?3))`, id, tenant, now, budgetFresh, device).Scan(&ok)
	return err == nil && ok
}
