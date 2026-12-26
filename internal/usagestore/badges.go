package usagestore

import (
	"context"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/badges"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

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
 FROM usage_hourly WHERE tenant_id=?1 AND quality=?2 AND hour_utc<=?3 AND inp+outp>0
 UNION ALL
 SELECT local_date,NULL,inp+outp FROM usage_day_archive
 WHERE tenant_id=?1 AND quality=?2 AND timezone='Asia/Shanghai' AND local_date<=?4 AND inp+outp>0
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
