package store

import (
	"database/sql"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const noteLength = 64 // as for the accounts of a pool

// cleanNote makes one line of a note. What it says may be about a customer, so
// it never goes into an error, a log or the audit log.
func cleanNote(note string) (string, error) {
	note = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, strings.ReplaceAll(note, "\r\n", "\n")))
	if utf8.RuneCountInString(note) > noteLength {
		return "", fmt.Errorf("%w: 备注最多 %d 个字", ErrInvalid, noteLength)
	}
	return note, nil
}

// setNoteTx says whether the note is another one now. nil keeps it.
func setNoteTx(tx *sql.Tx, card string, note *string) (bool, error) {
	if note == nil {
		return false, nil
	}
	clean, err := cleanNote(*note)
	if err != nil {
		return false, err
	}
	res, err := tx.Exec(`UPDATE exclusive_accounts SET note=?1 WHERE id=?2 AND note<>?1`, clean, card)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// addNotesTx is the only way out for notes, and only for the administrator.
// They are not among exclusiveColumns, because those also reach owners and
// their computers.
func addNotesTx(tx *sql.Tx, cards []ExclusiveCard) error {
	rows, err := tx.Query(`SELECT id,note,seen.seen_id IS NOT NULL FROM exclusive_accounts
 LEFT JOIN (SELECT DISTINCT target_id AS seen_id FROM audit_logs WHERE target_type='exclusive' AND action='exclusive.password_view') seen
 ON seen.seen_id=exclusive_accounts.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	notes := map[string]string{}
	viewed := map[string]bool{}
	for rows.Next() {
		var id, note string
		var seen bool
		if err = rows.Scan(&id, &note, &seen); err != nil {
			return err
		}
		notes[id], viewed[id] = note, seen
	}
	for i := range cards {
		a := &cards[i]
		a.Note, a.PasswordViewed = notes[a.ID], viewed[a.ID]
	}
	return rows.Err()
}
