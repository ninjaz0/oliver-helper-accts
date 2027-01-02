package store

import (
	"database/sql"
	"errors"
	"time"
)

// Only the active window on a device can resume after a server restart.
// Closing it must leave pending login uploads alone. No login data or mail
// codes are kept here.
const signinWindowSchema = `
CREATE TABLE IF NOT EXISTS exclusive_signin_windows (
 device_id TEXT PRIMARY KEY,
 flow TEXT NOT NULL UNIQUE REFERENCES exclusive_signins(flow) ON DELETE CASCADE,
 covered_mail INTEGER NOT NULL,
 asked_at INTEGER NOT NULL DEFAULT 0,
 visits INTEGER NOT NULL DEFAULT 0
);`

const MailVisitLimit = 3
const MailVisitWindow = 3 * time.Minute

type SigninWindow struct {
	Began, Asked time.Time
	CoveredMail  bool
	Visits       int
}

func signinWindow(q rowQuerier, device, card, flow string, now time.Time) (SigninWindow, error) {
	var w SigninWindow
	var began, asked int64
	err := q.QueryRow(`SELECT s.began_at,w.covered_mail,w.asked_at,w.visits
 FROM exclusive_signins s JOIN exclusive_signin_windows w ON w.flow=s.flow AND w.device_id=s.device_id
 WHERE s.flow=? AND s.device_id=? AND s.card_id=? AND s.began_at>?`, flow, device, card, now.Add(-ExclusiveSigninWindow).Unix()).Scan(&began, &w.CoveredMail, &asked, &w.Visits)
	if errors.Is(err, sql.ErrNoRows) {
		return w, ErrForbidden
	}
	w.Began = time.Unix(began, 0)
	if asked != 0 {
		w.Asked = time.UnixMilli(asked)
	}
	return w, err
}

func (s *Store) SigninMailWindow(device, card, flow string) (SigninWindow, error) {
	now := s.Now()
	w, err := signinWindow(s.db, device, card, flow, now)
	if err != nil || !w.Asked.IsZero() {
		return w, err
	}
	var at int64
	err = s.db.QueryRow(`UPDATE exclusive_signin_windows SET asked_at=CASE WHEN asked_at=0 THEN ? ELSE asked_at END WHERE device_id=? AND flow=? RETURNING asked_at`, now.UnixMilli(), device, flow).Scan(&at)
	w.Asked = time.UnixMilli(at)
	return w, err
}

func (s *Store) CloseSigninWindow(device, card, flow string) error {
	_, err := s.db.Exec(`DELETE FROM exclusive_signin_windows WHERE device_id=? AND flow=? AND EXISTS(SELECT 1 FROM exclusive_signins WHERE flow=? AND card_id=?)`, device, flow, flow, card)
	return err
}
