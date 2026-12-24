package usagestore

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"
)

const (
	auxBatchMax     = 128 // per queue
	auxBatchLimit   = 192 // combined quota + activity records per transaction
	maxActionLength = 64
)

// QuotaSample is an upstream quota percentage snapshot taken from an existing
// successful /wham/usage probe. Nil fields mean the window was absent.
type QuotaSample struct {
	AccountID              string
	PlanType               string
	ExtraCredits           bool
	SampledAt              int64 // unix seconds
	PrimaryPercent         *float64
	PrimaryWindowSeconds   *int64
	PrimaryResetAt         *int64
	SecondaryPercent       *float64
	SecondaryWindowSeconds *int64
	SecondaryResetAt       *int64
}

// GrantActivityRecord is an auxiliary (non-authoritative) grant state change.
type GrantActivityRecord struct {
	GrantID   string
	TenantID  string
	DeviceID  string
	AccountID string
	Action    string
	AtMs      int64
}

// EnqueueQuotaSample queues a sample for the background writer. It never
// blocks; it returns false when the queue is full or the store is closed.
func (s *Store) EnqueueQuotaSample(sample QuotaSample) bool {
	if s == nil || s.closed.Load() {
		return false
	}
	select {
	case s.quotaCh <- sample:
		return true
	default:
		return false
	}
}

// EnqueueGrantActivity queues an activity record for the background writer.
// It never blocks; it returns false when the queue is full or the store is closed.
func (s *Store) EnqueueGrantActivity(ev GrantActivityRecord) bool {
	if s == nil || s.closed.Load() {
		return false
	}
	select {
	case s.activityCh <- ev:
		return true
	default:
		return false
	}
}

// RecordQuotaSample synchronously stores a quota sample.
func (s *Store) RecordQuotaSample(sample QuotaSample) error {
	return s.writeAux([]QuotaSample{sample}, nil, true)
}

// RecordGrantActivity synchronously stores an activity record.
func (s *Store) RecordGrantActivity(ev GrantActivityRecord) error {
	return s.writeAux(nil, []GrantActivityRecord{ev}, true)
}

func validPercent(p *float64) bool { return p == nil || (!math.IsNaN(*p) && !math.IsInf(*p, 0)) }

func validateQuota(q QuotaSample) error {
	if strings.TrimSpace(q.AccountID) == "" || q.SampledAt <= 0 {
		return errors.New("usagestore: quota sample requires account and time")
	}
	if !validPercent(q.PrimaryPercent) || !validPercent(q.SecondaryPercent) {
		return errors.New("usagestore: quota percent must be finite")
	}
	return nil
}

func validateActivity(a GrantActivityRecord) error {
	if strings.TrimSpace(a.GrantID) == "" || strings.TrimSpace(a.Action) == "" || len(a.Action) > maxActionLength || a.AtMs <= 0 {
		return errors.New("usagestore: invalid grant activity record")
	}
	return nil
}

// writeAux stores samples and activity records in one transaction. In strict
// mode the first invalid record fails the call; otherwise invalid records are
// skipped so one bad item never drops a background batch.
func (s *Store) writeAux(quotas []QuotaSample, acts []GrantActivityRecord, strict bool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("usagestore: auxiliary writer panic")
		}
	}()
	if len(quotas) == 0 && len(acts) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range quotas {
		if verr := validateQuota(q); verr != nil {
			if strict {
				return verr
			}
			continue
		}
		hour := (q.SampledAt / 3600) * 3600
		// Preserve each probe (including unusable ones). Otherwise a bad
		// reading or intervening plan change would silently join two samples.
		if _, err := tx.Exec(`INSERT INTO budget_probe(account_id,sampled_at,plan,extra,
			primary_percent,primary_window_seconds,primary_reset_at,
			secondary_percent,secondary_window_seconds,secondary_reset_at)
			VALUES(?,?,?,?,?,?,?,?,?,?)`, q.AccountID, q.SampledAt, strings.ToLower(strings.TrimSpace(q.PlanType)), q.ExtraCredits,
			nullF(q.PrimaryPercent), nullI(q.PrimaryWindowSeconds), nullI(q.PrimaryResetAt),
			nullF(q.SecondaryPercent), nullI(q.SecondaryWindowSeconds), nullI(q.SecondaryResetAt)); err != nil {
			return err
		}
		// Keep the latest sample of each account hour.
		if _, err := tx.Exec(`INSERT INTO account_quota_hourly(account_id, hour_utc, sampled_at, primary_percent, primary_window_seconds,
			primary_reset_at, secondary_percent, secondary_window_seconds, secondary_reset_at) VALUES(?,?,?,?,?,?,?,?,?)
			ON CONFLICT(account_id, hour_utc) DO UPDATE SET sampled_at = excluded.sampled_at,
			primary_percent = excluded.primary_percent, primary_window_seconds = excluded.primary_window_seconds,
			primary_reset_at = excluded.primary_reset_at, secondary_percent = excluded.secondary_percent,
			secondary_window_seconds = excluded.secondary_window_seconds, secondary_reset_at = excluded.secondary_reset_at
			WHERE excluded.sampled_at >= account_quota_hourly.sampled_at`,
			q.AccountID, hour, q.SampledAt, nullF(q.PrimaryPercent), nullI(q.PrimaryWindowSeconds), nullI(q.PrimaryResetAt),
			nullF(q.SecondaryPercent), nullI(q.SecondaryWindowSeconds), nullI(q.SecondaryResetAt)); err != nil {
			return err
		}
	}
	for _, a := range acts {
		if verr := validateActivity(a); verr != nil {
			if strict {
				return verr
			}
			continue
		}
		if a.TenantID != "" {
			// Do not resurrect history of an erased tenant.
			var erasedBefore int64
			err := tx.QueryRow("SELECT erased_before_ms FROM tenant_erasure_tombstones WHERE tenant_id = ?", a.TenantID).Scan(&erasedBefore)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if erasedBefore > 0 && a.AtMs <= erasedBefore {
				continue
			}
		}
		if _, err := tx.Exec("INSERT INTO grant_activity_log(grant_id, tenant_id, device_id, account_id, action, at_ms) VALUES(?,?,?,?,?,?)",
			a.GrantID, a.TenantID, a.DeviceID, a.AccountID, a.Action, a.AtMs); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func nullF(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullI(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// takeBatch drains queued records without blocking until the combined batch
// holds auxBatchLimit items (each queue additionally capped at auxBatchMax),
// so one busy queue can never grow a single transaction without bound.
func (s *Store) takeBatch(quotas []QuotaSample, acts []GrantActivityRecord) ([]QuotaSample, []GrantActivityRecord) {
	for len(quotas)+len(acts) < auxBatchLimit {
		progressed := false
		if len(quotas) < auxBatchMax {
			select {
			case q := <-s.quotaCh:
				quotas = append(quotas, q)
				progressed = true
			default:
			}
		}
		if len(acts) < auxBatchMax && len(quotas)+len(acts) < auxBatchLimit {
			select {
			case a := <-s.activityCh:
				acts = append(acts, a)
				progressed = true
			default:
			}
		}
		if !progressed {
			break
		}
	}
	return quotas, acts
}

// keepReading is best-effort, too: a reading that is not recorded is a hole in
// a chart, nothing else.
func (s *Store) keepReading(r QuotaReading) {
	defer func() { _ = recover() }()
	_ = s.RecordQuotaReading(r)
}

func (s *Store) auxLoop(ctx context.Context) {
	defer s.wg.Done()
	for {
		var quotas []QuotaSample
		var acts []GrantActivityRecord
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case q := <-s.quotaCh:
			quotas = append(quotas, q)
		case a := <-s.activityCh:
			acts = append(acts, a)
		case r := <-s.readingCh:
			s.keepReading(r)
			continue
		}
		quotas, acts = s.takeBatch(quotas, acts)
		_ = s.writeAux(quotas, acts, false) // best-effort: auxiliary data never blocks callers
	}
}

// drainAux writes whatever is still queued, bounded by deadline.
func (s *Store) drainAux(deadline time.Time) {
	for time.Now().Before(deadline) {
		quotas, acts := s.takeBatch(nil, nil)
		if len(quotas) == 0 && len(acts) == 0 {
			break
		}
		_ = s.writeAux(quotas, acts, false)
	}
	for len(s.readingCh) > 0 && time.Now().Before(deadline) {
		s.keepReading(<-s.readingCh)
	}
}
