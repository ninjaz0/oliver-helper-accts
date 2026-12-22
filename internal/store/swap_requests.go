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

// ErrSwapDailyLimit signals that a tenant exhausted its 24h automatic swap cap.
var ErrSwapDailyLimit = errors.New("已达每日自动换号上限")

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

var ErrCurrentChanged = fmt.Errorf("%w: 当前账号已变更，请重试", ErrConflict)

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
	if in.Status == SwapPending {
		var stale bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM account_deletions WHERE account_id IN (?1,?2))
		 OR EXISTS(SELECT 1 FROM tenants WHERE id=?3 AND access_mode='pool_managed' AND current_account_id<>?1)`,
			in.OldAccountID, in.NewAccountID, in.TenantID).Scan(&stale); err != nil {
			return in, err
		}
		if stale {
			return in, ErrCurrentChanged
		}
	}
	if _, err := tx.Exec(`INSERT INTO swap_requests(id, tenant_id, device_id, old_account_id, new_account_id, reason, trigger_source,
		probe_level, probe_health_status, probe_health_code, probe_detail, status, resolution_note, reviewed_by, created_at, resolved_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		in.ID, in.TenantID, in.DeviceID, in.OldAccountID, in.NewAccountID, in.Reason, in.TriggerSource,
		in.ProbeLevel, in.ProbeHealthStatus, in.ProbeHealthCode, in.ProbeDetail, in.Status, in.ResolutionNote, in.ReviewedBy,
		in.CreatedAt, in.ResolvedAt); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return in, fmt.Errorf("%w: 已有待审批的换号申请", ErrConflict)
		}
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
	_, auditDetail := tenantHealthText(in.ProbeHealthStatus)
	if err := s.recordAuditTx(tx, in.TenantID, actor, action, "swap_request", in.ID, auditDetail, now); err != nil {
		return in, err
	}
	return in, tx.Commit()
}

// validateManagedTargetTx ensures target is dispatchable and belongs to an unexpired pool of tenantID.
func validateManagedTargetTx(tx *sql.Tx, tenantID, target string, now int64) (label, email string, err error) {
	var mode, owner, dispatch, health string
	var rateReset int64
	err = tx.QueryRow(`SELECT label, email, mode, refresh_owner, dispatch_mode, health_status, rate_limit_reset_at FROM accounts WHERE deleted_at=0 AND exclusive_id IS NULL AND id=?`, target).
		Scan(&label, &email, &mode, &owner, &dispatch, &health, &rateReset)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("%w: 目标账号不存在", ErrNotFound)
	}
	if err != nil {
		return "", "", err
	}
	if owner != RefreshOwnerServer || (mode != ModeIdle && mode != ModeShared) || (dispatch == GrantLease && mode != ModeIdle) {
		return "", "", fmt.Errorf("%w: 目标账号当前不可分配", ErrConflict)
	}
	if health == HealthBanned || health == HealthAuthInvalid || health == HealthDowngraded ||
		(health == HealthRateLimited && (rateReset == 0 || rateReset > now)) {
		return "", "", fmt.Errorf("%w: 目标账号当前处于异常状态，不可分配", ErrConflict)
	}
	if dispatch == GrantLease {
		var busy bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants WHERE account_id=? AND status IN ('active','standby','returning'))
			OR EXISTS(SELECT 1 FROM tenants t2 WHERE t2.id<>? AND t2.status='active'
			  AND ((t2.access_mode='pool_managed' AND t2.current_account_id=?) OR (t2.access_mode='single' AND t2.single_account_id=?)))`,
			target, tenantID, target, target).Scan(&busy); err != nil {
			return "", "", err
		}
		if busy {
			return "", "", fmt.Errorf("%w: 目标独占账号已分配给其他租户或设备", ErrConflict)
		}
	}
	covered, _, err := effectivePoolExpiryTx(tx, tenantID, target, now)
	if err != nil {
		return "", "", err
	}
	if !covered {
		return "", "", fmt.Errorf("%w: 目标账号不在本租户的有效号池中或号池已过期", ErrForbidden)
	}
	// Manual, approved and automatic swaps all honor an enforced pool budget.
	if err := budgetAssignmentQ(tx, tenantID, target, now); err != nil {
		return "", "", err
	}
	return label, email, nil
}

// CommitAutoSwapTx atomically checks daily limit, validates/picks a healthy target in the
// tenant's unexpired pools, switches current_account_id, and records an auto_approved swap.
func (s *Store) CommitAutoSwapTx(in SwapRequest, expectedOld, target string, dailyLimit int) (SwapRequest, string, error) {
	now := s.now().Unix()
	in.ID = NewID("swp")
	in.CreatedAt = now
	in.ResolvedAt = now
	in.Status = SwapAutoApproved
	switch in.TriggerSource {
	case SwapSourcePortal, SwapSourceClient, SwapSourceSilent:
	default:
		return in, "", fmt.Errorf("%w: 无效的换号来源", ErrInvalid)
	}
	in.Reason = cleanSwapText(in.Reason, 200)
	in.ProbeDetail = s.sanitizeText(cleanSwapText(in.ProbeDetail, 240))
	in.ResolutionNote = cleanSwapText(in.ResolutionNote, 200)

	tx, err := s.db.Begin()
	if err != nil {
		return in, "", err
	}
	defer tx.Rollback()

	t, err := scanTenantAccess(tx.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants WHERE id=?`, in.TenantID))
	if err != nil {
		return in, "", err
	}
	if !t.Active(now) || t.AccessMode != AccessPoolManaged {
		return in, "", fmt.Errorf("%w: 租户状态或使用模式不允许自动换号", ErrForbidden)
	}
	if t.CurrentAccountID != expectedOld {
		return in, "", ErrCurrentChanged
	}
	var hasPending bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM swap_requests WHERE tenant_id=? AND status='pending')`, in.TenantID).Scan(&hasPending); err != nil {
		return in, "", err
	}
	if hasPending {
		return in, "", fmt.Errorf("%w: 已有待审批的换号申请", ErrConflict)
	}
	if dailyLimit > 0 {
		var autoCount int
		if err := tx.QueryRow(`SELECT count(*) FROM swap_requests WHERE tenant_id=? AND status='auto_approved' AND reviewed_by<>? AND created_at>?`,
			in.TenantID, budgetSwapActor, now-86400).Scan(&autoCount); err != nil {
			return in, "", err
		}
		if autoCount >= dailyLimit {
			return in, "", ErrSwapDailyLimit
		}
	}
	target = strings.TrimSpace(target)
	if target == "" {
		target, err = pickManagedAccountQ(tx, in.TenantID, now, expectedOld)
		if err != nil {
			return in, "", err
		}
	}
	label, email, err := validateManagedTargetTx(tx, in.TenantID, target, now)
	if err != nil {
		return in, "", err
	}
	res, err := tx.Exec(`UPDATE tenants SET current_account_id=? WHERE id=? AND access_mode='pool_managed' AND current_account_id=?`,
		target, in.TenantID, expectedOld)
	if err != nil {
		return in, "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return in, "", ErrCurrentChanged
	}
	in.NewAccountID = target
	if _, err := tx.Exec(`INSERT INTO swap_requests(id, tenant_id, device_id, old_account_id, new_account_id, reason, trigger_source,
		probe_level, probe_health_status, probe_health_code, probe_detail, status, resolution_note, reviewed_by, created_at, resolved_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		in.ID, in.TenantID, in.DeviceID, in.OldAccountID, in.NewAccountID, in.Reason, in.TriggerSource,
		in.ProbeLevel, in.ProbeHealthStatus, in.ProbeHealthCode, in.ProbeDetail, in.Status, in.ResolutionNote, in.ReviewedBy,
		in.CreatedAt, in.ResolvedAt); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return in, "", fmt.Errorf("%w: 已有待审批的换号申请", ErrConflict)
		}
		return in, "", err
	}
	actor := in.ReviewedBy
	if actor == "" {
		actor = "system:auto"
	}
	if err := s.recordAuditTx(tx, in.TenantID, actor, "托管号池切换当前账号", "tenant", in.TenantID, label, now); err != nil {
		return in, "", err
	}
	_, auditDetail := tenantHealthText(in.ProbeHealthStatus)
	if err := s.recordAuditTx(tx, in.TenantID, actor, "自动换号", "swap_request", in.ID, auditDetail, now); err != nil {
		return in, "", err
	}
	// The new account name goes back to the tenant, so it is the email, not the admin label.
	return in, TenantAccountName(email), tx.Commit()
}

// CommitApprovedSwapTx atomically validates the pending swap request, picks or validates
// target in the tenant's unexpired pools, updates current_account_id, and marks the request approved.
func (s *Store) CommitApprovedSwapTx(requestID, target, note, reviewer string) (SwapRequest, string, error) {
	now := s.now().Unix()
	note = strings.TrimSpace(note)
	if len([]rune(note)) > 200 {
		return SwapRequest{}, "", fmt.Errorf("%w: 审批说明最多 200 字", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return SwapRequest{}, "", err
	}
	defer tx.Rollback()

	r, t, err := approvableSwapTx(tx, requestID, now)
	if err != nil {
		return SwapRequest{}, "", err
	}
	current := t.CurrentAccountID
	if current != r.OldAccountID {
		return SwapRequest{}, "", ErrCurrentChanged
	}
	target = strings.TrimSpace(target)
	if target == "" {
		exclude := []string{r.OldAccountID}
		target, err = pickManagedAccountQ(tx, r.TenantID, now, exclude...)
		if err != nil {
			return SwapRequest{}, "", err
		}
	} else if target == current {
		return SwapRequest{}, "", fmt.Errorf("%w: 目标账号与当前账号相同", ErrInvalid)
	}
	label, _, err := validateManagedTargetTx(tx, r.TenantID, target, now)
	if err != nil {
		return SwapRequest{}, "", err
	}
	res, err := tx.Exec(`UPDATE tenants SET current_account_id=? WHERE id=? AND access_mode='pool_managed' AND current_account_id=?`,
		target, r.TenantID, current)
	if err != nil {
		return SwapRequest{}, "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return SwapRequest{}, "", fmt.Errorf("%w: 当前账号已变更，请重试", ErrConflict)
	}
	upd, err := tx.Exec(`UPDATE swap_requests SET status='approved', new_account_id=?, resolution_note=?, reviewed_by=?, resolved_at=?
		WHERE id=? AND status='pending'`, target, note, reviewer, now, requestID)
	if err != nil {
		return SwapRequest{}, "", err
	}
	if n, _ := upd.RowsAffected(); n != 1 {
		return SwapRequest{}, "", fmt.Errorf("%w: 申请不存在或已处理", ErrConflict)
	}
	if err := s.recordAuditTx(tx, r.TenantID, reviewer, "托管号池切换当前账号", "tenant", r.TenantID, label, now); err != nil {
		return SwapRequest{}, "", err
	}
	if err := s.recordAuditTx(tx, r.TenantID, reviewer, "批准换号", "swap_request", requestID, note, now); err != nil {
		return SwapRequest{}, "", err
	}
	r.Status, r.NewAccountID, r.ResolutionNote, r.ReviewedBy, r.ResolvedAt = SwapApproved, target, note, reviewer, now
	return r, label, tx.Commit()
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
// Budget pool swaps (banned, exhausted, account budget) are not counted.
func (s *Store) CountAutoSwaps(tenantID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM swap_requests WHERE tenant_id=? AND status='auto_approved' AND reviewed_by<>? AND created_at>?`,
		tenantID, budgetSwapActor, s.now().Unix()-86400).Scan(&n)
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
	note = strings.TrimSpace(note)
	if len([]rune(note)) > 200 {
		return fmt.Errorf("%w: 审批说明最多 200 字", ErrInvalid)
	}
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
		status, newAccountID, newAccountID, note, reviewer, now, id).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 申请不存在或已处理", ErrConflict)
	}
	if err != nil {
		return err
	}
	action := map[string]string{SwapApproved: "批准换号", SwapRejected: "驳回换号", SwapFailed: "换号失败"}[status]
	if err := s.recordAuditTx(tx, tenantID, reviewer, action, "swap_request", id, note, now); err != nil {
		return err
	}
	return tx.Commit()
}

// listSwapRequestsTx returns the newest 100 requests, pending first.
func (s *Store) listSwapRequestsTx(tx *sql.Tx, tenantID string) ([]SwapRequestView, int, error) {
	return s.swapPageTx(tx, HistoryFilter{TenantID: tenantID, Limit: 100}, true, tenantID != "")
}

// A page of pending requests starts with the one that has waited longest.
func (s *Store) swapPageTx(tx *sql.Tx, f HistoryFilter, pendingOnlyCount, redact bool) ([]SwapRequestView, int, error) {
	tenantID := f.TenantID
	const filter = ` WHERE (?1='' OR r.tenant_id=?1) AND (?2='' OR r.status=?2)
 AND (?3='' OR instr(lower(r.id||' '||r.reason||' '||r.resolution_note||' '||r.device_id),lower(?3))>0)`
	var total int
	if pendingOnlyCount {
		if err := tx.QueryRow("SELECT count(*) FROM swap_requests WHERE status='pending' AND (?1='' OR tenant_id=?1)", tenantID).Scan(&total); err != nil {
			return nil, 0, err
		}
	} else if err := tx.QueryRow("SELECT count(*) FROM swap_requests r"+filter, tenantID, f.Status, f.Query).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := tx.Query(`SELECT r.id, r.tenant_id, COALESCE(t.name,''), r.device_id, COALESCE(d.name,''),
		r.old_account_id, COALESCE(ao.label,''), COALESCE(ao.email,''), r.new_account_id, COALESCE(an.label,''), COALESCE(an.email,''), r.reason, r.trigger_source, r.probe_level,
		r.probe_health_status, r.probe_health_code, r.probe_detail, r.status, r.resolution_note, r.reviewed_by, r.created_at, r.resolved_at, COALESCE(ao.deleted_at<>0,0),COALESCE(an.deleted_at<>0,0)
		FROM swap_requests r
		LEFT JOIN tenants t ON t.id=r.tenant_id
		LEFT JOIN devices d ON d.id=r.device_id
		LEFT JOIN accounts ao ON ao.id=r.old_account_id
		LEFT JOIN accounts an ON an.id=r.new_account_id
		 `+filter+` ORDER BY CASE r.status WHEN 'pending' THEN 0 ELSE 1 END,
		 CASE WHEN ?2='pending' THEN r.created_at ELSE -r.created_at END,
		 CASE WHEN ?2='pending' THEN r.rowid ELSE -r.rowid END LIMIT ?4 OFFSET ?5`, tenantID, f.Status, f.Query, pageSize(f.Limit), max(f.Offset, 0))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []SwapRequestView{}
	for rows.Next() {
		var v SwapRequestView
		var created, resolved int64
		var oldEmail, newEmail string
		var oldDeleted, newDeleted bool
		if err := rows.Scan(&v.ID, &v.TenantID, &v.TenantName, &v.DeviceID, &v.DeviceName, &v.OldAccountID, &v.OldAccountLabel, &oldEmail,
			&v.NewAccountID, &v.NewAccountLabel, &newEmail, &v.Reason, &v.TriggerSource, &v.ProbeLevel, &v.ProbeHealthStatus, &v.ProbeHealthCode,
			&v.ProbeDetail, &v.Status, &v.ResolutionNote, &v.ReviewedBy, &created, &resolved, &oldDeleted, &newDeleted); err != nil {
			return nil, 0, err
		}
		v.CreatedAt, v.ResolvedAt = FormatTime(created), FormatTime(resolved)
		if redact {
			// Tenants see the outcome only, never internal probe diagnostics.
			v.ProbeHealthStatus, _ = tenantHealthText(v.ProbeHealthStatus)
			v.ProbeHealthCode, v.ProbeLevel, v.ReviewedBy = "", "", ""
			v.ProbeDetail = ""
			if v.OldAccountID != "" {
				v.OldAccountLabel = TenantAccountName(oldEmail)
			}
			if v.NewAccountID != "" {
				v.NewAccountLabel = TenantAccountName(newEmail)
			}
		} else {
			v.ProbeDetail = s.sanitizeText(v.ProbeDetail)
		}
		if oldDeleted {
			v.OldAccountLabel = deletedAccountLabel(tenantID, oldEmail)
		}
		if newDeleted {
			v.NewAccountLabel = deletedAccountLabel(tenantID, newEmail)
		}
		out = append(out, v)
	}
	return out, total, rows.Err()
}

// approvableSwapTx loads a pending request that its tenant may still receive.
func approvableSwapTx(tx *sql.Tx, requestID string, now int64) (r SwapRequest, t TenantAccess, err error) {
	if r, err = scanSwap(tx.QueryRow(`SELECT `+swapCols+` FROM swap_requests WHERE id=?`, requestID)); err != nil {
		return r, t, err
	}
	if r.Status != SwapPending {
		return r, t, fmt.Errorf("%w: 申请不存在或已处理", ErrConflict)
	}
	if t, err = scanTenantAccess(tx.QueryRow(`SELECT `+tenantAccessCols+` FROM tenants WHERE id=?`, r.TenantID)); err != nil {
		return r, t, err
	}
	if !t.Active(now) {
		return r, t, fmt.Errorf("%w: 用户已暂停，恢复后才能批准", ErrForbidden)
	}
	if t.AccessMode != AccessPoolManaged {
		return r, t, fmt.Errorf("%w: 用户已不是托管号池模式", ErrConflict)
	}
	return r, t, nil
}

// SwapTarget says whether approving a request with this account would succeed.
type SwapTarget struct {
	AccountID string `json:"accountId"`
	Label     string `json:"label"`
	Eligible  bool   `json:"eligible"`
	Reason    string `json:"reason,omitempty"`
}

// SwapTargets checks each account in the tenant's unexpired pools with the
// rules that the approval applies, without changing anything.
func (s *Store) SwapTargets(requestID string) ([]SwapTarget, error) {
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, t, err := approvableSwapTx(tx, requestID, now)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT DISTINCT a.id,a.label FROM accounts a JOIN pool_accounts pa ON pa.account_id=a.id
		JOIN tenant_pools tp ON tp.pool_id=pa.pool_id
		WHERE tp.tenant_id=? AND (tp.expires_at=0 OR tp.expires_at>?) AND a.exclusive_id IS NULL AND a.id NOT IN (?,?)
		ORDER BY a.label,a.id`, r.TenantID, now, r.OldAccountID, t.CurrentAccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SwapTarget{}
	for rows.Next() {
		var v SwapTarget
		if err := rows.Scan(&v.AccountID, &v.Label); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		v := &out[i]
		_, _, err := validateManagedTargetTx(tx, r.TenantID, v.AccountID, now)
		switch {
		case err == nil:
			v.Eligible = true
		case errors.Is(err, ErrBudgetNoCandidate):
			if v.Reason, err = quotaDenialQ(tx, v.AccountID, now); err != nil {
				return nil, err
			}
		case errors.Is(err, ErrConflict), errors.Is(err, ErrForbidden), errors.Is(err, ErrNotFound):
			var ok bool
			if _, v.Reason, ok = strings.Cut(err.Error(), ": "); !ok {
				v.Reason = err.Error()
			}
		default:
			return nil, err
		}
	}
	return out, nil
}
