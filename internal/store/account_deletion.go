package store

import (
	"cmp"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"unicode/utf8"
)

var (
	ErrAccountDeleted   = fmt.Errorf("%w: 账号已删除，请刷新列表", ErrNotFound)
	ErrDeletionChanged  = fmt.Errorf("%w: 删除影响已变化，请重新查看并确认", ErrConflict)
	errDeletedReference = fmt.Errorf("%w: 账号已删除，请刷新后重试", ErrConflict)
	errRevokedLogin     = fmt.Errorf("%w: 该登录已提交撤销，请重新授权", ErrConflict)
)

// DeletionImpact is the admin-only, non-secret description saved at deletion.
// Dynamic device evidence and upstream results are refreshed on subsequent reads.
type DeletionImpact struct {
	ID              string `json:"id"`
	Kind            string `json:"kind"`
	Label           string `json:"label"`
	Email           string `json:"email"`
	PlanType        string `json:"planType"`
	Mode            string `json:"mode"`
	RevokeAvailable bool   `json:"revokeAvailable"`
	// Logins counts the computers that signed in to an exclusive card themselves.
	Logins           int              `json:"logins,omitempty"`
	AccessExpiresAt  string           `json:"accessExpiresAt,omitempty"`
	ServiceEndsAt    string           `json:"serviceEndsAt,omitempty"`
	HideInfo         bool             `json:"hideInfo,omitempty"`
	PasswordViewedAt string           `json:"passwordViewedAt,omitempty"`
	OwnerID          string           `json:"ownerId,omitempty"`
	Users            []DeletionUser   `json:"users"`
	Pools            []DeletionPool   `json:"pools"`
	PendingRequests  []string         `json:"pendingRequests"`
	Budgets          []DeletionBudget `json:"budgets"`
	ImpactVersion    string           `json:"impactVersion"`
	// Order is the paid order this card currently serves.
	Order *DeletionOrder `json:"order,omitempty"`
	// MovedTo is set if the card was not deleted but went into a pool. Earlier
	// servers ignore it and show the reason instead.
	MovedTo          *DeletionMove `json:"movedTo,omitempty"`
	ServiceStartedAt string        `json:"serviceStartedAt,omitempty"`
}

type DeletionMove struct {
	AccountID string `json:"accountId"`
	PoolID    string `json:"poolId"`
	PoolName  string `json:"poolName"`
}

type DeletionOrder struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	EndsAt string `json:"endsAt"`
	// RenewalID is the paid renewal that is settled along with the order.
	RenewalID string `json:"renewalId,omitempty"`
}

type DeletionUser struct {
	TenantID   string           `json:"tenantId"`
	Name       string           `json:"name"`
	AccessMode string           `json:"accessMode"`
	Bound      bool             `json:"bound"`
	Devices    []DeletionDevice `json:"devices"`
}

type DeletionDevice struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	GrantID    string `json:"grantId"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Cleanup    string `json:"cleanup"`
	LastSeenAt string `json:"lastSeenAt,omitempty"`
	ReturnedAt string `json:"returnedAt,omitempty"`
}

type DeletionPool struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	NoAvailable bool   `json:"noAvailable"`
}

type DeletionBudget struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
	State   string `json:"state"`
}

type AccountDeletion struct {
	DeletionImpact
	DeletedAt    string `json:"deletedAt,omitempty"`
	Actor        string `json:"actor,omitempty"`
	Reason       string `json:"reason,omitempty"`
	RevokeStatus string `json:"revokeStatus,omitempty"`
	// Replayed suppresses post-commit notifications on duplicate POSTs.
	Replayed bool `json:"-"`
}

type DeletionInput struct {
	ImpactVersion  string `json:"impactVersion"`
	Reason         string `json:"reason"`
	RevokeUpstream *bool  `json:"revokeUpstream"`
	// OrderAction settles the order behind a sold card: reissue, refund or none.
	OrderAction string `json:"orderAction"`
}

// Never include credential material in the impact, audit, or version digest.
type deletionSource struct {
	identity, user, proxy string
	authorization         string
	generation            int64
	sealed                []byte
	hasRefresh            bool
}

func loadDeletionTarget(tx *sql.Tx, id string, now int64) (DeletionImpact, deletionSource, error) {
	p := DeletionImpact{ID: id, Users: []DeletionUser{}, Pools: []DeletionPool{}, PendingRequests: []string{}, Budgets: []DeletionBudget{}}
	var src deletionSource
	var exp int64
	var err error
	if IsExclusiveID(id) {
		p.Kind = UserKindExclusive
		var ends, viewed int64
		err = tx.QueryRow(`SELECT email,hide_info,plan_type,COALESCE(tenant_id,''),ends_at,at_expires_at,
 CASE WHEN ends_at<=? THEN 'expired' WHEN fault<>'' THEN 'fault' WHEN tenant_id IS NOT NULL THEN 'assigned'
 WHEN needs_relogin THEN 'needs_relogin' WHEN generation=0 AND plan_type='' THEN 'pending' ELSE 'unassigned' END,
 COALESCE((SELECT MAX(at) FROM audit_logs WHERE target_type='exclusive' AND target_id=x.id AND action='exclusive.password_view'),0),
 chatgpt_account_id,chatgpt_user_id,generation,enc_tokens,enc_tokens IS NOT NULL,
 COALESCE((SELECT id FROM audit_logs WHERE target_id=x.id AND action='exclusive.login' ORDER BY at DESC,rowid DESC LIMIT 1),''),
 (SELECT count(*) FROM exclusive_logins l WHERE l.card_id=x.id AND l.state='active')
 FROM exclusive_accounts x WHERE id=?`, now, id).Scan(&p.Email, &p.HideInfo, &p.PlanType, &p.OwnerID, &ends, &exp, &p.Mode, &viewed,
			&src.identity, &src.user, &src.generation, &src.sealed, &src.hasRefresh, &src.authorization, &p.Logins)
		p.Label, p.ServiceEndsAt, p.PasswordViewedAt = p.Email, serviceEnd(ends), FormatTime(viewed)
	} else {
		err = tx.QueryRow(`SELECT label,email,plan_type,dispatch_mode,mode,at_expires_at,
 chatgpt_account_id,chatgpt_user_id,generation,proxy_url,enc_tokens,has_refresh_token,
 COALESCE((SELECT id FROM audit_logs WHERE target_id=accounts.id AND action='账号重新登录' ORDER BY at DESC,rowid DESC LIMIT 1),'')
 FROM accounts WHERE id=? AND exclusive_id IS NULL AND deleted_at=0`, id).Scan(&p.Label, &p.Email, &p.PlanType, &p.Kind, &p.Mode, &exp,
			&src.identity, &src.user, &src.generation, &src.proxy, &src.sealed, &src.hasRefresh, &src.authorization)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return p, src, fmt.Errorf("%w: 找不到要删除的账号", ErrNotFound)
	}
	p.AccessExpiresAt = FormatTime(exp)
	p.RevokeAvailable = src.hasRefresh || p.Logins > 0
	return p, src, err
}

func deletionUsers(tx *sql.Tx, p *DeletionImpact) error {
	// Include bindings with no grant and old leases still awaiting cleanup.
	// A standby grant is never evidence of a current login.
	rows, err := tx.Query(`SELECT t.id,t.name,t.access_mode,
 (t.current_account_id=?1 OR t.single_account_id=?1 OR t.id=?2),
 COALESCE(g.id,''),COALESCE(g.kind,''),COALESCE(g.status,''),COALESCE(d.id,''),COALESCE(d.name,''),
 COALESCE(MAX(d.last_seen_at,d.last_client_seen_at),0),COALESCE(d.status,''),
 COALESCE(g.last_push_at>0 OR g.last_ack_generation>0 OR g.return_uploaded_gen>0,0)
 FROM tenants t LEFT JOIN grants g ON t.id=g.tenant_id AND g.account_id=?1 AND
 (g.status IN ('active','standby','returning') OR ((`+closedLeaseSQL+`) AND g.late_returned_at=0))
 LEFT JOIN devices d ON d.id=g.device_id
 WHERE g.id IS NOT NULL OR t.current_account_id=?1 OR t.single_account_id=?1 OR t.id=?2
 ORDER BY t.id,g.device_id,g.id`, p.ID, p.OwnerID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var u DeletionUser
		var d DeletionDevice
		var seen int64
		var state string
		var delivered bool
		if err := rows.Scan(&u.TenantID, &u.Name, &u.AccessMode, &u.Bound, &d.GrantID, &d.Kind, &d.Status, &d.ID, &d.Name, &seen, &state, &delivered); err != nil {
			return err
		}
		if len(p.Users) == 0 || p.Users[len(p.Users)-1].TenantID != u.TenantID {
			u.Devices = []DeletionDevice{}
			p.Users = append(p.Users, u)
		}
		if d.GrantID == "" {
			continue
		}
		d.LastSeenAt = FormatTime(seen)
		switch {
		case state == "revoked":
			d.Cleanup = "revoked"
		case !delivered:
			d.Cleanup = "not_sent"
		case d.Kind == GrantLease:
			d.Cleanup = "awaiting_return"
		default:
			d.Cleanup = "unconfirmed"
		}
		user := &p.Users[len(p.Users)-1]
		user.Devices = append(user.Devices, d)
	}
	return rows.Err()
}

func deletionReferences(tx *sql.Tx, p *DeletionImpact, now int64) error {
	rows, err := tx.Query(`SELECT p.id,p.name,NOT EXISTS(
 SELECT 1 FROM pool_accounts m JOIN accounts a ON a.id=m.account_id
 WHERE m.pool_id=p.id AND a.id<>?1 AND a.deleted_at=0 AND a.refresh_owner='server'
 AND a.mode IN ('idle','shared') AND a.health_status IN ('healthy','probe_error')
 AND (a.at_expires_at=0 OR a.at_expires_at>?2)
 AND (SELECT count(*) FROM grants g WHERE g.account_id=a.id AND g.status IN ('active','standby','returning'))<a.max_shared)
 FROM pool_accounts pa JOIN pools p ON p.id=pa.pool_id WHERE pa.account_id=?1 ORDER BY p.id`, p.ID, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pool DeletionPool
		if err := rows.Scan(&pool.ID, &pool.Name, &pool.NoAvailable); err != nil {
			return err
		}
		p.Pools = append(p.Pools, pool)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(`SELECT id FROM swap_requests WHERE status='pending' AND (old_account_id=? OR new_account_id=?) ORDER BY id`, p.ID, p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		p.PendingRequests = append(p.PendingRequests, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(`SELECT id,version,state FROM budget_rules WHERE scope='account' AND target_id=? ORDER BY id`, p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var b DeletionBudget
		if err := rows.Scan(&b.ID, &b.Version, &b.State); err != nil {
			return err
		}
		p.Budgets = append(p.Budgets, b)
	}
	return rows.Err()
}

func (p DeletionImpact) version(authorization string) (string, error) {
	// Exclude volatile observations. Every collection is ordered by stable ID.
	p.AccessExpiresAt = ""
	p.Users = append([]DeletionUser{}, p.Users...)
	for i, u := range p.Users {
		p.Users[i].Devices = append([]DeletionDevice{}, u.Devices...)
		for j := range u.Devices {
			p.Users[i].Devices[j].LastSeenAt = ""
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	// A fresh admin login needs renewed consent even if it has the same
	// email. Automatic refreshes do not change the authorization event.
	return HashSHA256(authorization + "\x00" + string(raw)), nil
}

type deletionOperation int

const (
	previewDeletion deletionOperation = iota
	confirmDeletion
)

func (s *Store) PreviewAccountDeletion(id string) (AccountDeletion, error) {
	return s.runAccountDeletion(id, "", DeletionInput{}, previewDeletion)
}

func (s *Store) ConfirmAccountDeletion(id, actor string, in DeletionInput) (AccountDeletion, error) {
	if _, err := hex.DecodeString(in.ImpactVersion); len(in.ImpactVersion) != 64 || err != nil {
		return AccountDeletion{}, fmt.Errorf("%w: 请先预览删除影响", ErrInvalid)
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if !utf8.ValidString(in.Reason) || utf8.RuneCountInString(in.Reason) > 200 {
		return AccountDeletion{}, fmt.Errorf("%w: 原因最多 200 个字符", ErrInvalid)
	}
	return s.runAccountDeletion(id, actor, in, confirmDeletion)
}

// Preview executes the same local mutations as confirmation, then rolls back.
// Notifications, hooks and network access are strictly post-commit.
func (s *Store) runAccountDeletion(id, actor string, in DeletionInput, op deletionOperation) (AccountDeletion, error) {
	var result AccountDeletion
	if IsExclusiveID(id) {
		s.exclusiveMu.Lock()
		defer s.exclusiveMu.Unlock()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	prior, err := readDeletion(tx.QueryRow(deletionSelect+" WHERE account_id=?", id))
	if err == nil {
		prior.Replayed = true
		return prior, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	p, src, err := loadDeletionTarget(tx, id, now)
	if err != nil {
		return result, err
	}
	if err = deletionUsers(tx, &p); err != nil {
		return result, err
	}
	if err = deletionReferences(tx, &p, now); err != nil {
		return result, err
	}
	order, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.card_id=? AND (o.status='aftersale' OR o.status='active' AND o.ends_at>?)`, id, now))
	if err == nil {
		p.Order = &DeletionOrder{ID: order.ID, Name: order.Name, Status: order.Status, EndsAt: order.EndsAt}
		next, _, err := queuedRenewalTx(tx, order.ID)
		if err != nil {
			return result, err
		}
		p.Order.RenewalID = next.ID
	} else if !errors.Is(err, ErrNotFound) {
		return result, err
	}
	p.ImpactVersion, err = p.version(src.authorization)
	if err != nil {
		return result, err
	}

	if op == confirmDeletion && p.Order != nil {
		switch in.OrderAction {
		case "reissue":
			err = s.reissueTx(tx, order, "原账号已移除，等待补发", actor, now)
		case "refund":
			_, err = s.refundTx(tx, order, false, "原账号已移除，按剩余时间退款", actor, now)
		case "none":
			_, err = tx.Exec(`UPDATE shop_orders SET status='ended',closed_at=? WHERE id=?`, now, order.ID)
			if err == nil {
				err = orderEventTx(tx, order.ID, OrderEnded, actor, "原账号已移除，服务结束", now)
			}
		default:
			err = fmt.Errorf("%w: 这张卡有未到期的订单，请选择补发、退款或不处理", ErrInvalid)
		}
		if err != nil {
			return result, err
		}
	}

	if p.Order != nil && in.OrderAction != "refund" {
		if _, err = tx.Exec(`UPDATE devices SET resume_card_id=? WHERE tenant_id=? AND exclusive_current_id=?1 AND status='active' AND dispatch_enabled=1 AND excluded_account_id=''`, p.ID, p.OwnerID); err != nil {
			return result, err
		}
	}
	events, err := closeDeletionGrants(tx, p, now)
	if err != nil {
		return result, err
	}
	if err = detachAccount(tx, p, actor, now); err != nil {
		return result, err
	}
	result = AccountDeletion{DeletionImpact: p, Actor: actor, Reason: s.sanitizeText(in.Reason), DeletedAt: FormatTime(now)}
	if err = s.recordDeletion(tx, &result, src, in.RevokeUpstream == nil || *in.RevokeUpstream, now); err != nil {
		return AccountDeletion{}, err
	}
	if err = retireAccount(tx, p, now); err != nil {
		return AccountDeletion{}, err
	}
	if op == previewDeletion {
		return AccountDeletion{DeletionImpact: p}, tx.Rollback()
	}
	if op == confirmDeletion && in.ImpactVersion != p.ImpactVersion {
		return AccountDeletion{}, ErrDeletionChanged
	}
	if err = s.commitTx(tx, events...); err != nil {
		return AccountDeletion{}, err
	}
	s.checkpointDeletion()
	return result, nil
}

func closeDeletionGrants(tx *sql.Tx, p DeletionImpact, now int64) ([]GrantActivityEvent, error) {
	var events []GrantActivityEvent
	for _, u := range p.Users {
		for _, d := range u.Devices {
			if d.Status == GrantStatusRevoked || d.Status == GrantStatusExpired {
				continue
			}
			if err := requireOne(tx.Exec(`UPDATE grants SET status='revoked',return_outcome='account_deleted',closed_at=?
 WHERE id=? AND status IN ('active','standby','returning')`, now, d.GrantID)); err != nil {
				return nil, err
			}
			// An in-flight reconciliation must not issue another login while
			// the old client still believes this grant is active.
			if err := requireOne(tx.Exec(`UPDATE devices SET device_seq=device_seq+1,grant_seq=grant_seq+1,
 dispatch_enabled=CASE WHEN ?<>'standby' THEN 0 ELSE dispatch_enabled END WHERE id=?`, d.Status, d.ID)); err != nil {
				return nil, err
			}
			events = append(events, GrantActivityEvent{GrantID: d.GrantID, AccountID: p.ID, DeviceID: d.ID, TenantID: u.TenantID, Action: GrantActivityRevoked})
		}
	}
	return events, nil
}

func detachAccount(tx *sql.Tx, p DeletionImpact, actor string, now int64) error {
	if _, err := tx.Exec(`UPDATE swap_requests SET status='failed',resolution_note='原账号已移除',reviewed_by=?,resolved_at=?
 WHERE status='pending' AND (old_account_id=? OR new_account_id=?)`, actor, now, p.ID, p.ID); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM pool_accounts WHERE account_id=?1`,
		`UPDATE tenants SET current_account_id=CASE WHEN current_account_id=?1 THEN '' ELSE current_account_id END,
 single_account_id=CASE WHEN single_account_id=?1 THEN '' ELSE single_account_id END WHERE current_account_id=?1 OR single_account_id=?1`,
		`UPDATE budget_rules SET state='off',version=version+1,next_policy='' WHERE scope='account' AND target_id=?1`,
	} {
		if _, err := tx.Exec(q, p.ID); err != nil {
			return err
		}
	}
	if p.Kind == UserKindExclusive {
		// Keep the historic selection, including a personal-login pause. An
		// empty selection is interpreted as consent to choose the first card.
		// A move comes after the end of the service. The computers stay as they
		// are, so that a renewal which waits for stock still reaches them.
		if p.MovedTo == nil {
			if _, err := tx.Exec(`UPDATE devices SET dispatch_enabled=0 WHERE exclusive_current_id=? AND tenant_id=?`, p.ID, p.OwnerID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE accounts SET exclusive_id=NULL WHERE exclusive_id=?`, p.ID); err != nil {
			return err
		}
		if err := mailCameTx(tx, p.ID); err != nil {
			return err
		}
		return requireOne(tx.Exec(`DELETE FROM exclusive_accounts WHERE id=?`, p.ID))
	}
	_, err := tx.Exec(`UPDATE devices SET excluded_account_id='' WHERE excluded_account_id=?`, p.ID)
	return err
}

func retireAccount(tx *sql.Tx, p DeletionImpact, now int64) error {
	res, err := tx.Exec(`UPDATE accounts SET deleted_at=?,label=?,email=?,plan_type=?,mode='needs_relogin',refresh_owner='none',
 generation=generation+1,chatgpt_account_id='',chatgpt_user_id='',org_id='',proxy_url='',enc_tokens=x'',has_refresh_token=0,
 rt_fingerprint='',at_expires_at=0,last_refresh_at=0,last_error='',quota_json='',quota_updated_at=0,health_status='healthy',
 health_code='',health_reason='',health_probe_level='',health_checked_at=0,rate_limit_reset_at=0,consec_403_count=0,
 consec_403_window_at=0,consec_401_count=0,expected_plan_type='',updated_at=? WHERE id=? AND deleted_at=0`,
		now, p.Label, p.Email, p.PlanType, now, p.ID)
	if err != nil {
		return err
	}
	if p.Kind == UserKindExclusive {
		return nil
	} // cards never delivered have no carrier
	return requireOne(res, nil)
}

func (s *Store) recordDeletion(tx *sql.Tx, r *AccountDeletion, src deletionSource, revoke bool, now int64) error {
	impact, err := json.Marshal(r.DeletionImpact)
	if err != nil {
		return err
	}
	r.RevokeStatus = "skipped"
	var refresh []string
	if revoke {
		r.RevokeStatus = "unavailable"
		if src.hasRefresh {
			b, e := s.vault.Decrypt(r.ID, src.sealed)
			if e != nil {
				r.RevokeStatus = "failed" // corrupted credentials must not prevent removal
			} else if b.HasRefreshToken() {
				refresh = append(refresh, strings.TrimSpace(b.RefreshToken))
			}
		}
		own, err := s.loginsToRevokeTx(tx, r.ID)
		if err != nil {
			return err
		}
		if refresh = append(refresh, own...); len(refresh) > 0 && r.RevokeStatus != "failed" {
			r.RevokeStatus = "pending"
		}
	}
	_, err = tx.Exec(`INSERT INTO account_deletions(account_id,deleted_at,actor,reason,impact_json,identity_hash,login_generation,revoke_status)
 VALUES(?,?,?,?,?,?,?,?)`, r.ID, now, r.Actor, r.Reason, string(impact), s.deletionIdentity(src.identity, src.user), src.generation, r.RevokeStatus)
	if err != nil {
		return err
	}
	for _, token := range refresh {
		if err = s.queueRevocationTx(tx, r.ID, token, src.proxy, now); err != nil {
			return err
		}
	}
	// If they are to be revoked, the queue above has them now.
	if err = s.endLoginsTx(tx, `card_id=?`, "账号已删除", false, now, r.ID); err != nil {
		return err
	}
	if r.MovedTo != nil {
		// An entry for administrators, so it names no tenant.
		return s.recordAuditTx(tx, "", r.Actor, "exclusive.move", "exclusive", r.ID, r.Email+" 已转入号池「"+r.MovedTo.PoolName+"」", now)
	}
	detail := cmp.Or(r.Email, r.Label)
	if r.Reason != "" {
		detail += " · " + r.Reason
	}
	return s.recordAuditTx(tx, "", r.Actor, "删除账号", "account", r.ID, detail, now)
}

func (s *Store) checkpointDeletion() {
	// A busy reader may delay truncation. The committed deletion still stands.
	var busy, total, written int
	if err := s.db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &total, &written); err != nil || busy != 0 {
		log.Printf("account deletion: WAL truncation deferred (busy=%d, error=%v)", busy, err)
	}
}
