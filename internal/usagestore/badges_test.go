package usagestore

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/badges"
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

func TestBadgeUsageCacheTracksBackfillAndErasure(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	first := mkEvent("first", "g1", baseNow.Add(-48*time.Hour), usage.QualityObservedHigh, 1, 0)
	last := mkEvent("last", "g1", baseNow, usage.QualityObservedHigh, 1, 0)
	ingest(t, s, "t", "a", first, last)
	check := func(tokens int64, streak int) {
		t.Helper()
		r, err := s.BadgeUsage(ctx, "t", baseNow)
		if err != nil || r.Tokens != tokens || r.Streak != streak {
			t.Fatal(r, err)
		}
		if (streak == 3) != slices.ContainsFunc(r.Awards, func(a badges.Award) bool { return a.ID == "balloons" }) {
			t.Fatal(r)
		}
	}
	check(2, 1)
	// Duplicate and unrelated events must not evict the result. Hold the
	// only reader so even a single query on this cache hit would time out.
	ingest(t, s, "t", "a", first)
	ingest(t, s, "other", "a", last)
	conn, err := s.badgeReader.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	r, err := s.BadgeUsage(short, "t", baseNow.Add(time.Minute))
	conn.Close()
	if err != nil || r.Tokens != 2 {
		t.Fatal(r, err)
	}
	// Same receive time, older usage date and no budget attribution.
	ingest(t, s, "t", "b", mkEvent("late", "g1", baseNow.Add(-24*time.Hour), usage.QualityObservedHigh, 2, 0))
	check(4, 3)
	if _, err := s.RequestTenantErasure("t"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ProcessTenantErasures(1); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	check(0, 0)
}

func TestBadgeUsageWaitsForNextHour(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	ingest(t, s, "t", "a", mkEvent("next", "g1", baseNow, usage.QualityObservedHigh, 1, 0))
	before, err := s.BadgeUsage(ctx, "t", baseNow.Add(-time.Minute))
	if err != nil || before.Tokens != 0 {
		t.Fatal(before, err)
	}
	after, err := s.BadgeUsage(ctx, "t", baseNow)
	if err != nil || after.Tokens != 1 {
		t.Fatal(after, err)
	}
}
