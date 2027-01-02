package store

import (
	"database/sql"
	"strings"
)

// Keep the suffix reserved even when a card is visible again or an order
// outlives it. No account details or owner identifiers belong here.
const exclusiveAliasSchema = `
CREATE TABLE IF NOT EXISTS exclusive_aliases (
 card_id TEXT PRIMARY KEY,
 tail TEXT NOT NULL,
 ordinal INTEGER NOT NULL,
 UNIQUE(tail, ordinal)
);`

func reserveAliasTx(tx *sql.Tx, id string) error {
	_, err := tx.Exec(`INSERT INTO exclusive_aliases(card_id,tail,ordinal)
 SELECT ?1,?2,COALESCE(MAX(ordinal),0)+1 FROM exclusive_aliases WHERE tail=?2
 ON CONFLICT(card_id) DO NOTHING`, id, aliasTail(id))
	return err
}

// Backfill cards hidden before names were shortened, including past orders.
func backfillAliasesTx(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id FROM (
 SELECT id FROM exclusive_accounts WHERE hide_info
 UNION ALL SELECT account_id AS id FROM account_deletions WHERE json_extract(impact_json,'$.hideInfo')
 ) AS x WHERE NOT EXISTS(SELECT 1 FROM exclusive_aliases WHERE card_id=x.id) ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err = reserveAliasTx(tx, id); err != nil {
			return err
		}
	}
	return nil
}

func aliasTail(id string) string { return strings.ToUpper(id[max(0, len(id)-4):]) }

// ExclusiveAlias is the fallback before the device has a current card list.
func ExclusiveAlias(id string) string { return "独享账号 " + aliasTail(id) }

// Use only with a column expression. A missing reservation must never cause
// a hidden account to fall back to its email.
func aliasSQL(id string) string {
	return `'独享账号 ' || COALESCE((SELECT tail || CASE WHEN ordinal=1 THEN '' ELSE '-' || ordinal END
 FROM exclusive_aliases WHERE card_id=` + id + `),upper(substr(` + id + `,-4)))`
}
