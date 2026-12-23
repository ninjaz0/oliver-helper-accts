package store

import (
	"database/sql"
	"errors"
)

// The end of a service takes the login away at OpenAI as well. Computers with
// their own sign-ins are dealt with in EndDeviceLogins. This is about the login
// that the server holds and gives out. It joins the same queue, which repeats
// failed attempts for a day. The card is out of use before and without that.

const endedServerLoginSQL = `tenant_id IS NOT NULL AND enc_tokens IS NOT NULL AND ends_at<=? AND ends_at>?`

// EndedServerLogins lists the cards whose service ended within a day and whose
// login still stands. Older ones were left alone by earlier servers.
func (s *Store) EndedServerLogins() ([]string, error) {
	now := s.Now().Unix()
	return s.queryIDs(`SELECT id FROM exclusive_accounts WHERE `+endedServerLoginSQL+` ORDER BY ends_at,id`, now, now-revokeWindow)
}

// EndServerLogin moves the login of one such card into the queue. The caller
// holds the lock of the card, so that no renewal is under way.
func (s *Store) EndServerLogin(card string) (bool, error) {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var tenant, fp, account, user, plan string
	var sealed []byte
	var expires int64
	err = tx.QueryRow(`SELECT tenant_id,enc_tokens,rt_fingerprint,chatgpt_account_id,chatgpt_user_id,plan_type,at_expires_at FROM exclusive_accounts WHERE id=? AND `+endedServerLoginSQL, card, now, now-revokeWindow).
		Scan(&tenant, &sealed, &fp, &account, &user, &plan, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A login that cannot be read cannot be revoked. It is of no use either.
	b, openErr := s.vault.Decrypt(card, sealed)
	queued := openErr == nil && b.HasRefreshToken()
	if queued {
		id := NewID("lgn")
		if sealed, err = s.vault.Encrypt(id, b); err != nil {
			return false, err
		}
		// No computer: the server was the one that signed in.
		if _, err = tx.Exec(`INSERT INTO exclusive_logins(id,card_id,device_id,tenant_id,version,state,enc_tokens,rt_fingerprint,chatgpt_account_id,chatgpt_user_id,plan_type,at_expires_at,created_at,uploaded_at,ended_at,end_reason,revoke_status,next_attempt_at)
 VALUES(?1,?2,'',?3,1,'ending',?4,?5,?6,?7,?8,?9,?10,?10,?10,'服务已结束','pending',?10)`, id, card, tenant, sealed, fp, account, user, plan, expires, now); err != nil {
			return false, err
		}
	}
	if err = requireOne(tx.Exec(`UPDATE exclusive_accounts SET enc_tokens=NULL,rt_fingerprint='',needs_relogin=1 WHERE id=?`, card)); err != nil {
		return false, err
	}
	return queued, tx.Commit()
}
