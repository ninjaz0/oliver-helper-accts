package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Swap request sources and states.
const (
	SwapSourcePortal = "user_portal"
	SwapSourceClient = "user_client"
	SwapSourceSilent = "background_silent"

	SwapPending      = "pending"
	SwapAutoApproved = "auto_approved"
	SwapApproved     = "approved"
	SwapRejected     = "rejected"
	SwapFailed       = "failed"
)

// SwapRequest is the persisted record of one account replacement.
type SwapRequest struct {
	ID                string
	TenantID          string
	DeviceID          string
	OldAccountID      string
	NewAccountID      string
	Reason            string
	TriggerSource     string
	ProbeLevel        string
	ProbeHealthStatus string
	ProbeHealthCode   string
	ProbeDetail       string
	Status            string
	ResolutionNote    string
	ReviewedBy        string
	CreatedAt         int64
	ResolvedAt        int64
}

// SwapRequestView is the dashboard representation of a swap request.
type SwapRequestView struct {
	ID                string `json:"id"`
	TenantID          string `json:"tenantId"`
	TenantName        string `json:"tenantName"`
	DeviceID          string `json:"deviceId"`
	DeviceName        string `json:"deviceName"`
	OldAccountID      string `json:"oldAccountId"`
	OldAccountLabel   string `json:"oldAccountLabel"`
	NewAccountID      string `json:"newAccountId"`
	NewAccountLabel   string `json:"newAccountLabel"`
	Reason            string `json:"reason"`
	TriggerSource     string `json:"triggerSource"`
	ProbeLevel        string `json:"probeLevel"`
	ProbeHealthStatus string `json:"probeHealthStatus"`
	ProbeHealthCode   string `json:"probeHealthCode"`
	ProbeDetail       string `json:"probeDetail"`
	Status            string `json:"status"`
	ResolutionNote    string `json:"resolutionNote"`
	ReviewedBy        string `json:"reviewedBy"`
	CreatedAt         string `json:"createdAt"`
	ResolvedAt        string `json:"resolvedAt"`
}

func cleanSwapText(s string, limit int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit])
	}
	return s
}

// CreateSwapRequest inserts a swap request record.
func (s *Store) CreateSwapRequest(in SwapRequest) (SwapRequest, error) {
	now := s.now().Unix()
	in.ID = NewID("swp")
	in.CreatedAt = now
	if in.Status == "" {
		in.Status = SwapPending
	}
	if in.Status != SwapPending {
		in.ResolvedAt = now
	}
	switch in.TriggerSource {
	case SwapSourcePortal, SwapSourceClient, SwapSourceSilent:
	default:
		return in, fmt.Errorf("%w: 无效的换号来源", ErrInvalid)
	}
	in.Reason = cleanSwapText(in.Reason, 200)
	in.ProbeDetail = s.sanitizeText(cleanSwapText(in.ProbeDetail, 240))
	in.ResolutionNote = cleanSwapText(in.ResolutionNote, 200)
	tx, err := s.db.Begin()
	if err != nil {
		return in, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO swap_requests(id, tenant_id, device_id, old_account_id, new_account_id, reason, trigger_source,
		probe_level, probe_health_status, probe_health_code, probe_detail, status, resolution_note, reviewed_by, created_at, resolved_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		in.ID, in.TenantID, in.DeviceID, in.OldAccountID, in.NewAccountID, in.Reason, in.TriggerSource,
		in.ProbeLevel, in.ProbeHealthStatus, in.ProbeHealthCode, in.ProbeDetail, in.Status, in.ResolutionNote, in.ReviewedBy,
		in.CreatedAt, in.ResolvedAt); err != nil {
		if isForeignKeyErr(err) {
			return in, ErrNotFound
		}
		return in, err
	}
	action := "提交换号申请"
	if in.Status == SwapAutoApproved {
		action = "自动换号"
	}
	actor := in.ReviewedBy
	if actor == "" {
		actor = "tenant:" + in.TenantID
	}
	if err := s.recordAuditTx(tx, in.TenantID, actor, action, "swap_request", in.ID, in.ProbeHealthStatus, now); err != nil {
		return in, err
	}
	return in, tx.Commit()
}

const swapCols = `id, tenant_id, device_id, old_account_id, new_account_id, reason, trigger_source, probe_level,
	probe_health_status, probe_health_code, probe_detail, status, resolution_note, reviewed_by, created_at, resolved_at`

func scanSwap(row interface{ Scan(...any) error }) (SwapRequest, error) {
	var r SwapRequest
	err := row.Scan(&r.ID, &r.TenantID, &r.DeviceID, &r.OldAccountID, &r.NewAccountID, &r.Reason, &r.TriggerSource, &r.ProbeLevel,
		&r.ProbeHealthStatus, &r.ProbeHealthCode, &r.ProbeDetail, &r.Status, &r.ResolutionNote, &r.ReviewedBy, &r.CreatedAt, &r.ResolvedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// GetSwapRequest loads one swap request.
func (s *Store) GetSwapRequest(id string) (SwapRequest, error) {
	return scanSwap(s.db.QueryRow(`SELECT `+swapCols+` FROM swap_requests WHERE id=?`, id))
}

// FindPendingSwapRequest returns the tenant's open request, or nil.
func (s *Store) FindPendingSwapRequest(tenantID string) (*SwapRequest, error) {
	r, err := scanSwap(s.db.QueryRow(`SELECT `+swapCols+` FROM swap_requests WHERE tenant_id=? AND status='pending'
		ORDER BY created_at DESC, rowid DESC LIMIT 1`, tenantID))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// CountAutoSwaps counts automatic swaps of a tenant in the last 24 hours.
func (s *Store) CountAutoSwaps(tenantID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM swap_requests WHERE tenant_id=? AND status='auto_approved' AND created_at>?`,
		tenantID, s.now().Unix()-86400).Scan(&n)
	return n, err
}

// RecentSwapDecision reports whether the silent pass should leave a tenant
// alone: a pending request exists, an administrator rejected replacing this
// account within 24h, or a silent attempt for it was recorded within 1h.
func (s *Store) RecentSwapDecision(tenantID, oldAccountID string) (bool, error) {
	now := s.now().Unix()
	var busy bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM swap_requests WHERE tenant_id=? AND (
		status='pending'
		OR (old_account_id=? AND status='rejected' AND resolved_at>?)
		OR (old_account_id=? AND trigger_source='background_silent' AND created_at>?)))`,
		tenantID, oldAccountID, now-86400, oldAccountID, now-3600).Scan(&busy)
	return busy, err
}

// ResolveSwapRequest closes a pending request (approve/reject/fail).
func (s *Store) ResolveSwapRequest(id, status, newAccountID, note, reviewer string) error {
	if status != SwapApproved && status != SwapRejected && status != SwapFailed {
		return fmt.Errorf("%w: 无效的审批结果", ErrInvalid)
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var tenantID string
	err = tx.QueryRow(`UPDATE swap_requests SET status=?, new_account_id=CASE WHEN ?<>'' THEN ? ELSE new_account_id END,
		resolution_note=?, reviewed_by=?, resolved_at=? WHERE id=? AND status='pending' RETURNING tenant_id`,
		status, newAccountID, newAccountID, cleanSwapText(note, 200), reviewer, now, id).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 申请不存在或已处理", ErrConflict)
	}
	if err != nil {
		return err
	}
	action := map[string]string{SwapApproved: "批准换号", SwapRejected: "驳回换号", SwapFailed: "换号失败"}[status]
	if err := s.recordAuditTx(tx, tenantID, reviewer, action, "swap_request", id, cleanSwapText(note, 120), now); err != nil {
		return err
	}
	return tx.Commit()
}

// listSwapRequestsTx returns the newest 100 requests, pending first.
func (s *Store) listSwapRequestsTx(tx *sql.Tx, tenantID string) ([]SwapRequestView, int, error) {
	rows, err := tx.Query(`SELECT r.id, r.tenant_id, COALESCE(t.name,''), r.device_id, COALESCE(d.name,''),
		r.old_account_id, COALESCE(ao.label,''), r.new_account_id, COALESCE(an.label,''), r.reason, r.trigger_source, r.probe_level,
		r.probe_health_status, r.probe_health_code, r.probe_detail, r.status, r.resolution_note, r.reviewed_by, r.created_at, r.resolved_at
		FROM swap_requests r
		LEFT JOIN tenants t ON t.id=r.tenant_id
		LEFT JOIN devices d ON d.id=r.device_id
		LEFT JOIN accounts ao ON ao.id=r.old_account_id
		LEFT JOIN accounts an ON an.id=r.new_account_id
		WHERE (?='' OR r.tenant_id=?)
		ORDER BY CASE r.status WHEN 'pending' THEN 0 ELSE 1 END, r.created_at DESC, r.rowid DESC LIMIT 100`, tenantID, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []SwapRequestView{}
	pending := 0
	for rows.Next() {
		var v SwapRequestView
		var created, resolved int64
		if err := rows.Scan(&v.ID, &v.TenantID, &v.TenantName, &v.DeviceID, &v.DeviceName, &v.OldAccountID, &v.OldAccountLabel,
			&v.NewAccountID, &v.NewAccountLabel, &v.Reason, &v.TriggerSource, &v.ProbeLevel, &v.ProbeHealthStatus, &v.ProbeHealthCode,
			&v.ProbeDetail, &v.Status, &v.ResolutionNote, &v.ReviewedBy, &created, &resolved); err != nil {
			return nil, 0, err
		}
		v.CreatedAt, v.ResolvedAt = FormatTime(created), FormatTime(resolved)
		if v.Status == SwapPending {
			pending++
		}
		if tenantID != "" {
			// Tenants see the outcome only, never internal probe diagnostics.
			v.ProbeHealthStatus, _ = tenantHealthText(v.ProbeHealthStatus)
			v.ProbeHealthCode, v.ProbeLevel, v.ReviewedBy = "", "", ""
			v.ProbeDetail = ""
		} else {
			v.ProbeDetail = s.sanitizeText(v.ProbeDetail)
		}
		out = append(out, v)
	}
	return out, pending, rows.Err()
}
