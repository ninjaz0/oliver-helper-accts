package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// Resolve the accounting pool once per grant. An ambiguous legacy assignment
// is unattributed until an administrator resolves it, never split by percentage.
func accountingPool(q BudgetQuery, tenant, account string, now int64) (string, error) {
	var id string
	err := q.QueryRow(`SELECT CASE WHEN count(*)=1 THEN max(tp.pool_id) ELSE '' END
        FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
        WHERE tp.tenant_id=? AND pa.account_id=? AND (tp.expires_at=0 OR tp.expires_at>?)`, tenant, account, now).Scan(&id)
	return id, err
}

func openCoverage(tx *sql.Tx, gid string, ms int64) error {
	var tenant, account string
	err := tx.QueryRow(`SELECT tenant_id,account_id FROM grants WHERE id=? AND status='active' AND kind='share' AND rental=0`, gid).Scan(&tenant, &account)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if IsExclusiveID(account) {
		return nil
	}
	pool, err := accountingPool(tx, tenant, account, ms/1000)
	if err != nil {
		return err
	}
	var prior string
	err = tx.QueryRow("SELECT pool_id FROM budget_coverage WHERE grant_id=? ORDER BY id DESC LIMIT 1", gid).Scan(&prior)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && prior != pool {
		// Assigning a previously unmetered grant at activation is safe. Never
		// move an existing metered grant into a different budget.
		var protected bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM budget_rules WHERE tenant_id=? AND scope='pool' AND target_id IN (?,?) AND state<>'off')`, tenant, prior, pool).Scan(&protected); err != nil {
			return err
		}
		if protected {
			return fmt.Errorf("%w: 计量池已变化，请重新发放该账号的授权", ErrConflict)
		}
		pool = prior
	}
	_, err = tx.Exec(`INSERT OR IGNORE INTO budget_coverage(grant_id,tenant_id,device_id,account_id,pool_id,starts_at,ends_at,from_ms)
       SELECT id,tenant_id,device_id,account_id,?,starts_at,ends_at,? FROM grants WHERE id=?`, pool, ms, gid)
	return err
}

func coverExistingBudgetGrants(tx *sql.Tx, b Budget, ms int64) error {
	rows, err := tx.Query(`SELECT id FROM grants g WHERE tenant_id=?1 AND kind='share' AND rental=0 AND status='active' AND last_push_at>0
      AND ((?2='account' AND account_id=?3) OR (?2='pool' AND EXISTS(SELECT 1 FROM pool_accounts WHERE account_id=g.account_id AND pool_id=?3)))`, b.TenantID, b.Scope, b.TargetID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if b.State == "enforce" {
			if _, err = tx.Exec(`UPDATE budget_devices SET first_at=? WHERE first_at=0 AND device_id=(SELECT device_id FROM grants WHERE id=?)`, ms/1000, id); err != nil {
				return err
			}
		}
		if err = openCoverage(tx, id, ms); err != nil {
			return err
		}
	}
	return nil
}

type BudgetCoverage struct {
	UsageGrantInfo
	PoolID string
	Ranges [][2]int64
}

func (s *Store) LookupBudgetCoverage(device string, ids []string) (map[string]BudgetCoverage, error) {
	out := make(map[string]BudgetCoverage)
	if len(ids) == 0 || device == "" {
		return out, nil
	}
	args := []any{device}
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := s.db.Query(`SELECT grant_id,tenant_id,account_id,pool_id,starts_at,ends_at,from_ms,to_ms FROM budget_coverage
       WHERE device_id=? AND grant_id IN (`+placeholders(len(ids))+`) ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, t, a, p string
		var start, end, from, to int64
		if err := rows.Scan(&id, &t, &a, &p, &start, &end, &from, &to); err != nil {
			return nil, err
		}
		c := out[id]
		if c.ID != "" && (c.PoolID != p || c.AccountID != a || c.TenantID != t) {
			return nil, ErrConflict
		}
		c.UsageGrantInfo = UsageGrantInfo{ID: id, DeviceID: device, TenantID: t, Kind: GrantShare, AccountID: a, StartsAt: start, EndsAt: end}
		if to > 0 {
			c.ClosedAt = (to + 999) / 1000
		}
		c.PoolID = p
		c.Ranges = append(c.Ranges, [2]int64{from, to})
		out[id] = c
	}
	return out, rows.Err()
}
