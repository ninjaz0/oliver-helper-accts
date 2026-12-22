package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

// PoolImpact is the loss of existing coverage. It excludes direct, expired
// and already returning grants. A shortened grant is counted only once.
type PoolImpact struct {
	PoolID            string          `json:"poolId"`
	Version           int64           `json:"version"`
	Action            string          `json:"action"`
	TenantID          string          `json:"tenantId,omitempty"`
	RemovedAccountIDs []string        `json:"removedAccountIds"`
	Bindings          []ImpactBinding `json:"bindings"`
	Active            []ImpactGrant   `json:"active"`
	Standby           []ImpactGrant   `json:"standby"`
	Lease             []ImpactGrant   `json:"lease"`
	Shortened         []ImpactGrant   `json:"shortened"`
	EnforceRules      []ImpactRule    `json:"enforceRules"`
	ImpactDigest      string          `json:"impactDigest"`
}
type ImpactBinding struct {
	TenantID  string `json:"tenantId"`
	ExpiresAt int64  `json:"expiresAt"`
}
type ImpactRule struct {
	ID       string `json:"id"`
	TenantID string `json:"tenantId"`
	Version  int64  `json:"version"`
}
type ImpactGrant struct {
	ID        string `json:"id"`
	TenantID  string `json:"tenantId"`
	AccountID string `json:"accountId"`
	DeviceID  string `json:"deviceId"`
	Kind      string `json:"kind"`
	Status    string `json:"status"`
	EndsAt    int64  `json:"endsAt"`
	NewEndsAt int64  `json:"newEndsAt,omitempty"`
}

type PoolConflict struct {
	Code   string     `json:"code"`
	Impact PoolImpact `json:"impact"`
}

func (e *PoolConflict) Error() string {
	if e.Code == "pool_enforced" {
		return "账号池仍有执行中的额度规则，请先处理规则"
	}
	return "账号池或授权影响已变化，请重新确认"
}
func (e *PoolConflict) Unwrap() error { return ErrConflict }

func (s *Store) PreviewPoolDelete(id string) (PoolImpact, error) {
	return s.previewPool(id, "delete", "", nil)
}

// As in UpdatePoolWithSync, nil preserves membership and [] removes all.
func (s *Store) PreviewPoolMembershipChange(id string, members []string) (PoolImpact, error) {
	return s.previewPool(id, "membership", "", members)
}

// Pass every pool that the same edit unbinds. Two pools that cover one account
// each look harmless alone, but losing both ends its grants.
func (s *Store) PreviewTenantPoolUnbind(tenant, id string, others ...string) (PoolImpact, error) {
	if tenant == "" {
		return PoolImpact{}, ErrInvalid
	}
	return s.previewPool(id, "unbind", tenant, nil, others...)
}

func (s *Store) previewPool(id, action, tenant string, members []string, others ...string) (PoolImpact, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return PoolImpact{}, err
	}
	defer tx.Rollback()
	return poolImpactTx(tx, id, action, tenant, members, s.now().Unix(), others...)
}

func poolImpactTx(tx *sql.Tx, id, action, tenant string, members []string, now int64, others ...string) (PoolImpact, error) {
	p := PoolImpact{
		PoolID: id, Action: action, TenantID: tenant,
		RemovedAccountIDs: []string{}, Bindings: []ImpactBinding{}, EnforceRules: []ImpactRule{},
		Active: []ImpactGrant{}, Standby: []ImpactGrant{}, Lease: []ImpactGrant{}, Shortened: []ImpactGrant{},
	}
	err := tx.QueryRow("SELECT version FROM pools WHERE id=?", id).Scan(&p.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	next := slices.Clone(members)
	slices.Sort(next)
	next = slices.Compact(next)
	rows, err := tx.Query("SELECT account_id FROM pool_accounts WHERE pool_id=? ORDER BY account_id", id)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var account string
		if err := rows.Scan(&account); err != nil {
			return p, err
		}
		if _, kept := slices.BinarySearch(next, account); action != "membership" || members != nil && !kept {
			p.RemovedAccountIDs = append(p.RemovedAccountIDs, account)
		}
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	rows, err = tx.Query(`SELECT tenant_id,expires_at FROM tenant_pools WHERE pool_id=?1 AND (?2='' OR tenant_id=?2) ORDER BY tenant_id`, id, tenant)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var b ImpactBinding
		if err := rows.Scan(&b.TenantID, &b.ExpiresAt); err != nil {
			return p, err
		}
		if action != "membership" || len(p.RemovedAccountIDs) > 0 && (b.ExpiresAt == 0 || b.ExpiresAt > now) {
			p.Bindings = append(p.Bindings, b)
		}
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	if action == "unbind" && len(p.Bindings) == 0 {
		return p, ErrNotFound
	}
	rows, err = tx.Query(`SELECT id,tenant_id,version FROM budget_rules WHERE scope='pool' AND state='enforce' AND target_id=?1 AND (?2='' OR tenant_id=?2) ORDER BY id`, id, tenant)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var rule ImpactRule
		if err := rows.Scan(&rule.ID, &rule.TenantID, &rule.Version); err != nil {
			return p, err
		}
		p.EnforceRules = append(p.EnforceRules, rule)
	}
	if err := rows.Err(); err != nil {
		return p, err
	}

	// Only an unexpired binding can cause a loss. A NULL aggregate means
	// no remaining cover, distinct from a permanent (zero) expiry.
	gone, err := json.Marshal(append([]string{}, others...))
	if err != nil {
		return p, err
	}
	removed, err := json.Marshal(p.RemovedAccountIDs)
	if err != nil {
		return p, err
	}
	rows, err = tx.Query(`SELECT g.id,g.tenant_id,g.account_id,g.device_id,g.kind,g.status,g.ends_at,
 (SELECT CASE WHEN min(tp.expires_at)=0 THEN 0 ELSE max(tp.expires_at) END
  FROM tenant_pools tp JOIN pool_accounts pa ON pa.pool_id=tp.pool_id
  WHERE tp.pool_id<>?1 AND tp.pool_id NOT IN (SELECT value FROM json_each(?5)) AND tp.tenant_id=g.tenant_id AND pa.account_id=g.account_id
  AND (tp.expires_at=0 OR tp.expires_at>?2))
 FROM grants g JOIN tenant_pools old ON old.tenant_id=g.tenant_id AND old.pool_id=?1
 WHERE g.via_pool=1 AND g.status IN ('active','standby') AND (g.ends_at=0 OR g.ends_at>?2)
 AND (old.expires_at=0 OR old.expires_at>?2) AND (?3='' OR g.tenant_id=?3)
 AND g.account_id IN (SELECT value FROM json_each(?4)) ORDER BY g.id`, id, now, tenant, string(removed), string(gone))
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var g ImpactGrant
		var end sql.NullInt64
		if err := rows.Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.EndsAt, &end); err != nil {
			return p, err
		}
		switch {
		case end.Valid:
			if end.Int64 > 0 && (g.EndsAt == 0 || g.EndsAt > end.Int64) {
				g.NewEndsAt = end.Int64
				p.Shortened = append(p.Shortened, g)
			}
		case g.Kind == GrantLease:
			p.Lease = append(p.Lease, g)
		case g.Status == GrantStatusStandby:
			p.Standby = append(p.Standby, g)
		default:
			p.Active = append(p.Active, g)
		}
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	raw, err := json.Marshal(struct {
		Impact PoolImpact
		Next   []string
	}{p, next})
	if err != nil {
		return p, err
	}
	p.ImpactDigest = HashSHA256(string(raw))
	return p, nil
}

func (p PoolImpact) verify(expected *string) error {
	if p.Action == "delete" && len(p.EnforceRules) > 0 {
		return &PoolConflict{"pool_enforced", p}
	}
	if expected != nil && *expected != p.ImpactDigest && (*expected != "" || len(p.Active)+len(p.Standby)+len(p.Lease)+len(p.Shortened) > 0) {
		return &PoolConflict{"pool_impact_changed", p}
	}
	return nil
}

func (s *Store) DeletePoolConfirmed(id, expectedDigest, actor string) ([]string, error) {
	return s.deletePool(id, actor, &expectedDigest)
}

// UpdatePoolConfirmed checks both the version the editor opened and the
// impact the operator saw. Membership edits through account APIs count too.
func (s *Store) UpdatePoolConfirmed(id, name, desc string, members []string, version int64, expectedDigest, actor string) ([]string, error) {
	return s.updatePool(id, name, desc, members, actor, version, &expectedDigest)
}

func (s *Store) UnbindTenantPoolConfirmed(tenant, id, expectedDigest, actor string) ([]string, error) {
	if tenant == "" {
		return nil, ErrInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := s.now().Unix()
	p, err := poolImpactTx(tx, id, "unbind", tenant, nil, now)
	if err != nil {
		return nil, err
	}
	if err = p.verify(&expectedDigest); err != nil {
		return nil, err
	}
	if _, err = tx.Exec("DELETE FROM tenant_pools WHERE tenant_id=? AND pool_id=?", tenant, id); err != nil {
		return nil, err
	}
	if _, err = tx.Exec("DELETE FROM budget_resumes WHERE rule_id IN (SELECT id FROM budget_rules WHERE tenant_id=? AND scope='pool' AND target_id=?)", tenant, id); err != nil {
		return nil, err
	}
	if err = validateBudgetPools(tx, now); err != nil {
		return nil, err
	}
	devices, err := reconcilePoolGrantsTx(tx, tenant, "", now)
	if err != nil {
		return nil, err
	}
	if err = s.recordAuditTx(tx, tenant, actor, "解绑账号池", "pool", id, p.ImpactDigest, now); err != nil {
		return nil, err
	}
	return devices, tx.Commit()
}

// confirmUnbindTx refuses an edit unless its author reviewed every binding it
// removes, including one that somebody else added in the meantime.
func confirmUnbindTx(tx *sql.Tx, tenant, pool, digest string, removed []string, now int64) error {
	p, err := poolImpactTx(tx, pool, "unbind", tenant, nil, now, removed...)
	if err != nil {
		return err
	}
	if p.ImpactDigest != digest {
		return &PoolConflict{Code: "pool_impact_changed", Impact: p}
	}
	return nil
}
