package store

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

type leaseState struct {
	status                                          string
	tenantID, label, deviceName                     string
	accountID, userID, fingerprint                  string
	generation, lastAck, lastPush, uploaded, endsAt int64
}

// These grants are terminal. Older clients still need the return handshake
// before discarding their private copy. Never reopen the lease, change its
// original outcome, or use a credential from a late upload.
const closedLeaseSQL = `g.kind='lease' AND g.status IN ('revoked','expired')
 AND g.return_outcome IN ('account_deleted','lease_lost','revoked')
 AND (g.last_push_at>0 OR g.last_ack_generation>0 OR g.return_uploaded_gen>0)`

func (s *Store) lateCleanup(tx *sql.Tx, grantID, accountID, deviceID string, gen, now int64, confirm bool, reason string) (int64, error) {
	var tenantID string
	var uploaded, returnedAt, final int64
	err := tx.QueryRow(`SELECT g.tenant_id,g.return_uploaded_gen,g.late_returned_at,g.final_generation
 FROM grants g JOIN devices d ON d.id=g.device_id AND d.tenant_id=g.tenant_id
 WHERE g.id=? AND g.account_id=? AND g.device_id=? AND d.status='active' AND `+closedLeaseSQL,
		grantID, accountID, deviceID).Scan(&tenantID, &uploaded, &returnedAt, &final)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, s.rejectLeaseContact(tx, grantID, accountID, deviceID, reason, ErrForbidden)
	}
	if err != nil {
		return 0, err
	}
	if returnedAt != 0 {
		return final, s.commitTx(tx)
	}
	if reason == "stop" {
		// A retry for an old lease must not suspend a different grant.
		var current bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants WHERE device_id=? AND status IN ('active','returning'))`, deviceID).Scan(&current); err != nil {
			return 0, err
		}
		if !current {
			if err := stopTx(tx, deviceID); err != nil {
				return 0, err
			}
		}
	}
	if !confirm {
		gen = max(gen, uploaded)
		if gen != uploaded {
			if err := requireOne(tx.Exec(`UPDATE grants SET return_uploaded_gen=? WHERE id=?`, gen, grantID)); err != nil {
				return 0, err
			}
		}
	} else {
		// The device may have rotated after staging its return. The receipt
		// attests to cleanup, not to any generation being safe to reuse.
		if err := requireOne(tx.Exec(`UPDATE grants SET late_returned_at=?,final_generation=? WHERE id=?`, now, gen, grantID)); err != nil {
			return 0, err
		}
		if err := s.recordAuditTx(tx, tenantID, DeviceOwner(deviceID), "补办租约归还", "grant", grantID, "设备已确认清理", now); err != nil {
			return 0, err
		}
	}
	return gen, s.commitTx(tx)
}

func loadLease(tx *sql.Tx, grantID, accountID, deviceID string) (leaseState, error) {
	var l leaseState
	err := tx.QueryRow(`SELECT g.status,g.tenant_id, a.label, d.name, a.chatgpt_account_id, a.chatgpt_user_id,
		a.rt_fingerprint, a.generation, g.last_ack_generation, g.last_push_at, g.return_uploaded_gen, g.ends_at
		FROM grants g JOIN accounts a ON a.id=g.account_id JOIN devices d ON d.id=g.device_id
		WHERE g.id=? AND g.account_id=? AND g.device_id=? AND g.kind='lease'
		AND g.status IN ('active','returning') AND a.mode='leased' AND a.refresh_owner=?
		AND d.status='active' AND d.tenant_id=g.tenant_id`,
		grantID, accountID, deviceID, DeviceOwner(deviceID)).Scan(
		&l.status, &l.tenantID, &l.label, &l.deviceName, &l.accountID, &l.userID, &l.fingerprint, &l.generation, &l.lastAck, &l.lastPush, &l.uploaded, &l.endsAt)
	if errors.Is(err, sql.ErrNoRows) {
		return l, fmt.Errorf("%w: 租约与账号、设备或当前刷新权不匹配", ErrForbidden)
	}
	return l, err
}

// Compare both JWTs independently: an old ID token must not mask a foreign
// access token. This is an identity consistency check, not signature verification.
// The legacy CompleteLeaseReturn path has no separate decoded identity inputs.
func (l leaseState) checkIdentity(bundle vault.TokenBundle, incomingAccount, incomingUser string) error {
	mismatch := fmt.Errorf("%w: 上传凭据的上游身份与租约不一致", ErrForbidden)
	var account, user string
	decoded := false
	for _, token := range []string{bundle.AccessToken, bundle.IDToken} {
		parts := strings.Split(strings.TrimSpace(token), ".")
		if len(parts) != 3 {
			continue
		}
		payload := strings.TrimRight(parts[1], "=")
		raw, err := base64.RawURLEncoding.DecodeString(payload)
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(payload)
		}
		var claims struct {
			Auth struct {
				Account string `json:"chatgpt_account_id"`
				User    string `json:"chatgpt_user_id"`
				AltUser string `json:"user_id"`
			} `json:"https://api.openai.com/auth"`
		}
		if err != nil || json.Unmarshal(raw, &claims) != nil {
			return mismatch
		}
		decoded = true
		if id := claims.Auth.Account; id != "" {
			if account != "" && account != id {
				return mismatch
			}
			account = id
		}
		id := claims.Auth.User
		if id == "" {
			id = claims.Auth.AltUser
		}
		if id != "" {
			if user != "" && user != id {
				return mismatch
			}
			user = id
		}
	}
	if !decoded {
		account, user = incomingAccount, incomingUser
		if account == "" {
			account = bundle.ChatGPTAccountID
		}
	}
	if (l.accountID != "" && l.accountID != account) || (l.userID != "" && l.userID != user) ||
		(incomingAccount != "" && incomingAccount != account) || (incomingUser != "" && incomingUser != user) ||
		(bundle.ChatGPTAccountID != "" && bundle.ChatGPTAccountID != account) {
		return mismatch
	}
	return nil
}

// AcceptLeaseTokenUpload persists a device rotation without changing ownership.
func (s *Store) AcceptLeaseTokenUpload(grantID, accountID, deviceID string, generation int64, bundle vault.TokenBundle, incomingAccID, incomingUserID string, atExpiresAt int64, reasons ...string) (bool, error) {
	reason, err := returnReason(reasons)
	if err != nil {
		return false, err
	}
	_, changed, err := s.saveLeaseTokens(grantID, accountID, deviceID, generation, bundle, incomingAccID, incomingUserID, atExpiresAt, false, reason)
	return changed, err
}

// StageLeaseReturnUpload saves a final bundle only for an open lease.
// Terminal leases may acknowledge cleanup without submitting credentials.
func (s *Store) StageLeaseReturnUpload(grantID, accountID, deviceID string, generation int64, bundle vault.TokenBundle, incomingAccID, incomingUserID string, atExpiresAt int64, reasons ...string) (int64, error) {
	reason, err := returnReason(reasons)
	if err != nil {
		return 0, err
	}
	final, _, err := s.saveLeaseTokens(grantID, accountID, deviceID, generation, bundle, incomingAccID, incomingUserID, atExpiresAt, true, reason)
	return final, err
}

func (s *Store) saveLeaseTokens(grantID, accountID, deviceID string, generation int64, bundle vault.TokenBundle, incomingAccID, incomingUserID string, atExpiresAt int64, returning bool, reason string) (int64, bool, error) {
	if generation <= 0 {
		return 0, false, fmt.Errorf("%w: 上传的凭据或代际不完整", ErrInvalid)
	}
	tx, now, err := s.beginContact(deviceID)
	if err != nil {
		return 0, false, err
	}
	defer s.rollbackTx(tx)
	l, err := loadLease(tx, grantID, accountID, deviceID)
	if err != nil {
		if returning && errors.Is(err, ErrForbidden) {
			gen, err := s.lateCleanup(tx, grantID, accountID, deviceID, generation, now, false, reason)
			return gen, false, err
		}
		return 0, false, s.rejectLeaseContact(tx, grantID, accountID, deviceID, reason, err)
	}
	if !bundle.HasRefreshToken() || strings.TrimSpace(bundle.AccessToken) == "" {
		return 0, false, fmt.Errorf("%w: 上传的凭据或代际不完整", ErrInvalid)
	}
	if err := l.checkIdentity(bundle, incomingAccID, incomingUserID); err != nil {
		return 0, false, err
	}
	if reason == "stop" {
		if err = stopTx(tx, deviceID); err != nil {
			return 0, false, err
		}
	}
	if err = touchTx(tx, deviceID, now, nil); err != nil {
		return 0, false, err
	}
	bundle.RefreshToken = strings.TrimSpace(bundle.RefreshToken)
	fp := s.rtFingerprint(bundle)
	if generation-l.generation > 1000 {
		return 0, false, fmt.Errorf("%w: 上传代际跳跃过大", ErrConflict)
	}
	if generation < l.generation || (generation == l.generation && !returning) {
		if fp != l.fingerprint {
			return 0, false, fmt.Errorf("%w: 代际过旧或同代凭据不一致", ErrConflict)
		}
		if returning && l.uploaded != l.generation {
			return 0, false, ErrGenerationConflict
		}
		if l.lastAck == 0 {
			if err := requireOne(tx.Exec(`UPDATE grants SET last_ack_generation=? WHERE id=?`, generation, grantID)); err != nil {
				return 0, false, err
			}
		}
		return l.generation, false, s.commitTx(tx)
	}
	if returning && generation == l.generation {
		if fp == l.fingerprint && l.uploaded == generation {
			return generation, false, s.commitTx(tx)
		}
		// A final on-disk rotation can precede the device watcher's increment.
		// Give it a distinct generation so a delayed confirmation cannot match.
		if fp != l.fingerprint {
			if l.uploaded != 0 {
				return 0, false, ErrGenerationConflict
			}
			generation++
		}
	}
	if bundle.ChatGPTAccountID == "" {
		bundle.ChatGPTAccountID = l.accountID
	}
	sealed, err := s.vault.Encrypt(accountID, bundle)
	if err != nil {
		return 0, false, err
	}

	owner := DeviceOwner(deviceID)
	if err := requireOne(tx.Exec(`UPDATE accounts SET enc_tokens=?, rt_fingerprint=?, generation=?, has_refresh_token=1,
		at_expires_at=?, last_refresh_at=?, last_error='', updated_at=?
		WHERE id=? AND mode='leased' AND refresh_owner=? AND generation=?`,
		sealed, fp, generation, atExpiresAt, now, now, accountID, owner, l.generation)); err != nil {
		return 0, false, err
	}
	// A later rt_upload invalidates an earlier staged return.
	var uploaded int64
	if returning {
		uploaded = generation
		if l.status != GrantStatusReturning {
			if err = bumpDevice(tx, deviceID); err != nil {
				return 0, false, err
			}
		}
	}
	if err := requireOne(tx.Exec(`UPDATE grants SET last_ack_generation=MAX(last_ack_generation, ?),
		status=CASE WHEN ?>0 THEN 'returning' ELSE status END, return_uploaded_gen=?
		WHERE id=? AND account_id=? AND device_id=? AND kind='lease' AND status IN ('active','returning')`,
		generation, uploaded, uploaded, grantID, accountID, deviceID)); err != nil {
		return 0, false, err
	}
	kind := "upload"
	if returning {
		kind = "return_upload"
	}
	if err := s.recordTokenEventTx(tx, accountID, generation, owner, kind, fmt.Sprintf("租约凭据已备份 (Gen #%d)", generation), now); err != nil {
		return 0, false, err
	}
	if err := s.commitTx(tx); err != nil {
		return 0, false, err
	}
	return generation, true, nil
}

// ConfirmLeaseReturnWipe commits the ownership transfer only after the device
// confirms cleanup of the very generation staged in phase one.
func (s *Store) ConfirmLeaseReturnWipe(grantID, accountID, deviceID string, generation int64, wiped bool, reasons ...string) error {
	reason, err := returnReason(reasons)
	if err != nil {
		return err
	}
	if !wiped {
		return fmt.Errorf("%w: 设备尚未确认清理本地凭据", ErrConflict)
	}
	return s.finishLeaseReturn(grantID, accountID, deviceID, generation, false, reason)
}

func (s *Store) finishLeaseReturn(grantID, accountID, deviceID string, generation int64, undeliveredOnly bool, reason string) error {
	tx, now, err := s.beginContact(deviceID)
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	l, err := loadLease(tx, grantID, accountID, deviceID)
	if err != nil {
		if !undeliveredOnly && generation > 0 && errors.Is(err, ErrForbidden) {
			_, err := s.lateCleanup(tx, grantID, accountID, deviceID, generation, now, true, reason)
			return err
		}
		return s.rejectLeaseContact(tx, grantID, accountID, deviceID, reason, err)
	}
	if undeliveredOnly && (l.lastAck != 0 || l.lastPush != 0) || !undeliveredOnly && (l.uploaded <= 0 || generation != l.uploaded || l.generation != l.uploaded) {
		return fmt.Errorf("%w: 请先上传并确认最新一代租约凭据", ErrConflict)
	}

	// A return triggered by the end time, a suspended tenant, or a lapsed pool
	// entitlement is an expiry; anything else is a manual revocation.
	var expired bool
	if err := tx.QueryRow(`SELECT (g.ends_at>0 AND g.ends_at<=?) OR t.status<>'active' OR (g.via_pool=1 AND NOT `+poolCoverSQL+`)
		FROM grants g JOIN tenants t ON t.id=g.tenant_id WHERE g.id=?`, now, now, grantID).Scan(&expired); err != nil {
		return err
	}
	status := GrantStatusRevoked
	if expired {
		status = GrantStatusExpired
	}
	if reason == "stop" {
		if err = stopTx(tx, deviceID); err != nil {
			return err
		}
	}
	if err = touchTx(tx, deviceID, now, nil); err != nil {
		return err
	}
	outcome, final := "returned", l.uploaded
	if final == 0 {
		outcome = status
	}
	if err := requireOne(tx.Exec(`UPDATE grants SET status=?,return_outcome=?,final_generation=?,closed_at=? WHERE id=? AND status IN ('active','returning')`, status, outcome, final, now, grantID)); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE devices SET grant_seq = grant_seq + 1, device_seq=device_seq+1,excluded_account_id=? WHERE id=?`, accountID, deviceID); err != nil {
		return err
	}
	owner := DeviceOwner(deviceID)
	if err := requireOne(tx.Exec(`UPDATE accounts SET mode='idle', refresh_owner='server', last_error='', updated_at=?
		WHERE id=? AND refresh_owner=? AND mode='leased' AND generation=?`, now, accountID, owner, l.generation)); err != nil {
		return err
	}
	if err := s.recordTokenEventTx(tx, accountID, l.generation, owner, "lease_return", fmt.Sprintf("%s 已归还刷新权 (Gen #%d)", l.deviceName, l.generation), now); err != nil {
		return err
	}
	if err := s.recordAuditTx(tx, l.tenantID, owner, "完成租约归还", "grant", grantID, fmt.Sprintf("%s · %s", l.label, l.deviceName), now); err != nil {
		return err
	}
	action := status
	if outcome == "returned" {
		action = GrantActivityReturned
	}
	return s.commitTx(tx, GrantActivityEvent{GrantID: grantID, TenantID: l.tenantID, DeviceID: deviceID, AccountID: accountID, Action: action})
}

// CompleteLeaseReturn is the legacy single-request protocol. A nil bundle
// is accepted only for a grant the device never acknowledged.
func (s *Store) CompleteLeaseReturn(grantID, accountID, deviceID string, generation int64, bundle *vault.TokenBundle, atExpiresAt int64, reasons ...string) error {
	reason, err := returnReason(reasons)
	if err != nil {
		return err
	}
	if bundle == nil {
		return s.finishLeaseReturn(grantID, accountID, deviceID, generation, true, reason)
	}
	final, err := s.StageLeaseReturnUpload(grantID, accountID, deviceID, generation, *bundle, "", "", atExpiresAt, reason)
	if err != nil {
		return err
	}
	return s.ConfirmLeaseReturnWipe(grantID, accountID, deviceID, final, true, reason)
}

func returnReason(reasons []string) (string, error) {
	if len(reasons) == 0 || len(reasons) == 1 && (reasons[0] == "" || reasons[0] == "user_return") {
		return "user_return", nil
	}
	if len(reasons) == 1 && reasons[0] == "stop" {
		return "stop", nil
	}
	return "", ErrInvalid
}

type ReturnReceipt struct {
	GrantID         string `json:"grantId"`
	DeviceID        string `json:"deviceId"`
	Status          string `json:"status"`
	FinalGeneration int64  `json:"finalGeneration"`
	ClosedAt        string `json:"closedAt"`
	Late            bool   `json:"-"`
}

// LeaseReturnReceipt never infers a successful handoff from a closed grant.
// In particular, pre-migration history lacks proof of the final generation.
func (s *Store) LeaseReturnReceipt(id, gid string, generation int64) (ReturnReceipt, error) {
	unknown := ReturnReceipt{GrantID: gid, DeviceID: id, Status: "unknown"}
	r := unknown
	var closed int64
	var lateAt int64
	err := s.db.QueryRow(`SELECT CASE WHEN status='returning' THEN status WHEN return_outcome<>'' THEN return_outcome ELSE 'unknown' END,
 CASE WHEN status='returning' THEN return_uploaded_gen ELSE final_generation END,closed_at,late_returned_at,`+closedLeaseSQL+`
 FROM grants g WHERE device_id=? AND id=? AND kind='lease'`, id, gid).Scan(&r.Status, &r.FinalGeneration, &closed, &lateAt, &r.Late)
	if errors.Is(err, sql.ErrNoRows) {
		return unknown, nil
	}
	if err != nil {
		return unknown, err
	}
	if r.Late {
		r.Status = "returning"
		if lateAt != 0 {
			r.Status = "returned"
		}
	}
	if generation > 0 && r.FinalGeneration != 0 && generation != r.FinalGeneration {
		return unknown, nil
	}
	r.ClosedAt = FormatTime(closed)
	return r, nil
}

// A device stopping just as its own lease times out must remain stopped.
// Do not let a mismatched grant, or a replay against a newer grant, stop it.
func (s *Store) rejectLeaseContact(tx *sql.Tx, gid, aid, id, reason string, cause error) error {
	if reason == "stop" && errors.Is(cause, ErrForbidden) {
		var lost bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants WHERE id=? AND account_id=? AND device_id=? AND return_outcome='lease_lost')
 AND NOT EXISTS(SELECT 1 FROM grants WHERE device_id=? AND status IN ('active','returning'))`, gid, aid, id, id).Scan(&lost); err != nil {
			return err
		}
		if lost {
			if err := stopTx(tx, id); err != nil {
				return err
			}
		}
	}
	return s.rejectContact(tx, cause)
}
