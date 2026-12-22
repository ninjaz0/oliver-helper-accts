package store

import (
	"database/sql"
	"fmt"
	"strings"
)

const (
	ImportReceiptPending   = "pending"
	ImportReceiptCommitted = "committed"
	ImportReceiptFailed    = "failed"
	ImportReceiptUnknown   = "unknown"
	// The server stopped while this entry may have been in progress.
	ImportReceiptInterrupted = "interrupted"
)

// ImportReceiptItem records the sanitized reconciliation outcome for one item
// in an admin batch import. It never persists raw JSON, tokens or proxy secrets.
type ImportReceiptItem struct {
	ItemIndex int    `json:"index"`
	Status    string `json:"status"`
	AccountID string `json:"accountId,omitempty"`
	Detail    string `json:"detail,omitempty"`
	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// ReserveImportBatch registers a new client-generated batch for actorKey.
// If the batch already exists for actorKey with the same itemCount, it returns
// the existing receipts and alreadyExists=true so callers can reconcile without
// re-executing committed items. Reusing a batch ID with a different itemCount
// returns ErrConflict.
func (s *Store) ReserveImportBatch(actorKey, batchID string, itemCount int) ([]ImportReceiptItem, bool, error) {
	actorKey = strings.TrimSpace(actorKey)
	batchID = strings.TrimSpace(batchID)
	if actorKey == "" || batchID == "" || len(batchID) > 128 || itemCount <= 0 || itemCount > 500 {
		return nil, false, fmt.Errorf("%w: 无效的导入批次标识或条目数量", ErrInvalid)
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()

	existing, err := loadImportBatchTx(tx, actorKey, batchID)
	if err != nil {
		return nil, false, err
	}
	if len(existing) > 0 {
		if len(existing) != itemCount {
			return nil, true, conflict("import_batch_conflict", "导入批次号已被不同数量的请求占用")
		}
		return existing, true, nil
	}
	for i := 0; i < itemCount; i++ {
		if _, err := tx.Exec(
			`INSERT INTO import_receipts(actor_key, client_batch_id, item_index, status, account_id, detail, created_at, updated_at)
			 VALUES(?, ?, ?, ?, '', '', ?, ?)`,
			actorKey, batchID, i, ImportReceiptPending, now, now,
		); err != nil {
			return nil, false, err
		}
	}
	items, err := loadImportBatchTx(tx, actorKey, batchID)
	if err != nil {
		return nil, false, err
	}
	return items, false, tx.Commit()
}

// MarkImportItem updates one receipt item with a sanitized terminal or unknown status.
func (s *Store) MarkImportItem(actorKey, batchID string, index int, status, accountID, detail string) error {
	actorKey = strings.TrimSpace(actorKey)
	batchID = strings.TrimSpace(batchID)
	switch status {
	case ImportReceiptPending, ImportReceiptCommitted, ImportReceiptFailed, ImportReceiptUnknown, ImportReceiptInterrupted:
	default:
		return fmt.Errorf("%w: 无效的导入回执状态", ErrInvalid)
	}
	detail = truncateErr(s.sanitizeText(detail))
	res, err := s.db.Exec(
		`UPDATE import_receipts SET status=?, account_id=?, detail=?, updated_at=?
		 WHERE actor_key=? AND client_batch_id=? AND item_index=?`,
		status, strings.TrimSpace(accountID), detail, s.now().Unix(), actorKey, batchID, index,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetImportBatch returns the actor-scoped reconciliation receipts for batchID.
func (s *Store) GetImportBatch(actorKey, batchID string) ([]ImportReceiptItem, error) {
	actorKey = strings.TrimSpace(actorKey)
	batchID = strings.TrimSpace(batchID)
	if actorKey == "" || batchID == "" {
		return nil, ErrInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	items, err := loadImportBatchTx(tx, actorKey, batchID)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNotFound
	}
	return items, nil
}

// PruneImportReceipts deletes finalized batches whose latest update is older
// than retentionSeconds (typically 7 days). Batches that still have pending
// items are preserved.
func (s *Store) PruneImportReceipts(retentionSeconds int64) (int64, error) {
	if retentionSeconds <= 0 {
		retentionSeconds = 7 * 86400
	}
	cutoff := s.now().Unix() - retentionSeconds
	res, err := s.db.Exec(
		`DELETE FROM import_receipts
		 WHERE (actor_key, client_batch_id) IN (
		   SELECT actor_key, client_batch_id FROM import_receipts
		   GROUP BY actor_key, client_batch_id
		   HAVING SUM(CASE WHEN status='pending' THEN 1 ELSE 0 END) = 0
		      AND MAX(updated_at) <= ?
		 )`, cutoff,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func loadImportBatchTx(tx *sql.Tx, actorKey, batchID string) ([]ImportReceiptItem, error) {
	rows, err := tx.Query(
		`SELECT item_index, status, account_id, detail, created_at, updated_at
		 FROM import_receipts
		 WHERE actor_key=? AND client_batch_id=?
		 ORDER BY item_index ASC`, actorKey, batchID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImportReceiptItem
	for rows.Next() {
		var it ImportReceiptItem
		var created, updated int64
		if err := rows.Scan(&it.ItemIndex, &it.Status, &it.AccountID, &it.Detail, &created, &updated); err != nil {
			return nil, err
		}
		it.CreatedAt = FormatTime(created)
		it.UpdatedAt = FormatTime(updated)
		out = append(out, it)
	}
	return out, rows.Err()
}

// SettleImportBatch closes a batch that will not receive more results.
func (s *Store) SettleImportBatch(actorKey, batchID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := closeInterruptedImports(tx, strings.TrimSpace(actorKey), strings.TrimSpace(batchID), s.now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// closeInterruptedImports settles one batch, or with an empty batch ID every
// batch left open by a server that stopped.
// Entries run in order, so only those up to the first one after the last
// recorded result can have been in progress. Later entries never started.
func closeInterruptedImports(tx *sql.Tx, actorKey, batchID string, now int64) error {
	_, err := tx.Exec(`WITH done AS (
		SELECT actor_key a, client_batch_id b, coalesce(max(item_index) FILTER (WHERE status<>'pending'),-1)+1 AS last
		FROM import_receipts WHERE ?1='' OR client_batch_id=?1 AND actor_key=?2 GROUP BY 1,2)
	UPDATE import_receipts SET updated_at=?3,
		status=CASE WHEN item_index<=last THEN 'interrupted' ELSE 'unknown' END,
		detail=CASE WHEN item_index<=last THEN '服务中断，请在账号列表核对' ELSE '服务中断，未处理' END
	FROM done WHERE status='pending' AND actor_key=a AND client_batch_id=b`, batchID, actorKey, now)
	return err
}
