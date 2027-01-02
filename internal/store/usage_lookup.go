package store

import (
	"database/sql"
	"errors"
	"strings"
)

// UsageGrantInfo is the grant metadata needed to authorize usage events.
// Times are unix seconds; EndsAt 0 means permanent and ClosedAt 0 means open.
type UsageGrantInfo struct {
	ID        string
	TenantID  string
	DeviceID  string
	AccountID string
	Kind      string // rentals count as leases: personal budgets leave them out
	Status    string
	StartsAt  int64
	EndsAt    int64
	ClosedAt  int64
}

// LookupGrantsForUsage returns the requested grants that belong to deviceID,
// keyed by grant ID, with a single read so the accts.db connection is
// released immediately. Grants of other devices are never returned.
func (s *Store) LookupGrantsForUsage(deviceID string, grantIDs []string) (map[string]UsageGrantInfo, error) {
	out := make(map[string]UsageGrantInfo)
	ids := uniqueNonEmpty(grantIDs)
	if deviceID == "" || len(ids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(ids)+1)
	args = append(args, deviceID)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := s.db.Query(`SELECT id, tenant_id, account_id, device_id, CASE WHEN rental=1 THEN 'lease' ELSE kind END, status, starts_at, ends_at, closed_at
		FROM grants WHERE device_id = ? AND id IN (`+placeholders(len(ids))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g UsageGrantInfo
		if err := rows.Scan(&g.ID, &g.TenantID, &g.AccountID, &g.DeviceID, &g.Kind, &g.Status, &g.StartsAt, &g.EndsAt, &g.ClosedAt); err != nil {
			return nil, err
		}
		out[g.ID] = g
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// UsageAccountDisplay is the live display data of a platform account.
type UsageAccountDisplay struct {
	ID         string
	Label      string // platform label
	TenantName string // TenantAccountName(email) for tenant views
	PlanType   string
	Deleted    bool
}

// UsageDisplayNames maps IDs that still exist in accts.db to display names.
// Missing IDs belong to deleted entities: tenants and devices are simply
// absent, while accounts are reported with Deleted set.
type UsageDisplayNames struct {
	Tenants  map[string]string
	Accounts map[string]UsageAccountDisplay
	Devices  map[string]string
}

// LookupUsageDisplayNames hydrates display names for usage views at query
// time, so usage.db never stores emails or host names and history of deleted
// entities is kept (each lookup is independent, never an INNER JOIN).
func (s *Store) LookupUsageDisplayNames(tenantIDs, accountIDs, deviceIDs []string) (UsageDisplayNames, error) {
	out := UsageDisplayNames{
		Tenants:  make(map[string]string),
		Accounts: make(map[string]UsageAccountDisplay),
		Devices:  make(map[string]string),
	}
	if err := s.lookupNames(`SELECT id, name FROM tenants WHERE id IN (%s)`, tenantIDs, out.Tenants); err != nil {
		return UsageDisplayNames{}, err
	}
	if err := s.lookupNames(`SELECT id, name FROM devices WHERE id IN (%s)`, deviceIDs, out.Devices); err != nil {
		return UsageDisplayNames{}, err
	}
	ids := uniqueNonEmpty(accountIDs)
	err := forEachChunk(ids, func(chunk []string) error {
		rows, err := s.db.Query(`SELECT a.id,CASE WHEN x.hide_info THEN `+aliasSQL("x.id")+` ELSE '' END, coalesce(x.email,a.label), coalesce(x.email,a.email), coalesce(x.plan_type,a.plan_type),a.deleted_at<>0 FROM accounts a LEFT JOIN exclusive_accounts x ON x.id=a.exclusive_id WHERE a.id IN (`+placeholders(len(chunk))+`)`, stringArgs(chunk)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a UsageAccountDisplay
			var email string
			var alias string
			if err := rows.Scan(&a.ID, &alias, &a.Label, &email, &a.PlanType, &a.Deleted); err != nil {
				return err
			}
			a.TenantName = TenantAccountName(email)
			if alias != "" {
				a.TenantName = alias
			}
			if a.Deleted {
				a.Label = ""
				if email != "" {
					a.Label = "已删除 · " + email
				}
				a.TenantName = "已移除的账号"
			}
			out.Accounts[a.ID] = a
		}
		return rows.Err()
	})
	if err != nil {
		return UsageDisplayNames{}, err
	}
	for _, id := range ids {
		if _, ok := out.Accounts[id]; !ok {
			out.Accounts[id] = UsageAccountDisplay{ID: id, Deleted: true}
		}
	}
	return out, nil
}

func (s *Store) lookupNames(query string, ids []string, dst map[string]string) error {
	return forEachChunk(uniqueNonEmpty(ids), func(chunk []string) error {
		rows, err := s.db.Query(strings.Replace(query, "%s", placeholders(len(chunk)), 1), stringArgs(chunk)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				return err
			}
			dst[id] = name
		}
		return rows.Err()
	})
}

// displayLookupChunk bounds the bound parameters of one display-name query.
const displayLookupChunk = 500

// forEachChunk runs fn over successive chunks; an empty input runs nothing.
func forEachChunk(ids []string, fn func([]string) error) error {
	for len(ids) > 0 {
		n := min(len(ids), displayLookupChunk)
		if err := fn(ids[:n]); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// TenantExists reports whether tenantID is a current tenant.
func (s *Store) TenantExists(tenantID string) (bool, error) {
	if tenantID == "" {
		return false, nil
	}
	var id string
	err := s.db.QueryRow(`SELECT id FROM tenants WHERE id = ?`, tenantID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// RecordAudit durably appends one admin audit record in its own short
// transaction, for actions whose data lives outside accts.db (e.g. usage
// erasure in usage.db).
func (s *Store) RecordAudit(tenantID, actor, action, targetType, targetID, detail string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.recordAuditTx(tx, tenantID, actor, action, targetType, targetID, detail, s.now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func uniqueNonEmpty(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func stringArgs(in []string) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}
