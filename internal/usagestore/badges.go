package usagestore

import (
	"context"
	"slices"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/badges"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

type badgeSnapshot struct {
	result     badges.Result
	from, next int64
}

// BadgeUsage caches only the small result, never the ledger or individual
// events. Install a unique placeholder BEFORE reading: a concurrent commit
// removes it and CompareAndSwap cannot republish the stale snapshot.
func (s *Store) BadgeUsage(ctx context.Context, tenant string, now time.Time) (badges.Result, error) {
	if item, ok := s.badgeCache.Load(tenant); ok {
		c := item.(*badgeSnapshot)
		if now.Unix() >= c.from && (c.next == 0 || now.Unix() < c.next) {
			return badges.Result{Progress: c.result.Progress, Awards: slices.Clone(c.result.Awards)}, nil
		}
	}
	reading := &badgeSnapshot{next: -1}
	s.badgeCache.Store(tenant, reading)
	defer s.badgeCache.CompareAndDelete(tenant, reading)
	// A fast device can already have sent the next hour. Include it when
	// that hour arrives, even if the device sends nothing else.
	var next int64
	err := s.badgeReader.QueryRowContext(ctx, `SELECT COALESCE(MIN(hour_utc),0)
 FROM usage_hourly WHERE tenant_id=? AND hour_utc>? AND quality=?`,
		tenant, now.Unix(), usage.QualityObservedHigh).Scan(&next)
	if err != nil {
		return badges.Result{}, err
	}
	days, err := s.BadgeDays(ctx, tenant, now)
	if err != nil {
		return badges.Result{}, err
	}
	result := badges.Usage(days)
	s.badgeCache.CompareAndSwap(tenant, reading, &badgeSnapshot{
		from: now.Truncate(time.Hour).Unix(), next: next,
		result: badges.Result{Progress: result.Progress, Awards: slices.Clone(result.Awards)},
	})
	return result, nil
}

// BadgeDays uses a single statement (one WAL snapshot even during archival).
// Non-Beijing archives cannot establish a Beijing date. Never infer an hour
// from an archived day, even when part of that day is still in hourly storage.
func (s *Store) BadgeDays(ctx context.Context, tenant string, now time.Time) ([]badges.Day, error) {
	if tenant == "" {
		return nil, ErrInvalidFilter
	}
	rows, err := s.badgeReader.QueryContext(ctx, `
 WITH buckets(day,h,tokens) AS (
 SELECT date(hour_utc,'unixepoch','+8 hours'),(hour_utc/3600+8)%24,inp+outp
 FROM usage_hourly WHERE tenant_id=?1 AND quality=?2 AND hour_utc<=?3 AND model<>'codex-auto-review' AND inp+outp>0
 UNION ALL
 SELECT local_date,NULL,inp+outp FROM usage_day_archive
 WHERE tenant_id=?1 AND quality=?2 AND timezone='Asia/Shanghai' AND local_date<=?4 AND model<>'codex-auto-review' AND inp+outp>0
 )
 SELECT day,SUM(tokens),MAX(CASE WHEN h>=?5 AND h<?6 THEN 1 ELSE 0 END),
 MAX(CASE WHEN h>=?7 OR h<?8 THEN 1 ELSE 0 END)
 FROM buckets GROUP BY day ORDER BY day`, tenant, usage.QualityObservedHigh, now.Unix(), now.In(badges.Beijing).Format(time.DateOnly), badges.MorningStart, badges.MorningEnd, badges.NightStart, badges.NightEnd)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var days []badges.Day
	for rows.Next() {
		var d badges.Day
		if err = rows.Scan(&d.Date, &d.Tokens, &d.Morning, &d.Night); err != nil {
			return nil, err
		}
		days = append(days, d)
	}
	return days, rows.Err()
}
