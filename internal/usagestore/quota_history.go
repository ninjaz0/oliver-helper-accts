package usagestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
)

const (
	quotaHistoryDays = 35 // the page shows 30
	// Without a reading for longer than this nothing is known, as quotaShown of
	// internal/store and GAP of web/quota-chart.js.
	quotaGap = 45 * 60
	// OpenAI's reset times of one window differ a little.
	quotaResetSlack = 5 * 60
	quotaClockSlack = 60
)

// QuotaReading is what one check found out about an account.
type QuotaReading struct {
	AccountID string
	TenantID  string // who had the account to himself, empty for one of a pool
	At        int64  // unix seconds
	StartedAt int64  // start of this assignment, zero for a pool
	Windows   []QuotaWindow
}

// QuotaWindow tells how much of a limit was left. ResetAt is 0 if unknown.
type QuotaWindow struct {
	Seconds   int64
	Remaining float64
	ResetAt   int64
}

// Reading is what the history keeps of a sample.
func (q QuotaSample) Reading() QuotaReading {
	r := QuotaReading{AccountID: q.AccountID, At: q.SampledAt}
	add := func(used *float64, seconds, reset *int64) {
		if used == nil || seconds == nil || *seconds <= 0 {
			return
		}
		w := QuotaWindow{Seconds: *seconds, Remaining: min(100, max(0, 100-*used))}
		if reset != nil {
			w.ResetAt = *reset
		}
		r.Windows = append(r.Windows, w)
	}
	add(q.PrimaryPercent, q.PrimaryWindowSeconds, q.PrimaryResetAt)
	add(q.SecondaryPercent, q.SecondaryWindowSeconds, q.SecondaryResetAt)
	return r
}

// QuotaSeries is the history of one window, oldest first. A row is from, to,
// remaining and reset: that much was left at every reading in between.
type QuotaSeries struct {
	Seconds int64        `json:"seconds"`
	Rows    [][4]float64 `json:"rows"`
}

type quotaRow struct {
	account, tenant string
	seconds         int64
	from, to        int64
	remaining       float64
	reset           int64
}

// extend takes a later reading in if it says the same.
func (r *quotaRow) extend(next quotaRow) bool {
	if r.account != next.account || r.seconds != next.seconds || r.tenant != next.tenant || r.remaining != next.remaining || next.from-r.to > quotaGap {
		return false
	}
	if r.reset != 0 && next.reset != 0 {
		moved := next.reset - r.reset
		// The reset of a window that nobody has begun moves on with the time.
		idle := r.remaining == 100 && moved > 0 && moved <= next.to-r.to+quotaResetSlack
		if !idle && (moved < -quotaResetSlack || moved > quotaResetSlack) {
			return false
		}
	}
	r.to = next.to
	if next.reset != 0 {
		r.reset = next.reset
	}
	return true
}

// EnqueueQuotaReading queues a reading for the background writer. It never
// blocks; it returns false when the queue is full or the store is closed.
func (s *Store) EnqueueQuotaReading(r QuotaReading) bool {
	if s == nil || s.closed.Load() {
		return false
	}
	select {
	case s.readingCh <- r:
		return true
	default:
		return false
	}
}

// RecordQuotaReading stores a reading at once.
func (s *Store) RecordQuotaReading(r QuotaReading) error {
	if strings.TrimSpace(r.AccountID) == "" || r.At <= 0 {
		return errors.New("usagestore: quota reading requires account and time")
	}
	for _, w := range r.Windows {
		if w.Seconds <= 0 || math.IsNaN(w.Remaining) || w.Remaining < 0 || w.Remaining > 100 {
			return errors.New("usagestore: invalid quota window")
		}
	}
	if err := s.writeHistory(context.Background(), func(tx *sql.Tx) error { return s.recordReadingTx(tx, r) }); err != nil {
		return err
	}
	s.updateForecast(r)
	return nil
}

func (s *Store) recordReadingTx(tx *sql.Tx, r QuotaReading) error {
	now := s.Now().Unix()
	at := min(r.At, now)
	var erased int64
	if r.TenantID != "" {
		err := tx.QueryRow("SELECT erased_before_ms FROM tenant_erasure_tombstones WHERE tenant_id=?", r.TenantID).Scan(&erased)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if at*1000 <= erased {
			return nil
		}
	}
	separateThrough := max(erased/1000, r.StartedAt-1)
	for _, w := range r.Windows {
		row := quotaRow{account: r.AccountID, tenant: r.TenantID, seconds: w.Seconds, from: at, to: at, remaining: w.Remaining, reset: w.ResetAt}
		if err := recordQuotaRow(tx, row, now, separateThrough); err != nil {
			return err
		}
	}
	return nil
}

// writeHistory runs a transaction for the chart. A chart can miss a reading, so
// it does not tie up the ledger's only connection for its full busy timeout
// when another process holds the write lock.
func (s *Store) writeHistory(ctx context.Context, fn func(*sql.Tx) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), "PRAGMA busy_timeout=5000")
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func recordQuotaRow(tx *sql.Tx, next quotaRow, now, separateThrough int64) error {
	last := quotaRow{account: next.account, seconds: next.seconds}
	latest := func() error {
		return tx.QueryRow(`SELECT from_at,to_at,remaining,reset_at,tenant_id FROM quota_history
			WHERE account_id=? AND window_seconds=? ORDER BY from_at DESC LIMIT 1`, last.account, last.seconds).
			Scan(&last.from, &last.to, &last.remaining, &last.reset, &last.tenant)
	}
	err := latest()
	if err == nil && last.to > now+quotaClockSlack {
		// The clock was ahead and has been set right. Otherwise nothing would be
		// recorded until it is that late again.
		if _, err := tx.Exec(`DELETE FROM quota_history WHERE account_id=? AND window_seconds=? AND from_at>=?`, next.account, next.seconds, next.from); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE quota_history SET to_at=? WHERE account_id=? AND window_seconds=? AND to_at>=?`, next.from-1, next.account, next.seconds, next.from); err != nil {
			return err
		}
		err = latest()
	}
	return mergeQuotaRow(tx, last, next, separateThrough, err)
}

// mergeQuotaRow adds a reading after the row before it. err says whether there
// is such a row.
func mergeQuotaRow(tx *sql.Tx, last, next quotaRow, separateThrough int64, err error) error {
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case next.from <= last.to:
		return nil // the same reading again, or an older one that came late
	// Never extend a row subject to erasure or from an earlier assignment,
	// even if the same person got the same card back with unchanged quota.
	case last.from > separateThrough && last.extend(next):
		_, err := tx.Exec(`UPDATE quota_history SET to_at=?,reset_at=? WHERE account_id=? AND window_seconds=? AND from_at=?`,
			last.to, last.reset, last.account, last.seconds, last.from)
		return err
	}
	return insertQuotaRow(tx, next)
}

func insertQuotaRow(tx *sql.Tx, r quotaRow) error {
	_, err := tx.Exec(`INSERT INTO quota_history(account_id,window_seconds,from_at,to_at,remaining,reset_at,tenant_id) VALUES(?,?,?,?,?,?,?)`,
		r.account, r.seconds, r.from, r.to, r.remaining, r.reset, r.tenant)
	return err
}

// QuotaHistory returns what was recorded about an account between two moments.
// Platform admins only.
func (s *Store) QuotaHistory(accountID string, from, to int64) ([]QuotaSeries, error) {
	if strings.TrimSpace(accountID) == "" {
		return nil, fmt.Errorf("%w: account id is required", ErrInvalidFilter)
	}
	rows, err := s.db.Query(`SELECT window_seconds,from_at,to_at,remaining,reset_at FROM quota_history
		WHERE account_id=? AND to_at>=? AND from_at<? ORDER BY window_seconds,from_at`, accountID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Bound the chart, not the ledger. Quarter-hour boundaries also align
	// with local midnight for daily lows. No bucket can hide a 45-minute gap.
	width := int64(60)
	if to-from > 7*86400 {
		width = 900
	} else if to-from > 86400 {
		width = 300
	}
	out := []QuotaSeries{}
	var bucket [][4]float64
	flush := func() {
		if len(bucket) == 0 {
			return
		}
		last := &out[len(out)-1]
		if len(bucket) <= 4 {
			last.Rows = append(last.Rows, bucket...)
		} else {
			low, high := 0, 0
			for i, r := range bucket {
				if r[2] < bucket[low][2] {
					low = i
				}
				if r[2] > bucket[high][2] {
					high = i
				}
			}
			for i, r := range bucket {
				if i == 0 || i == low || i == high || i == len(bucket)-1 {
					last.Rows = append(last.Rows, r)
				}
			}
		}
		bucket = bucket[:0]
	}
	for rows.Next() {
		var seconds int64
		var r [4]float64
		if err := rows.Scan(&seconds, &r[0], &r[1], &r[2], &r[3]); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Seconds != seconds {
			flush()
			out = append(out, QuotaSeries{Seconds: seconds})
		} else if len(bucket) > 0 && int64(bucket[0][0])/width != int64(r[0])/width {
			flush()
		}
		bucket = append(bucket, r)
	}
	flush()
	return out, rows.Err()
}

// pruneQuotaHistory drops what is too old, and all about accounts and users
// that have been deleted.
func (s *Store) pruneQuotaHistory(ctx context.Context) error {
	cutoff := s.Now().Unix() - quotaHistoryDays*86400
	if _, err := s.db.Exec("DELETE FROM quota_history WHERE to_at<?", cutoff); err != nil {
		return err
	}
	// An earlier server that erased a customer's use did not know this table.
	if _, err := s.db.Exec(`DELETE FROM quota_history WHERE tenant_id IN (SELECT tenant_id FROM tenant_erasure_tombstones)
		AND from_at*1000<=(SELECT erased_before_ms FROM tenant_erasure_tombstones t WHERE t.tenant_id=quota_history.tenant_id)`); err != nil {
		return err
	}
	// An idle account may have a single interval for months. Trim only
	// after checking erasures against the original start of the interval.
	if _, err := s.db.Exec("UPDATE quota_history SET from_at=?1 WHERE from_at<?1 AND to_at>=?1", cutoff); err != nil {
		return err
	}
	for _, column := range []string{"account_id", "tenant_id"} {
		if s.missing[column] == nil {
			continue
		}
		ids, err := s.quotaNames(column)
		if err != nil || len(ids) == 0 {
			return err
		}
		gone, err := s.missing[column](ctx, ids)
		if err != nil {
			return err
		}
		for _, id := range gone {
			if _, err := s.db.Exec("DELETE FROM quota_history WHERE "+column+"=?", id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) quotaNames(column string) ([]string, error) {
	rows, err := s.db.Query("SELECT DISTINCT " + column + " FROM quota_history WHERE " + column + "<>''")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// probesThrough is the key in meta of the last check that importProbes need not
// look at again.
const probesThrough = "quota_probes_through"

// importProbes adds the checks of pool accounts that the history lacks: those
// from before there was one, those of an earlier server that does not know it,
// and any that could not be recorded at the time. It goes on where it stopped
// before, in steps, and in the order in which the checks were stored. That
// needs no sorting. The rows around a check may be older or newer. One between
// two equal readings counts as the same, because what is left only falls.
func (s *Store) importProbes(ctx context.Context) error {
	var through int64
	// The numbers begin anew if all checks have aged out in the meantime.
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN v<=(SELECT max(rowid) FROM budget_probe) THEN v ELSE 0 END
		FROM (SELECT CAST(v AS INTEGER) AS v FROM meta WHERE k=?)`, probesThrough).Scan(&through)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	exists := map[string]bool{}
	var ahead int64
	for !s.isStopping() && ctx.Err() == nil {
		batch, last, early, err := s.probesAfter(ctx, through)
		if err != nil || last == through {
			return err
		}
		// If the clock is slow at the moment, checks seem to lie ahead. They
		// are looked at again until it is right, and those after them, too.
		if ahead == 0 {
			ahead = early
		}
		done := last
		if ahead > 0 {
			done = ahead - 1
		}
		// accts.db is asked while nothing here is locked.
		if err := s.findAccounts(ctx, batch, exists); err != nil {
			return err
		}
		err = s.writeHistory(ctx, func(tx *sql.Tx) error {
			for _, r := range batch {
				if !exists[r.AccountID] {
					continue
				}
				for _, w := range r.Windows {
					if err := importQuotaRow(tx, quotaRow{account: r.AccountID, seconds: w.Seconds, from: r.At, to: r.At, remaining: w.Remaining, reset: w.ResetAt}); err != nil {
						return err
					}
				}
			}
			_, err := tx.Exec("INSERT INTO meta(k,v) VALUES(?1,CAST(CAST(?2 AS TEXT) AS BLOB)) ON CONFLICT(k) DO UPDATE SET v=excluded.v", probesThrough, done)
			return err
		})
		if err != nil {
			return err
		}
		through = last
	}
	return ctx.Err()
}

// probesAfter returns the next checks that are young enough, the number of the
// last one it has looked at, and that of the first one later than now, or 0.
func (s *Store) probesAfter(ctx context.Context, through int64) (batch []QuotaReading, last, ahead int64, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT rowid,account_id,sampled_at,primary_percent,primary_window_seconds,primary_reset_at,
		secondary_percent,secondary_window_seconds,secondary_reset_at FROM budget_probe WHERE rowid>? ORDER BY rowid LIMIT ?`, through, maintenanceBatch)
	if err != nil {
		return nil, through, 0, err
	}
	defer rows.Close()
	now := s.Now().Unix()
	last = through
	for rows.Next() {
		var q QuotaSample
		if err := rows.Scan(&last, &q.AccountID, &q.SampledAt, &q.PrimaryPercent, &q.PrimaryWindowSeconds, &q.PrimaryResetAt,
			&q.SecondaryPercent, &q.SecondaryWindowSeconds, &q.SecondaryResetAt); err != nil {
			return nil, through, 0, err
		}
		switch {
		case q.SampledAt > now:
			if ahead == 0 {
				ahead = last
			}
		case q.SampledAt >= now-quotaHistoryDays*86400:
			batch = append(batch, q.Reading())
		}
	}
	return batch, last, ahead, rows.Err()
}

// findAccounts notes which accounts of a batch still exist.
func (s *Store) findAccounts(ctx context.Context, batch []QuotaReading, exists map[string]bool) error {
	var ids []string
	for _, r := range batch {
		if _, known := exists[r.AccountID]; !known {
			ids = append(ids, r.AccountID)
			exists[r.AccountID] = true
		}
	}
	missing := s.missing["account_id"]
	if missing == nil || len(ids) == 0 {
		return nil
	}
	gone, err := missing(ctx, ids)
	for _, id := range gone {
		exists[id] = false
	}
	return err
}

// importQuotaRow looks back from an old check, not from the latest reading:
// there may be newer rows already.
func importQuotaRow(tx *sql.Tx, next quotaRow) error {
	last := quotaRow{account: next.account, seconds: next.seconds}
	err := tx.QueryRow(`SELECT from_at,to_at,remaining,reset_at,tenant_id FROM quota_history
		WHERE account_id=? AND window_seconds=? AND from_at<=? ORDER BY from_at DESC LIMIT 1`, next.account, next.seconds, next.from).
		Scan(&last.from, &last.to, &last.remaining, &last.reset, &last.tenant)
	return mergeQuotaRow(tx, last, next, 0, err)
}
