package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const revokeWindow = int64(24 * time.Hour / time.Second)

func (s *Store) deletionIdentity(account, user string) string {
	if account == "" || user == "" {
		return ""
	}
	return s.vault.Fingerprint("deletion/identity", account+"\x00"+user)
}

func (s *Store) queueRevocationTx(tx *sql.Tx, id, refresh, proxy string, now int64) error {
	job := NewID("rev")
	sealed, err := s.vault.SealRevocation(job, refresh, proxy)
	if err != nil {
		return err
	}
	fp := s.vault.Fingerprint("rt", refresh)
	_, err = tx.Exec(`INSERT INTO token_revocations(id,account_id,fingerprint,enc_payload,state,next_attempt_at,expires_at)
 VALUES(?,?,?,?,'pending',?,?)`, job, id, fp, sealed, now, now+revokeWindow)
	return err
}

// QueueDeletedRotation is only for a server-side refresh already in flight
// when the administrator deleted the account. Device uploads never enter here.
func (s *Store) QueueDeletedRotation(id string, generation int64, account, user, refresh, proxy string) (bool, error) {
	identity := s.deletionIdentity(account, user)
	refresh = strings.TrimSpace(refresh)
	if identity == "" || refresh == "" {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var deletedAt int64
	fp := s.vault.Fingerprint("rt", refresh)
	err = tx.QueryRow(`SELECT deleted_at FROM account_deletions WHERE account_id=?1 AND identity_hash=?2 AND login_generation=?3
 AND revoke_status<>'skipped' AND NOT EXISTS(SELECT 1 FROM accounts WHERE rt_fingerprint=?4)
 AND NOT EXISTS(SELECT 1 FROM exclusive_accounts WHERE rt_fingerprint=?4)
 AND NOT EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=?4)`, id, identity, generation, fp).Scan(&deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if s.Now().Unix() >= deletedAt+revokeWindow {
		return false, nil
	}
	if err = s.queueRevocationTx(tx, id, refresh, proxy, deletedAt); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`UPDATE account_deletions SET revoke_status='pending' WHERE account_id=? AND revoke_status NOT IN ('retry','failed')`, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func checkRevocationQ(q rowQuerier, fp string) error {
	if fp == "" {
		return nil
	}
	var exists bool
	if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM token_revocations WHERE fingerprint=?)`, fp).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errRevokedLogin
	}
	return nil
}

// ProcessRevocation performs at most one attempt outside all transactions.
// Only one worker runs in the coordinator. A crash can repeat a logout, but
// cannot drop it. Provider responses and error text never enter this ledger.
func (s *Store) ProcessRevocation(ctx context.Context, revoke func(context.Context, string, string) error) (bool, error) {
	var job, id string
	var sealed []byte
	var attempts int
	var until int64
	now := s.Now().Unix()
	err := s.db.QueryRowContext(ctx, `SELECT id,account_id,enc_payload,attempts,expires_at FROM token_revocations
 WHERE enc_payload IS NOT NULL AND next_attempt_at<=?1 ORDER BY (expires_at<=?1) DESC,next_attempt_at,id LIMIT 1`, now).
		Scan(&job, &id, &sealed, &attempts, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	state := "failed"
	var next int64
	if now < until {
		token, proxy, openErr := s.vault.OpenRevocation(job, sealed)
		if openErr == nil {
			timeout := min(15*time.Second, time.Duration(until-now)*time.Second)
			call, cancel := context.WithTimeout(ctx, timeout)
			err = revoke(call, token, proxy)
			cancel()
			now = s.Now().Unix()
			switch {
			case err == nil:
				state = "accepted"
			case ctx.Err() != nil:
				return false, ctx.Err()
			case now < until:
				state = "retry"
				next = min(until, now+min(int64(3600), int64(30)<<min(attempts, 7)))
			}
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = requireOne(tx.Exec(`UPDATE token_revocations SET state=?,attempts=attempts+1,next_attempt_at=?,
 enc_payload=CASE WHEN ?='retry' THEN enc_payload ELSE NULL END WHERE id=? AND attempts=? AND enc_payload IS NOT NULL`,
		state, next, state, job, attempts)); err != nil {
		return false, err
	}
	// A late server rotation can add a second job. Never let an accepted
	// request conceal an outstanding or failed one.
	if err = requireOne(tx.Exec(`UPDATE account_deletions SET revoke_status=CASE
 WHEN revoke_status='failed' OR EXISTS(SELECT 1 FROM token_revocations WHERE account_id=?1 AND state='failed') THEN 'failed'
 WHEN EXISTS(SELECT 1 FROM token_revocations WHERE account_id=?1 AND state='retry') THEN 'retry'
 WHEN EXISTS(SELECT 1 FROM token_revocations WHERE account_id=?1 AND state='pending') THEN 'pending'
 ELSE 'accepted' END WHERE account_id=?1`, id)); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if state != "retry" {
		s.checkpointDeletion()
	}
	return true, nil
}
