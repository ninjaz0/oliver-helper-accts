package store

import (
	"database/sql"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/redact"
)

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
	// Every page with exit addresses that is opened leaves a record. They are
	// listed separately, see EgressViews, or they would hide the rest.
	// Earlier decisions kept only the first 120 characters in the audit log.
	const detail = `CASE WHEN target_type='swap_request' AND action IN ('批准换号','驳回换号') AND length(detail)=120
 THEN COALESCE((SELECT r.resolution_note FROM swap_requests r WHERE r.id=audit_logs.target_id
 AND r.tenant_id=audit_logs.tenant_id AND r.reviewed_by=audit_logs.actor AND r.resolved_at=audit_logs.at
 AND substr(r.resolution_note,1,120)=audit_logs.detail),detail) ELSE detail END`
	const filter = ` FROM audit_logs WHERE (?1='' OR tenant_id=?1) AND (?2='' OR target_type=?2)
 AND action NOT LIKE 'egress.view%' AND (?3='' OR instr(lower(id||' '||tenant_id||' '||actor||' '||action||' '||target_type||' '||target_id||' '||` + detail + `),lower(?3))>0)`
	var total int
	if count {
		if err := tx.QueryRow("SELECT count(*)"+filter, f.TenantID, f.TargetType, f.Query).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	rows, err := tx.Query("SELECT id,tenant_id,actor,action,target_type,target_id,"+detail+",at"+filter+" ORDER BY at DESC,rowid DESC LIMIT ?4 OFFSET ?5", f.TenantID, f.TargetType, f.Query, pageSize(f.Limit), max(0, f.Offset))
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
		if v.TargetType == "announcement" {
			// Keep both 300-character bodies. Diagnostic summaries stop at 240.
			v.Detail = redact.Text(v.Detail)
		} else {
			v.Detail = s.sanitizeText(v.Detail)
		}
		out = append(out, v)
	}
	return out, total, rows.Err()
}

// SwapRequestsPage applies the snapshot's tenant redaction before returning rows.
func (s *Store) SwapRequestsPage(f HistoryFilter) ([]SwapRequestView, int, error) {
	return s.swapPage(f, true)
}

func (s *Store) AdminSwapRequestsPage(f HistoryFilter) ([]SwapRequestView, int, error) {
	return s.swapPage(f, false)
}

func (s *Store) swapPage(f HistoryFilter, redact bool) ([]SwapRequestView, int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	return s.swapPageTx(tx, f, false, redact)
}

// TokenEventsPage is platform-only, with the same exclusions as the dashboard.
func (s *Store) TokenEventsPage(f HistoryFilter) ([]TokenEventView, int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	const filter = ` FROM token_events e JOIN accounts a ON a.id=e.account_id WHERE a.exclusive_id IS NULL`
	var total int
	query := strings.ToLower(f.Query)
	offset, limit := max(0, f.Offset), pageSize(f.Limit)
	sqlLimit, sqlOffset := limit, offset
	if query == "" {
		if err := tx.QueryRow("SELECT count(*)" + filter).Scan(&total); err != nil {
			return nil, 0, err
		}
	} else {
		// Search the redacted projection so even the result count cannot reveal a secret.
		sqlLimit, sqlOffset = -1, 0
	}
	rows, err := tx.Query(`SELECT e.id,e.account_id,a.label,e.generation,e.source,e.kind,e.detail,e.at,a.email`+filter+
		" ORDER BY e.at DESC,e.rowid DESC LIMIT ? OFFSET ?", sqlLimit, sqlOffset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	kinds := map[string]string{
		"login": "登录", "import": "导入", "relogin": "重登", "refresh": "续签", "push": "下发",
		"upload": "回传", "lease_start": "移交", "lease_return": "归还", "wipe": "清除", "revoke": "吊销", "error": "异常",
	}
	items := []TokenEventView{}
	for rows.Next() {
		var email string
		var v TokenEventView
		var at int64
		if err := rows.Scan(&v.ID, &v.AccountID, &v.AccountLabel, &v.Generation, &v.Source, &v.Kind, &v.Detail, &at, &email); err != nil {
			return nil, 0, err
		}
		v.Detail = s.sanitizeText(v.Detail)
		if query != "" {
			fields := []string{v.AccountLabel, email, v.AccountID, v.Kind, kinds[v.Kind], v.Source, v.Detail}
			if !strings.Contains(strings.ToLower(strings.Join(fields, " ")), query) {
				continue
			}
			total++
			if total <= offset || len(items) >= limit {
				continue
			}
		}
		v.At = FormatTime(at)
		items = append(items, v)
	}
	return items, total, rows.Err()
}
