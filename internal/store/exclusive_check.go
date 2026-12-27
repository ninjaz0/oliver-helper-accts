package store

import (
	"database/sql"
	_ "embed"
)

//go:embed exclusive_check.sql
var exclusiveCheckSchema string

// A computer uploads its sign-in, and the server looks once at the quota with
// it. The sign-in works before that and whatever comes of it: OpenAI may be out
// of reach. Only a replacement without an administrator needs the result, see
// ConfirmFault. A renewed sign-in is looked at again.

const (
	loginCheckGap = 60          // seconds between two looks at one sign-in
	loginCheckMax = 6 * 60 * 60 // the longest wait after a failure
	loginWaitMax  = 86400       // the longest wait that OpenAI can ask for
)

// loginCheckedSQL is true for a sign-in (row of exclusive_logins) that the
// server has seen working in its present version.
const loginCheckedSQL = `EXISTS(SELECT 1 FROM exclusive_login_checks k WHERE k.login_id=exclusive_logins.id AND k.version=exclusive_logins.version AND k.ok_at>0)`

// LoginRef names a sign-in of a computer.
type LoginRef struct{ ID, CardID string }

// LoginsToCheck returns sign-ins that the server has not seen working yet, the
// ones that were never looked at first. A card that is out of use anyway waits
// until somebody has corrected it.
func (s *Store) LoginsToCheck(limit int) ([]LoginRef, error) {
	now := s.Now().Unix()
	if _, err := s.db.Exec(`DELETE FROM exclusive_login_checks WHERE wait_until<=? AND NOT EXISTS(SELECT 1 FROM exclusive_logins l WHERE l.id=login_id AND l.state='active')`, now); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT exclusive_logins.id,exclusive_logins.card_id FROM exclusive_logins LEFT JOIN exclusive_login_checks c ON c.login_id=exclusive_logins.id
 WHERE exclusive_logins.state='active' AND exclusive_logins.at_expires_at>?1 AND NOT `+numbered(loginOverSQL, 1)+`
 AND EXISTS(SELECT 1 FROM exclusive_accounts x WHERE x.id=exclusive_logins.card_id AND x.fault='')
 AND NOT EXISTS(SELECT 1 FROM exclusive_login_checks w WHERE w.card_id=exclusive_logins.card_id AND w.wait_until>?1)
 AND (c.login_id IS NULL OR c.checked_at<=?1-?2 AND (c.version<>exclusive_logins.version OR c.ok_at=0 AND c.next_at<=?1))
 ORDER BY c.checked_at IS NOT NULL,c.checked_at,exclusive_logins.uploaded_at LIMIT ?3`, now, loginCheckGap, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LoginRef
	for rows.Next() {
		var l LoginRef
		if err = rows.Scan(&l.ID, &l.CardID); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// LoginChecked records what came of a look at a sign-in. wait is until when
// OpenAI wants no further question, or 0. The rest changes nothing if the
// sign-in has been renewed or ended meanwhile.
func (s *Store) LoginChecked(l OwnLogin, ok bool, wait int64) error {
	now := s.Now().Unix()
	wait = min(wait, now+loginWaitMax)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO exclusive_login_checks(login_id,card_id,version,ok_at,checked_at,attempts,next_at)
 SELECT id,card_id,version,CASE WHEN ?3 THEN ?4 ELSE 0 END,?4,1,?4+?5 FROM exclusive_logins WHERE id=?1 AND version=?2 AND state='active'
 ON CONFLICT(login_id) DO UPDATE SET
 ok_at=CASE WHEN excluded.ok_at>0 THEN excluded.ok_at WHEN version=excluded.version THEN ok_at ELSE 0 END,
 attempts=CASE WHEN version=excluded.version THEN attempts+1 ELSE 1 END,
 next_at=?4+CASE WHEN version=excluded.version THEN min(?6,?5<<min(attempts,10)) ELSE ?5 END,
 version=excluded.version,checked_at=excluded.checked_at`, l.ID, l.Version, ok, now, loginCheckGap, loginCheckMax); err != nil {
		return err
	}
	if wait > now {
		// That holds for the account, whatever has become of the sign-in.
		if _, err = tx.Exec(`INSERT INTO exclusive_login_checks(login_id,card_id,version,checked_at,wait_until) VALUES(?,?,0,0,?)
 ON CONFLICT(login_id) DO UPDATE SET wait_until=max(wait_until,excluded.wait_until)`, l.ID, l.CardID, wait); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func loginCheckedTx(tx *sql.Tx, l OwnLogin) (ok bool, err error) {
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_logins WHERE id=? AND version=? AND `+loginCheckedSQL+`)`, l.ID, l.Version).Scan(&ok)
	return ok, err
}

// ---------- the first card of an order ----------

const (
	// firstReplacementWindow is how long a user has to wait for the next first
	// card that is replaced without an administrator, whichever order it is.
	firstReplacementWindow = 28 * 86400
	// firstReplaced ends the note of such a replacement in the order's history.
	// Every server so far has written it, which tells when that was.
	firstReplaced = "，自动更换"
)

// firstReplacedTx reports whether a user had such a replacement within the
// window. Without an entry in the history it counts as late as it can have been.
func firstReplacedTx(tx *sql.Tx, tenant string, now int64) (yes bool, err error) {
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_orders o WHERE o.tenant_id=?1 AND o.auto_replaced=1
 AND COALESCE((SELECT max(e.at) FROM shop_order_events e WHERE e.order_id=o.id AND e.actor='system' AND e.note LIKE '%'||?4),
  CASE WHEN o.closed_at>0 THEN o.closed_at ELSE ?2 END)>?3)`, tenant, now, now-firstReplacementWindow, firstReplaced).Scan(&yes)
	return yes, err
}
