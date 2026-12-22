package store

import "database/sql"

type HistoryFilter struct {
	TenantID      string
	Status        string // swap requests
	TargetType    string // audit logs
	Query         string
	Limit, Offset int
}

func pageSize(n int) int {
	if n <= 0 || n > 200 {
		return 200
	}
	return n
}

// AuditLogsPage is administrator-only. TenantID narrows the administrator's
// search and must never be used to authorize end users.
func (s *Store) AuditLogsPage(f HistoryFilter) ([]AuditLogView, int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	return s.auditLogsTx(tx, f, true)
}

func (s *Store) auditLogsTx(tx *sql.Tx, f HistoryFilter, count bool) ([]AuditLogView, int, error) {
	const filter = ` FROM audit_logs WHERE (?1='' OR tenant_id=?1) AND (?2='' OR target_type=?2)
 AND (?3='' OR instr(lower(id||' '||tenant_id||' '||actor||' '||action||' '||target_type||' '||target_id||' '||detail),lower(?3))>0)`
	var total int
	if count {
		if err := tx.QueryRow("SELECT count(*)"+filter, f.TenantID, f.TargetType, f.Query).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	rows, err := tx.Query("SELECT id,tenant_id,actor,action,target_type,target_id,detail,at"+filter+" ORDER BY at DESC,rowid DESC LIMIT ?4 OFFSET ?5", f.TenantID, f.TargetType, f.Query, pageSize(f.Limit), max(0, f.Offset))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []AuditLogView{}
	for rows.Next() {
		var v AuditLogView
		var at int64
		if err := rows.Scan(&v.ID, &v.TenantID, &v.Actor, &v.Action, &v.TargetType, &v.TargetID, &v.Detail, &at); err != nil {
			return nil, 0, err
		}
		v.At = FormatTime(at)
		v.Detail = s.sanitizeText(v.Detail)
		out = append(out, v)
	}
	return out, total, rows.Err()
}

// SwapRequestsPage applies the snapshot's tenant redaction before returning rows.
func (s *Store) SwapRequestsPage(f HistoryFilter) ([]SwapRequestView, int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	return s.swapPageTx(tx, f, false)
}
