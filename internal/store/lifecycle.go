package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// SetLeaseOfflineTimeout configures contact checks at coordinator startup.
func (s *Store) SetLeaseOfflineTimeout(seconds int64) { s.offlineSeconds = seconds }

func bumpDevice(tx *sql.Tx, id string) error {
	return requireOne(tx.Exec(`UPDATE devices SET device_seq=device_seq+1,grant_seq=grant_seq+1 WHERE id=?`, id))
}

func (s *Store) beginContact(id string) (*sql.Tx, int64, error) {
	tx, at, err := s.beginContactAt(id)
	return tx, at.Unix(), err
}

// beginContactAt also tells the exact time. It is read when nothing else can use
// the database any more, so answers are in the order of these times.
func (s *Store) beginContactAt(id string) (*sql.Tx, time.Time, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, time.Time{}, err
	}
	now := s.now()
	_, _, _, events, err := s.expireTx(tx, now.Unix(), s.offlineSeconds, id)
	if err != nil {
		tx.Rollback()
		return nil, time.Time{}, err
	}
	// Contact-time expiries are reported once the caller commits via
	// commitTx/rejectContact; callers must defer rollbackTx.
	s.queueGrantActivity(tx, events...)
	return tx, now, nil
}

// A stale request may itself have discovered a lost lease. Commit that
// decision even when refusing the operation that prompted the check.
func (s *Store) rejectContact(tx *sql.Tx, reason error) error {
	if err := s.commitTx(tx); err != nil {
		return err
	}
	return reason
}

func touchTx(tx *sql.Tx, id string, now int64, info *AppInfo) error {
	var meta any
	if info != nil {
		raw, err := json.Marshal(info)
		if err != nil {
			return err
		}
		meta = string(raw)
	}
	return requireOne(tx.Exec(`UPDATE devices SET last_seen_at=?,app_info_json=coalesce(?,app_info_json) WHERE id=? AND status='active'`, now, meta, id))
}

type DispatchState struct {
	Enabled  bool
	Seq      int64
	Excluded string
}

func dispatchState(q queryRower, id string) (d DispatchState, err error) {
	err = q.QueryRow(`SELECT dispatch_enabled,device_seq,excluded_account_id FROM devices WHERE id=? AND status='active'`, id).Scan(&d.Enabled, &d.Seq, &d.Excluded)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrForbidden
	}
	return
}

func (s *Store) DispatchState(id string) (DispatchState, error) { return dispatchState(s.db, id) }

func stopTx(tx *sql.Tx, id string) error {
	if _, err := tx.Exec("DELETE FROM budget_resumes WHERE device_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE devices SET resume_card_id='' WHERE id=? AND resume_card_id<>''`, id); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE devices SET dispatch_enabled=0,device_seq=device_seq+1,grant_seq=grant_seq+1 WHERE id=? AND status='active' AND dispatch_enabled=1`, id)
	return err
}

func (s *Store) StopDispatch(id string) error {
	tx, now, err := s.beginContact(id)
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	// A rental ends with its use. Pause a share in place. A lease must stay
	// open until wipe confirmation.
	var rented Grant
	err = tx.QueryRow(`SELECT id,tenant_id,account_id,device_id FROM grants WHERE device_id=? AND rental=1 AND status='active'`, id).Scan(&rented.ID, &rented.TenantID, &rented.AccountID, &rented.DeviceID)
	if err == nil {
		err = s.endRentalTx(tx, rented, now)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	const pause = `UPDATE grants SET status='standby' WHERE device_id=? AND status='active' AND kind='share'
 AND EXISTS(SELECT 1 FROM devices WHERE id=? AND dispatch_enabled=1)`
	var paused []GrantActivityEvent
	if s.grantActivityEnabled() {
		paused, err = scanGrantEvents(tx, pause+` RETURNING id,tenant_id,device_id,account_id`, GrantActivityStandby, id, id)
	} else {
		_, err = tx.Exec(pause, id, id)
	}
	if err != nil {
		return err
	}
	if err = stopTx(tx, id); err != nil {
		return err
	}
	return s.commitTx(tx, paused...)
}

// scanGrantEvents runs a grant query returning (id, tenant_id, device_id, account_id).
func scanGrantEvents(tx *sql.Tx, query, action string, args ...any) ([]GrantActivityEvent, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GrantActivityEvent
	for rows.Next() {
		ev := GrantActivityEvent{Action: action}
		if err := rows.Scan(&ev.GrantID, &ev.TenantID, &ev.DeviceID, &ev.AccountID); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// EnableDispatch consumes the sequence from an interactive verification.
// A stop or grant change between verify and allocate invalidates permission.
func (s *Store) EnableDispatch(id string, seq int64) error {
	tx, _, err := s.beginContact(id)
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	if err = s.enableDispatchTx(tx, id, seq); err != nil {
		return err
	}
	return s.commitTx(tx)
}

func (s *Store) enableDispatchTx(tx *sql.Tx, id string, seq int64) error {
	d, err := dispatchState(tx, id)
	if err != nil {
		return err
	}
	if d.Seq != seq {
		return s.rejectContact(tx, ErrConflict)
	}
	var allowed bool
	if err = tx.QueryRow(`SELECT t.status='active' AND NOT EXISTS(SELECT 1 FROM grants WHERE device_id=d.id AND status='returning') FROM devices d JOIN tenants t ON t.id=d.tenant_id WHERE d.id=?`, id).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return s.rejectContact(tx, ErrForbidden)
	}
	if _, err = tx.Exec(`UPDATE devices SET dispatch_enabled=1,resume_card_id='',excluded_account_id='',device_seq=device_seq+1,grant_seq=grant_seq+1 WHERE id=? AND (dispatch_enabled=0 OR excluded_account_id<>'')`, id); err != nil {
		return err
	}
	return nil
}

type Contact struct {
	Type, Intent, GrantID, AccountID, Mode string
	Seq, Generation                        int64
	AppInfo                                *AppInfo
	// ShortUntil is the end of the seconds that a paused computer has been given
	// already. Asking again before then does not make them longer.
	ShortUntil int64
}

type Verdict struct {
	Decision                 string
	GrantID, AccountID, Mode string
	Seq, Generation, EndsAt  int64
	ServerTime               time.Time // when this was decided
	VerifyBy                 int64     // The part of EndsAt that is a usage check, not the grant's term.
	OwnLogin                 bool      // The computer keeps the login, Generation is its version.
	IPPaused                 bool      // It may not use the account now, see ip_pause.go.
	IPShort                  bool      // Only for seconds, because it is paused and may still have the login.
	Rental                   bool      // Nobody else may have the account meanwhile.
	// Moved: the grant goes on to be none only because the administrator, or the
	// pool, has given its user another account. The computer may ask for that.
	Moved bool
}

// RecordClientPresence is only for display. Reading the account list cannot
// renew a lease (last_seen_at), enable dispatch or activate a connection.
func (s *Store) RecordClientPresence(id, local string) error {
	switch local {
	case "switching", "cleanup", "clean", "conflict", "installed", "unconfirmed":
	default:
		local = ""
	}
	now := s.now().Unix()
	_, err := s.db.Exec(`UPDATE devices SET last_client_seen_at=?,client_local_state=?
 WHERE id=? AND status='active' AND (last_client_seen_at<? OR (last_client_seen_at=? AND client_local_state<>?))`, now, local, id, now, now, local)
	return err
}

// CheckContact validates and renews in one immediate transaction. In particular
// a resume request cannot discover and silently adopt a replacement grant.
func (s *Store) CheckContact(id string, c Contact) (v Verdict, err error) {
	tx, at, err := s.beginContactAt(id)
	if err != nil {
		return v, err
	}
	now := at.Unix()
	defer s.rollbackTx(tx)
	d, err := dispatchState(tx, id)
	if err != nil {
		return v, err
	}
	v = Verdict{Decision: "none", Seq: d.Seq, ServerTime: at}
	var status, outcome, access, target string
	var late, cleaned bool
	err = tx.QueryRow(`SELECT g.id,g.account_id,g.kind,g.status,g.return_outcome,`+deliveredVersionSQL("g", "a")+`,g.login_id<>'',g.rental,g.ends_at,
 t.access_mode,CASE WHEN t.access_mode='single' THEN t.single_account_id ELSE t.current_account_id END,
 `+closedLeaseSQL+`,g.late_returned_at>0
 FROM grants g JOIN accounts a ON a.id=g.account_id JOIN tenants t ON t.id=g.tenant_id
 WHERE g.device_id=? AND ((?<>'' AND g.id=?) OR (?='' AND g.status IN ('active','returning')))`, id, c.GrantID, c.GrantID, c.GrantID).Scan(&v.GrantID, &v.AccountID, &v.Mode, &status, &outcome, &v.Generation, &v.OwnLogin, &v.Rental, &v.EndsAt, &access, &target, &late, &cleaned)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	switch {
	case cleaned:
		v.Decision = "revoked"
	case late && c.GrantID == v.GrantID:
		v.Decision = "returning"
	case outcome == ModeLeaseLost:
		v.Decision = "lost"
	case status == GrantStatusReturning:
		v.Decision = "returning"
	case status == GrantStatusRevoked || status == GrantStatusExpired:
		v.Decision = "revoked"
	case status == GrantStatusActive && access != AccessPoolFree && target != v.AccountID:
		v.Decision = "none"
		v.Moved = v.Mode == GrantShare && target != "" && d.Enabled && target != d.Excluded
	case v.OwnLogin && v.Generation == 0:
		// The sign-in has ended, and its grant is about to.
	case status == GrantStatusActive && d.Enabled && v.AccountID != d.Excluded:
		v.Decision = "active"
	}
	if v.Decision == "active" && v.Mode == GrantShare {
		applies, until, check := grantBudgetGate(tx, v.GrantID, id, now, c.Type == "heartbeat")
		if check != nil && !IsRefusal(check) {
			return v, check
		}
		if check != nil {
			v.Decision = "none"
		} else if applies {
			v.EndsAt, v.VerifyBy = earlier(v.EndsAt, until), until
		}
	}
	if v.Decision == "active" && v.Mode == GrantShare {
		var clean bool
		if v.IPPaused, clean, err = ipGateTx(tx, id); err != nil {
			return v, err
		}
		if v.IPPaused && !clean {
			// Both, or the client may take this for a mere loss of contact and
			// leave the login in place for as long as ChatGPT runs.
			v.IPShort, v.VerifyBy = true, earlier(now+ipShortTerm, v.VerifyBy)
			if c.ShortUntil > now {
				v.VerifyBy = earlier(c.ShortUntil, v.VerifyBy)
			}
			v.EndsAt = earlier(v.EndsAt, v.VerifyBy)
		}
	}
	matched := (c.AccountID == "" || c.AccountID == v.AccountID) && (c.Mode == "" || c.Mode == v.Mode)
	touch := false
	switch c.Type {
	case "verify":
		if !matched || c.Seq > d.Seq || c.Seq < 0 || c.Intent != "interactive" && c.Intent != "resume" {
			return v, s.rejectContact(tx, ErrConflict)
		}
		if c.Intent == "resume" && v.Decision != "returning" && v.Decision != "revoked" && (!d.Enabled || c.GrantID == "") {
			v.Decision = "none"
		}
		touch = c.GrantID != "" && v.Decision == "active" && (v.Mode != GrantLease || v.Generation == c.Generation)
	case "activate", "heartbeat":
		if !matched || c.GrantID == "" || c.Seq != d.Seq ||
			(c.Type == "activate" && (c.Mode != v.Mode || v.Mode == GrantLease && v.Generation != c.Generation)) {
			if v.Decision == "active" {
				v.Decision = "none"
			}
		}
		touch = v.Decision == "active"
	default:
		return v, s.rejectContact(tx, ErrInvalid)
	}
	if touch {
		if err = touchTx(tx, id, now, c.AppInfo); err != nil {
			return v, err
		}
	}
	return v, s.commitTx(tx)
}

// PreparePush checks the exact version again at delivery time. A failed
// enqueue is conservatively treated as a possible delivery.
func (s *Store) PreparePush(id, gid string, seq, gen int64) error {
	_, err := s.CheckDelivery(id, gid, seq, gen, false)
	return err
}

// CheckDelivery pins both the grant and account generation, and requires
// re-verification on any sequence change. It returns when the delivery ends.
func (s *Store) CheckDelivery(id, gid string, seq, gen int64, stateOnly bool) (int64, error) {
	tx, now, err := s.beginContact(id)
	if err != nil {
		return 0, err
	}
	defer s.rollbackTx(tx)
	var current, ends, firstPush int64
	var acknowledged bool
	err = tx.QueryRow(`SELECT d.device_seq,g.ends_at,g.last_push_at,g.kind='lease' AND g.last_ack_generation>0
 FROM grants g JOIN devices d ON d.id=g.device_id JOIN accounts a ON a.id=g.account_id
 JOIN tenants t ON t.id=d.tenant_id AND t.id=g.tenant_id
 WHERE g.id=? AND g.device_id=? AND g.status='active' AND d.status='active'
 AND (t.access_mode='pool_free' OR g.account_id=CASE WHEN t.access_mode='single' THEN t.single_account_id ELSE t.current_account_id END)
 AND (a.exclusive_id IS NULL OR (t.user_kind='exclusive' AND t.status='active' AND g.kind='share' AND d.exclusive_current_id=a.exclusive_id
 AND EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.id=a.exclusive_id AND x.tenant_id=t.id AND x.fault='' AND x.ends_at=g.ends_at
 AND (g.login_id<>'' OR x.generation=a.generation AND x.needs_relogin=0 AND x.at_expires_at>?))))
 AND d.dispatch_enabled=1 AND d.excluded_account_id<>g.account_id AND `+deliveredVersionSQL("g", "a")+`=?`, gid, id, now, gen).Scan(&current, &ends, &firstPush, &acknowledged)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (stateOnly != acknowledged || seq != current) {
		return 0, s.rejectContact(tx, ErrConflict)
	}
	if err != nil {
		return 0, err
	}
	if paused, _, err := ipGateTx(tx, id); err != nil {
		return 0, err
	} else if paused {
		return 0, s.rejectContact(tx, ErrIPPaused)
	}
	applies, until, check := grantBudgetGate(tx, gid, id, now, false)
	if check != nil {
		return 0, s.rejectContact(tx, check)
	}
	if applies {
		ends = earlier(ends, until)
		if _, err = tx.Exec(`UPDATE budget_devices SET first_at=? WHERE device_id=? AND first_at=0`, now, id); err != nil {
			return 0, err
		}
	}
	if err = openCoverage(tx, gid, s.Now().UnixMilli()); err != nil {
		return 0, err
	}
	if !stateOnly && firstPush == 0 {
		if _, err = tx.Exec("DELETE FROM budget_resumes WHERE device_id=?", id); err != nil {
			return 0, err
		}
		if err = requireOne(tx.Exec(`UPDATE grants SET last_push_at=? WHERE id=?`, now, gid)); err != nil {
			return 0, err
		}
	}
	return ends, s.commitTx(tx)
}

func (s *Store) RecordGrantPush(gid string) error {
	var id string
	var seq, gen int64
	err := s.db.QueryRow(`SELECT g.device_id,d.device_seq,a.generation FROM grants g JOIN devices d ON d.id=g.device_id JOIN accounts a ON a.id=g.account_id WHERE g.id=?`, gid).Scan(&id, &seq, &gen)
	if err != nil {
		return err
	}
	return s.PreparePush(id, gid, seq, gen)
}

func (s *Store) RecordGrantAck(gid, id string, gen int64) error {
	tx, now, err := s.beginContact(id)
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	_, err = tx.Exec(`UPDATE grants SET last_ack_generation=?1,last_ack_at=?2
		WHERE id=?3 AND device_id=?4 AND status IN ('active','returning') AND ?1>=last_ack_generation
		AND ?1 <= (SELECT `+deliveredVersionSQL("grants", "a")+` FROM accounts a WHERE a.id=grants.account_id)`, gen, now, gid, id)
	if err != nil {
		return err
	}
	return s.commitTx(tx)
}

// SessionNeedsCleanup fences a connected device between a forced closure
// and receipt of the cleanup instruction. It never starts a new grant.
func (s *Store) SessionNeedsCleanup(deviceID, grantID string) (bool, error) {
	var blocked bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM grants g WHERE g.device_id=? AND g.id=?
	 AND (g.return_outcome='account_deleted' OR (`+closedLeaseSQL+`)))`, deviceID, grantID).Scan(&blocked)
	return blocked, err
}
