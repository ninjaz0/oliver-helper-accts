package usagestore

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

const (
	defaultBatchLimit = 500
	maxErasureRounds  = 1000
	tombstonePending  = "pending"
	tombstoneDone     = "done"
)

func batchOrDefault(n int) int {
	if n <= 0 {
		return defaultBatchLimit
	}
	return n
}

// PruneOldEvents deletes up to batchLimit raw events older than the 90-day
// retention. Because the accept window (45d) is shorter than retention, a
// pruned event can never be re-accepted and double counted.
func (s *Store) PruneOldEvents(batchLimit int) (int64, error) {
	cutoff := s.Now().UnixMilli() - retentionMs
	res, err := s.db.Exec("DELETE FROM usage_event WHERE rowid IN (SELECT rowid FROM usage_event WHERE logged_ms < ? LIMIT ?)",
		cutoff, batchOrDefault(batchLimit))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// hourlyArchiveCutoff is local midnight (platform timezone) of the day 13
// months ago, so only whole local days leave usage_hourly.
func (s *Store) hourlyArchiveCutoff() int64 {
	t := s.Now().In(s.platformLoc).AddDate(0, -usage.HourlyRetentionMonths, 0)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, s.platformLoc).Unix()
}

// ArchiveOldHourly atomically moves up to batchLimit hour buckets older than
// 13 months into platform-timezone local-day archive rows. Totals across
// usage_hourly + usage_day_archive are preserved exactly.
func (s *Store) ArchiveOldHourly(batchLimit int) (int64, error) {
	cutoff := s.hourlyArchiveCutoff()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT rowid, tenant_id, hour_utc, account_id, device_id, model, quality,
		event_count, inp, cached, cache_write, outp, reasoning
		FROM usage_hourly WHERE hour_utc < ? ORDER BY hour_utc LIMIT ?`, cutoff, batchOrDefault(batchLimit))
	if err != nil {
		return 0, err
	}
	type dayKey struct {
		tenantID, date, accountID, deviceID, model string
		quality                                    int
	}
	days := map[dayKey]*tokenSums{}
	var rowids []int64
	for rows.Next() {
		var rowid, hour int64
		var k dayKey
		var v tokenSums
		if err := rows.Scan(&rowid, &k.tenantID, &hour, &k.accountID, &k.deviceID, &k.model, &k.quality,
			&v.n, &v.inp, &v.cached, &v.cacheWrite, &v.outp, &v.reasoning); err != nil {
			rows.Close()
			return 0, err
		}
		k.date = time.Unix(hour, 0).In(s.platformLoc).Format("2006-01-02")
		d := days[k]
		if d == nil {
			d = &tokenSums{}
			days[k] = d
		}
		d.add(v, 1)
		rowids = append(rowids, rowid)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(rowids) == 0 {
		return 0, nil
	}
	for k, v := range days {
		if _, err := tx.Exec(`INSERT INTO usage_day_archive(tenant_id, local_date, timezone, account_id, device_id, model, quality,
			event_count, inp, cached, cache_write, outp, reasoning) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(tenant_id, local_date, timezone, account_id, device_id, model, quality) DO UPDATE SET
			event_count = event_count + excluded.event_count, inp = inp + excluded.inp, cached = cached + excluded.cached,
			cache_write = cache_write + excluded.cache_write, outp = outp + excluded.outp, reasoning = reasoning + excluded.reasoning`,
			k.tenantID, k.date, s.platformTZ, k.accountID, k.deviceID, k.model, k.quality,
			v.n, v.inp, v.cached, v.cacheWrite, v.outp, v.reasoning); err != nil {
			return 0, err
		}
	}
	del, err := tx.Prepare("DELETE FROM usage_hourly WHERE rowid = ?")
	if err != nil {
		return 0, err
	}
	defer del.Close()
	for _, id := range rowids {
		if _, err := del.Exec(id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for k := range days {
		s.badgeCache.Delete(k.tenantID)
	}
	return int64(len(rowids)), nil
}

// ErasureRequest describes the tombstone recorded by RequestTenantErasure.
type ErasureRequest struct {
	// ErasedBeforeMs is the immutable cutoff: history logged at or before it
	// is erased and late replays of it are rejected.
	ErasedBeforeMs int64
	// AlreadyPending is true when an unfinished erasure already existed; its
	// original cutoff is kept so a retried request never advances it.
	AlreadyPending bool
}

// HasTenantData reports whether usage.db holds any row for tenantID
// (including an erasure tombstone).
func (s *Store) HasTenantData(tenantID string) (bool, error) {
	if strings.TrimSpace(tenantID) == "" {
		return false, ErrTenantRequired
	}
	var found int
	err := s.db.QueryRow(`SELECT
		EXISTS(SELECT 1 FROM usage_event WHERE tenant_id = ?1) OR
		EXISTS(SELECT 1 FROM usage_hourly WHERE tenant_id = ?1) OR
		EXISTS(SELECT 1 FROM usage_day_archive WHERE tenant_id = ?1) OR
		EXISTS(SELECT 1 FROM budget_rollup WHERE tenant_id = ?1) OR
		EXISTS(SELECT 1 FROM budget_coverage WHERE tenant_id = ?1) OR
		EXISTS(SELECT 1 FROM usage_device_status WHERE tenant_id = ?1) OR
		EXISTS(SELECT 1 FROM quota_history WHERE tenant_id = ?1) OR
		EXISTS(SELECT 1 FROM tenant_erasure_tombstones WHERE tenant_id = ?1)`, tenantID).Scan(&found)
	if err != nil {
		return false, err
	}
	return found != 0, nil
}

// RequestTenantErasure records an erasure tombstone for tenantID (erasing all
// usage history up to now and rejecting late-arriving events logged at or
// before that instant). The deletion itself runs asynchronously in the
// background maintenance loop (ProcessTenantErasures). While an erasure is
// still pending, repeated requests keep its original cutoff.
func (s *Store) RequestTenantErasure(tenantID string) (ErasureRequest, error) {
	if strings.TrimSpace(tenantID) == "" {
		return ErasureRequest{}, ErrTenantRequired
	}
	now := s.Now()
	tx, err := s.db.Begin()
	if err != nil {
		return ErasureRequest{}, err
	}
	defer tx.Rollback()
	var before int64
	var status string
	err = tx.QueryRow("SELECT erased_before_ms, status FROM tenant_erasure_tombstones WHERE tenant_id = ?", tenantID).Scan(&before, &status)
	switch {
	case err == nil && status == tombstonePending:
		if err := tx.Commit(); err != nil {
			return ErasureRequest{}, err
		}
		s.wakeErasures()
		return ErasureRequest{ErasedBeforeMs: before, AlreadyPending: true}, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return ErasureRequest{}, err
	}
	// The cutoff never moves backwards (a skewed clock must not resurrect
	// late replays a previous erasure already blocked).
	cutoff := max(now.UnixMilli(), before)
	if _, err := tx.Exec(`INSERT INTO tenant_erasure_tombstones(tenant_id, erased_before_ms, status, updated_at) VALUES(?,?,?,?)
		ON CONFLICT(tenant_id) DO UPDATE SET erased_before_ms = excluded.erased_before_ms,
		status = excluded.status, updated_at = excluded.updated_at`,
		tenantID, cutoff, tombstonePending, now.Unix()); err != nil {
		return ErasureRequest{}, err
	}
	if err := bumpBudgetRevision(tx, tenantID); err != nil {
		return ErasureRequest{}, err
	}
	if _, err := tx.Exec(`INSERT INTO budget_probe_floor(account_id,through_ms)
		SELECT DISTINCT account_id, ?2 FROM usage_event WHERE tenant_id=?1 AND logged_ms<=?2
		ON CONFLICT(account_id) DO UPDATE SET through_ms=max(through_ms,excluded.through_ms)`, tenantID, cutoff); err != nil {
		return ErasureRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return ErasureRequest{}, err
	}
	s.forecasts.forget(tenantID)
	s.wakeErasures()
	return ErasureRequest{ErasedBeforeMs: cutoff}, nil
}

// ProcessTenantErasures deletes erased tenants' history in short batches and
// marks a tombstone done once nothing remains. It returns how many tombstones
// were completed. The tombstone itself is kept to reject late replays.
func (s *Store) ProcessTenantErasures(batchLimit int) (int, error) {
	limit := batchOrDefault(batchLimit)
	type tomb struct {
		tenantID string
		before   int64
	}
	rows, err := s.db.Query("SELECT tenant_id, erased_before_ms FROM tenant_erasure_tombstones WHERE status = ? ORDER BY updated_at", tombstonePending)
	if err != nil {
		return 0, err
	}
	var pending []tomb
	for rows.Next() {
		var t tomb
		if err := rows.Scan(&t.tenantID, &t.before); err != nil {
			rows.Close()
			return 0, err
		}
		pending = append(pending, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	done := 0
	var firstErr error
	for _, t := range pending {
		finished := false
		for round := 0; round < maxErasureRounds && !finished; round++ {
			if s.isStopping() {
				return done, firstErr
			}
			n, err := s.eraseTenantBatch(t.tenantID, t.before, limit)
			if err != nil {
				firstErr = errors.Join(firstErr, err)
				break
			}
			if n == 0 {
				fin, err := s.finishTenantErasure(t.tenantID, t.before)
				if err != nil {
					firstErr = errors.Join(firstErr, err)
					break
				}
				finished = fin
			}
		}
		if finished {
			done++
		}
	}
	return done, firstErr
}

// erasureCutoffHour is the UTC hour bucket containing the erasure instant.
// Buckets strictly before it hold only erased events; the cutoff bucket may
// also hold events logged after the instant and is rebuilt, never wiped.
func erasureCutoffHour(beforeMs int64) int64 { return (beforeMs / 3_600_000) * 3600 }

// eraseTenantBatch deletes up to limit rows per table in one transaction and
// returns how many rows it removed. It never touches data logged after
// beforeMs: the hour bucket containing beforeMs is left to
// finishTenantErasure, and archived days are only removed once they ended.
func (s *Store) eraseTenantBatch(tenantID string, beforeMs int64, limit int) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	beforeSec := beforeMs / 1000
	stmts := []struct {
		q    string
		args []any
	}{
		{"DELETE FROM usage_event WHERE rowid IN (SELECT rowid FROM usage_event WHERE tenant_id = ? AND logged_ms <= ? LIMIT ?)",
			[]any{tenantID, beforeMs, limit}},
		{"DELETE FROM budget_rollup WHERE rowid IN (SELECT rowid FROM budget_rollup WHERE tenant_id = ? AND last_ms <= ? LIMIT ?)",
			[]any{tenantID, beforeMs, limit}},
		{"DELETE FROM budget_boundary WHERE rowid IN (SELECT rowid FROM budget_boundary WHERE tenant_id = ? AND at_ms <= ? LIMIT ?)",
			[]any{tenantID, beforeMs, limit}},
		{"DELETE FROM budget_coverage WHERE rowid IN (SELECT rowid FROM budget_coverage WHERE tenant_id = ? AND at_ms <= ? LIMIT ?)",
			[]any{tenantID, beforeMs, limit}},
		{"DELETE FROM usage_hourly WHERE rowid IN (SELECT rowid FROM usage_hourly WHERE tenant_id = ? AND hour_utc < ? LIMIT ?)",
			[]any{tenantID, erasureCutoffHour(beforeMs), limit}},
		{"DELETE FROM usage_device_status WHERE rowid IN (SELECT rowid FROM usage_device_status WHERE tenant_id = ? AND updated_at <= ? LIMIT ?)",
			[]any{tenantID, beforeSec, limit}},
		{"DELETE FROM grant_activity_log WHERE id IN (SELECT id FROM grant_activity_log WHERE tenant_id = ? AND at_ms <= ? LIMIT ?)",
			[]any{tenantID, beforeMs, limit}},
		{`DELETE FROM quota_history WHERE (account_id, window_seconds, from_at) IN
			(SELECT account_id, window_seconds, from_at FROM quota_history WHERE tenant_id = ? AND from_at <= ? LIMIT ?)`,
			[]any{tenantID, beforeSec, limit}},
	}
	// Archived local days, per stored timezone: a day is erased only when it
	// ended at or before the erasure instant, i.e. its local date is strictly
	// before the local date of beforeMs in that timezone.
	tzRows, err := tx.Query("SELECT DISTINCT timezone FROM usage_day_archive WHERE tenant_id = ?", tenantID)
	if err != nil {
		return 0, err
	}
	var zones []string
	for tzRows.Next() {
		var tz string
		if err := tzRows.Scan(&tz); err != nil {
			tzRows.Close()
			return 0, err
		}
		zones = append(zones, tz)
	}
	if err := tzRows.Err(); err != nil {
		tzRows.Close()
		return 0, err
	}
	tzRows.Close()
	for _, tz := range zones {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			loc = time.UTC
		}
		localDate := time.UnixMilli(beforeMs).In(loc).Format("2006-01-02")
		stmts = append(stmts, struct {
			q    string
			args []any
		}{"DELETE FROM usage_day_archive WHERE rowid IN (SELECT rowid FROM usage_day_archive WHERE tenant_id = ? AND timezone = ? AND local_date < ? LIMIT ?)",
			[]any{tenantID, tz, localDate, limit}})
	}
	var total int64
	for _, st := range stmts {
		res, err := tx.Exec(st.q, st.args...)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, tx.Commit()
}

// finishTenantErasure atomically rebuilds the cutoff hour bucket from the
// surviving (post-erasure) events and marks the tombstone done. It returns
// false without changes when erased events are still present or the
// tombstone was superseded.
func (s *Store) finishTenantErasure(tenantID string, beforeMs int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var remaining int
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM usage_event WHERE tenant_id = ? AND logged_ms <= ?)", tenantID, beforeMs).Scan(&remaining); err != nil {
		return false, err
	}
	if remaining != 0 {
		return false, nil
	}
	var status string
	err = tx.QueryRow("SELECT status FROM tenant_erasure_tombstones WHERE tenant_id = ? AND erased_before_ms = ?", tenantID, beforeMs).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && status != tombstonePending) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	hour := erasureCutoffHour(beforeMs)
	if _, err := tx.Exec("DELETE FROM usage_hourly WHERE tenant_id = ? AND hour_utc = ?", tenantID, hour); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO usage_hourly(tenant_id, hour_utc, account_id, device_id, model, quality,
		event_count, inp, cached, cache_write, outp, reasoning)
		SELECT tenant_id, hour_utc, account_id, CASE WHEN device_conflict = 1 THEN ? ELSE device_id END AS dev, model, quality,
			COUNT(*), SUM(inp), SUM(cached), SUM(cache_write), SUM(outp), SUM(reasoning)
		FROM usage_event WHERE tenant_id = ? AND hour_utc = ?
		GROUP BY account_id, dev, model, quality`, usage.ConflictDeviceID, tenantID, hour); err != nil {
		return false, err
	}
	if _, err := tx.Exec("UPDATE tenant_erasure_tombstones SET status = ?, updated_at = ? WHERE tenant_id = ? AND erased_before_ms = ?",
		tombstoneDone, s.Now().Unix(), tenantID, beforeMs); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.badgeCache.Delete(tenantID)
	return true, nil
}
