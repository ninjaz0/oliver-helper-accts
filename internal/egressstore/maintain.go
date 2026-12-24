package egressstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Maintain enforces the retention window, ends sessions of devices that may no
// longer report and erases deleted users. Reads apply the same limits on their
// own, so nothing expired is visible while this is behind. Work is split into
// short transactions to let samples through.
func (s *Store) Maintain(ctx context.Context) error {
	return errors.Join(
		s.endInactive(ctx),
		s.findDeletedTenants(ctx),
		s.erase(ctx),
		s.expire(ctx),
		s.expireLookups(ctx),
		s.compact(ctx),
	)
}

// batches runs one until it reports less than a full batch.
func (s *Store) batches(ctx context.Context, one func(ctx context.Context) (int64, error)) error {
	for {
		select {
		case <-s.stop:
			return nil
		default:
		}
		step, cancel := context.WithTimeout(ctx, maintainTimeout)
		n, err := one(step)
		cancel()
		if err != nil || n < maintainBatch {
			return err
		}
	}
}

func (s *Store) exec(query string, args ...any) func(context.Context) (int64, error) {
	return func(ctx context.Context) (n int64, err error) {
		err = s.write(ctx, func(tx *sql.Tx) error {
			res, err := tx.Exec(query, args...)
			if err == nil {
				n, err = res.RowsAffected()
			}
			return err
		})
		return n, err
	}
}

// endInactive catches sign-outs that could not be recorded when they happened.
func (s *Store) endInactive(ctx context.Context) error {
	if s.cfg.Active == nil {
		return nil
	}
	after := int64(0)
	return s.batches(ctx, func(ctx context.Context) (int64, error) {
		rows, err := s.db.QueryContext(ctx, "SELECT id, device_id FROM device WHERE session_id <> '' AND id > ? ORDER BY id LIMIT ?", after, maintainBatch)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&after, &id); err != nil {
				return 0, err
			}
			ids = append(ids, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(ids) == 0 {
			return 0, err
		}
		active, err := s.cfg.Active(ctx, ids)
		if err != nil {
			return 0, err
		}
		return int64(len(ids)), s.write(ctx, func(tx *sql.Tx) error {
			for _, id := range ids {
				if active[id] {
					continue
				}
				d, err := load(tx, id)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err == nil {
					err = s.end(tx, d, false)
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
	})
}

// EraseTenant hides the history of a user at once and removes it in the
// background. An interrupted removal continues after a restart.
func (s *Store) EraseTenant(ctx context.Context, tenantID string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRow("UPDATE tenant SET erasing = 1, revision = revision + 1 WHERE tenant_id = ? RETURNING id", tenantID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		// Sessions end without a trace, their records are about to go.
		for _, q := range []string{
			"UPDATE head SET live = 0, miss_at = NULL WHERE device IN (SELECT id FROM device WHERE tenant = ?)",
			"UPDATE device SET session_id = '' WHERE tenant = ?",
		} {
			if err == nil {
				_, err = tx.Exec(q, id)
			}
		}
		return err
	})
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return err
}

func (s *Store) findDeletedTenants(ctx context.Context) error {
	if s.cfg.MissingTenants == nil {
		return nil
	}
	after := int64(0)
	return s.batches(ctx, func(ctx context.Context) (int64, error) {
		rows, err := s.db.QueryContext(ctx, "SELECT id, tenant_id FROM tenant WHERE erasing = 0 AND id > ? ORDER BY id LIMIT ?", after, maintainBatch)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&after, &id); err != nil {
				return 0, err
			}
			ids = append(ids, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(ids) == 0 {
			return 0, err
		}
		gone, err := s.cfg.MissingTenants(ctx, ids)
		if err != nil {
			return 0, err
		}
		for _, id := range gone {
			if err := s.EraseTenant(ctx, id); err != nil {
				return 0, err
			}
		}
		return int64(len(ids)), nil
	})
}

func (s *Store) erase(ctx context.Context) error {
	erasing, err := column[int64](s.db, "SELECT id FROM tenant WHERE erasing = 1")
	if err != nil {
		return err
	}
	for _, id := range erasing {
		for _, q := range []string{
			"DELETE FROM span WHERE id IN (SELECT id FROM span WHERE tenant = ? LIMIT ?)",
			"DELETE FROM head WHERE device IN (SELECT device FROM head h JOIN device d ON d.id = h.device WHERE d.tenant = ? LIMIT ?)",
			"DELETE FROM device WHERE id IN (SELECT id FROM device WHERE tenant = ? LIMIT ?)",
		} {
			if err := s.batches(ctx, s.exec(q, id, maintainBatch)); err != nil {
				return err
			}
		}
		// Only drop the marker once nothing is left behind it.
		if _, err := s.exec(`DELETE FROM tenant WHERE id = ?1 AND NOT EXISTS (SELECT 1 FROM span WHERE tenant = ?1)
			AND NOT EXISTS (SELECT 1 FROM device WHERE tenant = ?1)`, id)(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) expire(ctx context.Context) error {
	cutoff := s.Now().Add(-Retention).UnixMilli()
	// Anything that would still be visible stays: an address last seen at the
	// cutoff does, a gap that ended then does not.
	expired := "open = 0 AND (end_at < ?1 OR end_at = ?1 AND kind = 'gap')"
	if err := s.batches(ctx, func(ctx context.Context) (n int64, err error) {
		err = s.write(ctx, func(tx *sql.Tx) error {
			ids := "SELECT id FROM span WHERE " + expired + " ORDER BY end_at LIMIT ?2"
			if _, err := tx.Exec("UPDATE tenant SET revision = revision + 1 WHERE id IN (SELECT tenant FROM span WHERE id IN ("+ids+"))", cutoff, maintainBatch); err != nil {
				return err
			}
			res, err := tx.Exec("DELETE FROM span WHERE id IN ("+ids+")", cutoff, maintainBatch)
			if err == nil {
				n, err = res.RowsAffected()
			}
			return err
		})
		return n, err
	}); err != nil {
		return err
	}
	// The start of a record that reaches into the window is older than what may
	// be kept. Forget it, but remember that it was not the real start.
	after := int64(0)
	if err := s.batches(ctx, func(ctx context.Context) (n int64, err error) {
		err = s.write(ctx, func(tx *sql.Tx) error {
			ids, err := column[int64](tx, "SELECT id FROM device WHERE id > ? ORDER BY id LIMIT ?", after, maintainBatch)
			if err != nil || len(ids) == 0 {
				return err
			}
			n = int64(len(ids))
			_, err = tx.Exec(`UPDATE span SET start_at = ?1, clipped = 1 WHERE id IN (
				SELECT (SELECT x.id FROM span x WHERE x.device = d.id AND x.family = f.family AND x.start_at < ?1
					ORDER BY x.start_at DESC, x.id DESC LIMIT 1)
				FROM device d JOIN (SELECT 4 AS family UNION ALL SELECT 6) f WHERE d.id BETWEEN ?2 AND ?3)
				AND (end_at IS NULL OR end_at >= ?1)`,
				cutoff, ids[0], ids[len(ids)-1])
			after = ids[len(ids)-1]
			return err
		})
		return n, err
	}); err != nil {
		return err
	}
	// Devices and users without any record or session leave no trace.
	for _, q := range []string{
		`DELETE FROM head WHERE device IN (SELECT id FROM device d WHERE d.session_id = '' AND EXISTS (SELECT 1 FROM head WHERE device = d.id)
			AND NOT EXISTS (SELECT 1 FROM span WHERE device = d.id) LIMIT ?)`,
		`DELETE FROM device WHERE id IN (SELECT id FROM device d WHERE d.session_id = '' AND NOT EXISTS (SELECT 1 FROM head WHERE device = d.id)
			AND NOT EXISTS (SELECT 1 FROM span WHERE device = d.id) LIMIT ?)`,
		`DELETE FROM tenant WHERE id IN (SELECT id FROM tenant t WHERE t.erasing = 0 AND NOT EXISTS (SELECT 1 FROM device WHERE tenant = t.id) LIMIT ?)`,
	} {
		if err := s.batches(ctx, s.exec(q, maintainBatch)); err != nil {
			return err
		}
	}
	return nil
}

// compact returns freed pages and empties the write-ahead log, which would
// otherwise keep copies of removed rows. Freed content is already overwritten
// (secure_delete).
func (s *Store) compact(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "PRAGMA incremental_vacuum(4000)")
	if err != nil {
		return fmt.Errorf("PRAGMA incremental_vacuum(4000): %w", err)
	}
	for rows.Next() {
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("PRAGMA incremental_vacuum(4000): %w", err)
	}
	var busy, logPages, checkpointed int
	if err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logPages, &checkpointed); err != nil {
		return fmt.Errorf("PRAGMA wal_checkpoint(TRUNCATE): %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("PRAGMA wal_checkpoint(TRUNCATE): busy (%d/%d pages checkpointed)", checkpointed, logPages)
	}
	return nil
}
