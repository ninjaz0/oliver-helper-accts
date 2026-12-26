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
)

// loginCheckedSQL is true for a sign-in (row of exclusive_logins) that the
// server has seen working in its present version.
const loginCheckedSQL = `EXISTS(SELECT 1 FROM exclusive_login_checks k WHERE k.login_id=exclusive_logins.id AND k.version=exclusive_logins.version AND k.ok_at>0)`

// LoginRef names a sign-in of a computer.
type LoginRef struct{ ID, CardID string }

// LoginsToCheck returns sign-ins that the server has not seen working yet, the
// ones that were never looked at first.
func (s *Store) LoginsToCheck(limit int) ([]LoginRef, error) {
	now := s.Now().Unix()
	if _, err := s.db.Exec(`DELETE FROM exclusive_login_checks WHERE NOT EXISTS(SELECT 1 FROM exclusive_logins l WHERE l.id=login_id AND l.state='active')`); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT exclusive_logins.id,exclusive_logins.card_id FROM exclusive_logins LEFT JOIN exclusive_login_checks c ON c.login_id=exclusive_logins.id
 WHERE exclusive_logins.state='active' AND exclusive_logins.at_expires_at>?1 AND NOT `+numbered(loginOverSQL, 1)+`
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

// LoginChecked records what came of a look at a sign-in. It changes nothing if
// that one has been renewed or ended meanwhile.
func (s *Store) LoginChecked(l OwnLogin, ok bool) error {
	now := s.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO exclusive_login_checks(login_id,version,ok_at,checked_at,attempts,next_at)
 SELECT id,version,CASE WHEN ?3 THEN ?4 ELSE 0 END,?4,1,?4+?5 FROM exclusive_logins WHERE id=?1 AND version=?2 AND state='active'
 ON CONFLICT(login_id) DO UPDATE SET
 ok_at=CASE WHEN excluded.ok_at>0 THEN excluded.ok_at WHEN version=excluded.version THEN ok_at ELSE 0 END,
 attempts=CASE WHEN version=excluded.version THEN attempts+1 ELSE 1 END,
 next_at=?4+CASE WHEN version=excluded.version THEN min(?6,?5<<min(attempts,10)) ELSE ?5 END,
 version=excluded.version,checked_at=excluded.checked_at`, l.ID, l.Version, ok, now, loginCheckGap, loginCheckMax)
	return err
}

func loginCheckedTx(tx *sql.Tx, l OwnLogin) (ok bool, err error) {
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_logins WHERE id=? AND version=? AND `+loginCheckedSQL+`)`, l.ID, l.Version).Scan(&ok)
	return ok, err
}

// ---------- the first card of an order ----------

// firstReplacementWindow is how long a user has to wait for the next first card
// that is replaced without an administrator, whichever order it belongs to.
const firstReplacementWindow = 28 * 86400

// firstReplacedTx reports whether a user had such a replacement within the
// window. Orders from before the table count from their start.
func firstReplacedTx(tx *sql.Tx, tenant string, now int64) (yes bool, err error) {
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_first_replacements WHERE tenant_id=?1 AND at>?2)
 OR EXISTS(SELECT 1 FROM shop_orders o WHERE o.tenant_id=?1 AND o.auto_replaced=1 AND o.started_at>?2
  AND NOT EXISTS(SELECT 1 FROM shop_first_replacements r WHERE r.order_id=o.id))`, tenant, now-firstReplacementWindow).Scan(&yes)
	return yes, err
}

func noteFirstReplacementTx(tx *sql.Tx, o Order, card string, now int64) error {
	if err := requireOne(tx.Exec(`UPDATE shop_orders SET auto_replaced=1 WHERE id=?`, o.ID)); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO shop_first_replacements(order_id,tenant_id,card_id,at) VALUES(?,?,?,?)`, o.ID, o.TenantID, card, now)
	return err
}
