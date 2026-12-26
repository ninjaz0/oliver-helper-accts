package store

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// A card that went into a pool has expired before, and its logins began to be
// revoked then, in exclusive_logins. Its record follows them. Whatever is worst
// counts. unusedLogin is about the new account and not one of them.
const (
	cardLoginsSQL = `SELECT card_id FROM exclusive_logins WHERE end_reason<>'` + unusedLogin + `' AND `
	movedSQL      = `json_extract(impact_json,'$.movedTo') IS NOT NULL AND account_id IN `
	revokeSQL     = `CASE WHEN revoke_status='failed' OR ` + movedSQL + `(` + cardLoginsSQL + `revoke_status='failed') THEN 'failed'
 WHEN revoke_status='retry' OR ` + movedSQL + `(` + cardLoginsSQL + `revoke_status='pending' AND revoke_attempts>0) THEN 'retry'
 WHEN revoke_status='pending' OR ` + movedSQL + `(` + cardLoginsSQL + `revoke_status='pending') THEN 'pending'
 WHEN revoke_status='unavailable' AND ` + movedSQL + `(` + cardLoginsSQL + `revoke_status='accepted') THEN 'accepted'
 ELSE revoke_status END`
	attentionSQL   = `(` + revokeSQL + `) IN ('retry','failed')`
	deletionSelect = `SELECT impact_json,deleted_at,actor,reason,` + revokeSQL + ` FROM account_deletions`
)

func readDeletion(row interface{ Scan(...any) error }) (AccountDeletion, error) {
	var r AccountDeletion
	var at int64
	var raw string
	if err := row.Scan(&raw, &at, &r.Actor, &r.Reason, &r.RevokeStatus); err != nil {
		return r, err
	}
	r.DeletedAt = FormatTime(at)
	err := json.Unmarshal([]byte(raw), &r.DeletionImpact)
	return r, err
}

type DeletionPage struct {
	Records   []AccountDeletion `json:"records"`
	Total     int               `json:"total"`
	Attention int               `json:"attention"`
}

// ListAccountDeletions reads immutable impact snapshots plus fresh receipt
// evidence in the same transaction. A disconnected client never proves cleanup.
func (s *Store) ListAccountDeletions(offset, limit int, attentionOnly bool) (DeletionPage, error) {
	out := DeletionPage{Records: []AccountDeletion{}}
	if offset < 0 || limit < 1 || limit > 100 {
		return out, ErrInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err = tx.QueryRow(`SELECT COUNT(*),COUNT(*) FILTER(WHERE `+attentionSQL+`) FROM account_deletions`).Scan(&out.Total, &out.Attention); err != nil {
		return out, err
	}
	query := deletionSelect
	if attentionOnly {
		out.Total = out.Attention
		query += ` WHERE ` + attentionSQL
	}
	rows, err := tx.Query(query+` ORDER BY deleted_at DESC,account_id LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var grantIDs []string
	devices := make(map[string]*DeletionDevice)
	for rows.Next() {
		r, err := readDeletion(rows)
		if err != nil {
			return out, err
		}
		for _, u := range r.Users {
			for j := range u.Devices {
				d := &u.Devices[j]
				if d.Cleanup == "not_sent" {
					continue
				}
				grantIDs = append(grantIDs, d.GrantID)
				devices[d.GrantID] = d
			}
		}
		out.Records = append(out.Records, r)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	err = forEachChunk(grantIDs, func(ids []string) error {
		rows, err := tx.Query(`SELECT g.id,g.late_returned_at,d.status,MAX(d.last_seen_at,d.last_client_seen_at)
 FROM grants g JOIN devices d ON d.id=g.device_id WHERE g.id IN (`+placeholders(len(ids))+`)`, stringArgs(ids)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, state string
			var at, seen int64
			if err = rows.Scan(&id, &at, &state, &seen); err != nil {
				return err
			}
			d := devices[id]
			d.LastSeenAt = FormatTime(seen)
			switch {
			case at > 0:
				d.Cleanup, d.ReturnedAt = "returned", FormatTime(at)
			case state == "revoked":
				d.Cleanup = "revoked"
			}
		}
		return rows.Err()
	})
	return out, err
}

// deletedOrMissing keeps a stale admin operation distinguishable from a bad
// ID, while still matching ErrNotFound for consumers that simply skip it.
func deletedOrMissing(q queryRower, id string) error {
	var one int
	err := q.QueryRow("SELECT 1 FROM account_deletions WHERE account_id=?", id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return ErrAccountDeleted
}

// A stale quota sample can be caused by a routine refresh or the retirement
// of the account. Preserve the normal CAS result unless deletion is proven.
func quotaWriteError(q queryRower, id string, err error) error {
	if errors.Is(err, ErrGenerationConflict) {
		if cause := deletedOrMissing(q, id); cause != ErrNotFound {
			return cause
		}
	}
	return err
}

func deletedAccountLabel(tenantID, email string) string {
	if tenantID != "" {
		return "已移除的账号"
	}
	if email == "" {
		return "已删除账号"
	}
	return "已删除 · " + email
}
