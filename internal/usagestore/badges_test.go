package usagestore

import (
	"context"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func TestBadgeDays(t *testing.T) {
	s := newStore(t)
	var events []usage.WireUsageEvent
	for i, h := range []int{2, 8, 22, 23, 24, 29, 31} {
		events = append(events, mkEvent(string(rune('a'+i)), "g1", time.Date(2026, 6, 8, h-8, 0, 0, 0, time.UTC), usage.QualityObservedHigh, 10, 5))
	}
	ingest(t, s, "t", "a", events...)
	ingest(t, s, "t", "b", events...)
	ingest(t, s, "x", "b", events...)
	_, err := s.db.Exec(`INSERT INTO usage_day_archive(tenant_id,local_date,timezone,account_id,device_id,model,quality,inp)
 VALUES('t','2025-01-01','Asia/Shanghai','a','d','m',1,10),('t','2025-02-02','UTC','a','d','m',1,90),('t','2025-03-01','Asia/Shanghai','a','d','m',2,90)`)
	if err != nil {
		t.Fatal(err)
	}
	// A writer can remain active throughout the scan.
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	d, err := s.BadgeDays(ctx, "t", baseNow)
	if err != nil || len(d) != 3 || d[0].Date != "2025-01-01" || d[0].Tokens != 10 || d[0].Night || d[0].Morning ||
		d[1].Tokens != 60 || !d[1].Night || d[1].Morning || d[2].Tokens != 45 || !d[2].Night || !d[2].Morning {
		t.Fatal(d, err)
	}
	cancel()
	if _, err = s.BadgeDays(ctx, "t", baseNow); err == nil {
		t.Fatal("ignored cancellation")
	}
}
