package store

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

type BudgetCleanup struct {
	ID        string `json:"id"`
	GrantID   string `json:"grantId"`
	DeviceSeq int64  `json:"deviceSeq"`
	DeviceID  string `json:"-"`
	AccountID string `json:"-"`
	RuleID    string `json:"-"`
	Reason    string `json:"-"`
}

func (s *Store) BudgetCleanups(device string) ([]BudgetCleanup, error) {
	rows, err := s.db.Query(`SELECT id,grant_id,seq FROM budget_cleanup WHERE device_id=? AND status='pending' ORDER BY created_at LIMIT 100`, device)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []BudgetCleanup{}
	for rows.Next() {
		var c BudgetCleanup
		if err = rows.Scan(&c.ID, &c.GrantID, &c.DeviceSeq); err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

func (s *Store) AckBudgetCleanup(device string, c BudgetCleanup, status string) error {
	if status != "clean" && status != "conflict" || c.ID == "" || c.GrantID == "" || c.DeviceSeq <= 0 {
		return ErrInvalid
	}
	res, err := s.db.Exec(`UPDATE budget_cleanup SET status=?1,confirmed_at=CASE WHEN confirmed_at=0 THEN ?2 ELSE confirmed_at END
       WHERE id=?3 AND grant_id=?4 AND seq=?5 AND device_id=?6 AND status IN ('pending',?1)`, status, s.Now().Unix(), c.ID, c.GrantID, c.DeviceSeq, device)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// On the first pass stop exhausted pools inside the snapshot transaction.
// An exhausted single account gets a chance to rotate before the second pass.
func (s *Store) stopBudgetsTx(tx *sql.Tx, full bool) ([]BudgetCleanup, error) {
	now := s.Now().Unix()
	rows, err := tx.Query(`SELECT g.id,g.device_id,g.tenant_id,g.account_id,g.status,g.last_push_at,
      coalesce((SELECT b.id FROM budget_rules b JOIN tenants t ON t.id=b.tenant_id WHERE b.tenant_id=g.tenant_id AND b.scope='pool' AND b.state='enforce' AND t.access_mode='pool_managed'),''),
      EXISTS(SELECT 1 FROM budget_swap_waits w JOIN budget_rules b ON b.tenant_id=w.tenant_id AND b.target_id=w.pool_id
         WHERE w.tenant_id=g.tenant_id AND b.scope='pool' AND b.state='enforce')
      FROM grants g WHERE NOT EXISTS(SELECT 1 FROM accounts a WHERE a.id=g.account_id AND a.exclusive_id IS NOT NULL) AND g.kind='share' AND g.rental=0 AND g.status IN ('active','standby')
      AND EXISTS(SELECT 1 FROM budget_rules b WHERE b.tenant_id=g.tenant_id AND b.state='enforce')`)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		BudgetCleanup
		tenant, status string
		pushed         int64
		waiting        bool
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.GrantID, &c.DeviceID, &c.tenant, &c.AccountID, &c.status, &c.pushed, &c.RuleID, &c.waiting); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	var pending []BudgetCleanup
	for _, c := range candidates {
		applies, _, check := budgetGate(tx, c.tenant, c.AccountID, now, true)
		if !full && !errors.Is(check, ErrPoolBudget) {
			continue
		}
		if full && check == nil && c.status == GrantStatusActive && c.pushed > 0 {
			applies, _, check = grantBudgetGate(tx, c.GrantID, c.DeviceID, now, true)
		}
		c.Reason = "budget_exhausted"
		switch {
		case errors.Is(check, ErrPoolBudget):
		case c.waiting && c.RuleID != "" && (check == nil || errors.Is(check, ErrAccountBudget)):
			c.Reason = "budget_wait"
		case check == nil:
			continue
		case !errors.Is(check, ErrForbidden):
			return nil, check
		case !applies:
			continue
		case errors.Is(check, ErrBudgetDevice) || errors.Is(check, ErrBudgetData):
			c.Reason = "budget_unavailable"
		}
		if _, err = tx.Exec(`UPDATE grants SET status='revoked',return_outcome='revoked',closed_at=? WHERE id=?`, now, c.GrantID); err != nil {
			return nil, err
		}
		s.queueGrantActivity(tx, GrantActivityEvent{GrantID: c.GrantID, TenantID: c.tenant, DeviceID: c.DeviceID, AccountID: c.AccountID, Action: GrantActivityRevoked})
		if _, err = tx.Exec(`UPDATE accounts SET mode='idle',updated_at=? WHERE id=? AND mode='shared'
          AND NOT EXISTS(SELECT 1 FROM grants WHERE account_id=? AND kind='share' AND status IN ('active','standby'))`, now, c.AccountID, c.AccountID); err != nil {
			return nil, err
		}
		if c.status == GrantStatusActive {
			if err = tx.QueryRow(`UPDATE devices SET device_seq=device_seq+1,grant_seq=grant_seq+1 WHERE id=? RETURNING device_seq`, c.DeviceID).Scan(&c.DeviceSeq); err != nil {
				return nil, err
			}
			if c.pushed > 0 {
				c.ID = NewID("bcl")
				if _, err = tx.Exec(`INSERT INTO budget_cleanup(id,device_id,grant_id,seq,reason,created_at) VALUES (?,?,?,?,?,?)`, c.ID, c.DeviceID, c.GrantID, c.DeviceSeq, c.Reason, now); err != nil {
					return nil, err
				}
				if c.Reason == "budget_wait" {
					if err = requireOne(tx.Exec(`INSERT INTO budget_resumes(device_id,rule_id,cleanup_id,start_ms)
                        SELECT ?,id,?,start_ms FROM budget_rules WHERE id=? AND state='enforce' AND cap>spent AND frozen=0
                        ON CONFLICT(device_id) DO UPDATE SET rule_id=excluded.rule_id,cleanup_id=excluded.cleanup_id,start_ms=excluded.start_ms`,
						c.DeviceID, c.ID, c.RuleID)); err != nil {
						return nil, err
					}
				}
				pending = append(pending, c.BudgetCleanup)
			}
		} else {
			if _, err = tx.Exec("UPDATE devices SET grant_seq=grant_seq+1 WHERE id=?", c.DeviceID); err != nil {
				return nil, err
			}
		}
		if err = s.recordAuditTx(tx, c.tenant, "system:budget", "额度停止派发", "grant", c.GrantID, fmt.Sprintf("%s (%s)", c.Reason, c.status), now); err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec(`DELETE FROM budget_swap_waits WHERE NOT EXISTS(SELECT 1 FROM budget_rules b WHERE b.tenant_id=budget_swap_waits.tenant_id AND b.target_id=budget_swap_waits.pool_id AND b.scope='pool' AND b.state='enforce' AND b.spent<b.cap AND b.frozen=0)`); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(`DELETE FROM budget_resumes WHERE NOT EXISTS (
        SELECT 1 FROM budget_rules b JOIN tenants t ON t.id=b.tenant_id
        JOIN tenant_pools tp ON tp.tenant_id=t.id AND tp.pool_id=b.target_id
        JOIN devices d ON d.tenant_id=t.id AND d.id=budget_resumes.device_id
        WHERE b.id=budget_resumes.rule_id AND d.dispatch_enabled=1 AND d.status='active' AND t.status='active'
        AND t.access_mode='pool_managed' AND (tp.expires_at=0 OR tp.expires_at>?))`, now); err != nil {
		return nil, err
	}
	return pending, nil
}

func (s *Store) StopBudgetGrants() ([]BudgetCleanup, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer s.rollbackTx(tx)
	pending, err := s.stopBudgetsTx(tx, true)
	if err != nil {
		return nil, err
	}
	return pending, s.commitTx(tx)
}

// BudgetDiagnostics reports device counts to administrators, never names or
// credentials. Use the recorded pool for past cleanups, not today's members.
func (s *Store) BudgetDiagnostics(b *Budget) error {
	return s.db.QueryRow(`SELECT
       count(DISTINCT c.device_id) FILTER(WHERE c.status='pending'),
       count(DISTINCT c.device_id) FILTER(WHERE c.status='conflict'),
       (SELECT count(DISTINCT d.id) FROM devices d
          LEFT JOIN budget_devices bd ON bd.device_id=d.id
          JOIN grants g ON g.device_id=d.id AND g.kind='share' AND g.rental=0 AND g.status='active'
          WHERE d.tenant_id=?1 AND d.status='active' AND coalesce(bd.capable,0)=0 AND max(d.last_seen_at,d.last_client_seen_at)>=?4
            AND ((?2='account' AND g.account_id=?3) OR (?2='pool' AND EXISTS(SELECT 1 FROM pool_accounts WHERE pool_id=?3 AND account_id=g.account_id))))
       FROM budget_cleanup c JOIN budget_coverage h ON h.grant_id=c.grant_id AND h.device_id=c.device_id
       WHERE h.tenant_id=?1 AND ((?2='pool' AND h.pool_id=?3) OR (?2='account' AND h.account_id=?3))`,
		b.TenantID, b.Scope, b.TargetID, s.Now().Unix()-180).Scan(&b.PendingCleanup, &b.CleanupConflicts, &b.IncompatibleDevices)
}

func cancelBudgetResumesTx(tx *sql.Tx, tenant string) error {
	_, err := tx.Exec("DELETE FROM budget_resumes WHERE rule_id IN (SELECT id FROM budget_rules WHERE tenant_id=?)", tenant)
	return err
}

// Keep attribution through the late upload window. An outstanding receipt or
// active wait must survive the retention pass, even on a long-offline device.
// This does not prune the separate usage ledger or its lifetime totals.
func (s *Store) PruneBudgetHistory() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	if _, err = tx.Exec(`DELETE FROM budget_cleanup WHERE status<>'pending' AND confirmed_at>0 AND confirmed_at<?
        AND NOT EXISTS(SELECT 1 FROM budget_resumes r WHERE r.device_id=budget_cleanup.device_id AND r.cleanup_id=budget_cleanup.id)`, now-usage.RetentionDays*86400); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM budget_coverage WHERE to_ms>0 AND to_ms<?
        AND NOT EXISTS(SELECT 1 FROM budget_cleanup c WHERE c.grant_id=budget_coverage.grant_id)`, (now-usage.AcceptWindowSeconds)*1000); err != nil {
		return err
	}
	return tx.Commit()
}
