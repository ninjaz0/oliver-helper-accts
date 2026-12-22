package usagestore

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func budgetIngest(t *testing.T, s *Store, tenant, device string, g GrantAuth, events ...usage.WireUsageEvent) usage.UsageBatchResponse {
	t.Helper()
	req := usage.UsageBatchRequest{KeyVersion: s.KeyVersion(), Events: events}
	grants := map[string]GrantAuth{}
	for _, e := range events {
		grants[e.GrantID] = g
	}
	resp, err := s.IngestBatch(tenant, device, req, grants)
	if err != nil || len(resp.Rejected) > 0 {
		t.Fatalf("ingest: %+v %v", resp, err)
	}
	return resp
}
func totals(t *testing.T, s *Store, windows ...budget.Window) []budget.Total {
	t.Helper()
	out, err := s.BudgetTotals(windows)
	if err != nil || len(out) != len(windows) {
		t.Fatalf("budget totals: %+v, %v", out, err)
	}
	return out
}

func TestBudgetFastClockRetry(t *testing.T) {
	s := newStore(t)
	g := GrantAuth{Kind: "share", AccountID: "a", ActiveFromMs: baseNow.Add(-time.Minute).UnixMilli()}
	w := budget.Window{TenantID: "t", Scope: "account", TargetID: "a", FromMs: g.ActiveFromMs}
	early := mkEvent("early", "g", baseNow.Add(90*time.Second), 1, 10, 5)
	ok := mkEvent("now", "g", baseNow, 1, 20, 7)
	resp := budgetIngest(t, s, "t", "d", g, early, ok)
	if !slices.Equal(resp.Deferred, []string{early.EID}) || !slices.Equal(resp.Accepted, []string{ok.EID}) || totals(t, s, w)[0].Used != 27 {
		t.Fatal(resp)
	}
	s.SetNow(func() time.Time { return baseNow.Add(90 * time.Second) })
	resp = budgetIngest(t, s, "t", "d", g, early, early)
	if !slices.Equal(resp.Accepted, []string{early.EID}) || !slices.Equal(resp.Duplicate, []string{early.EID}) || totals(t, s, w)[0].Used != 42 {
		t.Fatal(resp)
	}
}

func TestBudgetAttributionAcrossGrants(t *testing.T) {
	s := newStore(t)
	start := baseNow.Add(-time.Hour)
	ms := start.UnixMilli()
	g := GrantAuth{Kind: "share", AccountID: "x", PoolID: "pool", ActiveRanges: [][2]int64{{ms, ms + 1000}, {ms + 2000, ms + 2500}}, ClosedAt: start.Add(2 * time.Second).Unix()}
	event := func(id string, delta int64) usage.WireUsageEvent {
		return mkEvent(id, "first", start.Add(time.Duration(delta)*time.Millisecond), 1, 10, 5)
	}
	first := event("first", 0)
	estimate := event("est", 2000)
	estimate.Quality = usage.QualityObservedEstimated
	budgetIngest(t, s, "t", "a", g, event("before", -1), first, event("standby", 1000), event("reactivated", 2499), event("closed", 2500), estimate)
	p := budget.Window{TenantID: "t", Scope: "pool", TargetID: "pool", FromMs: ms}
	x := budget.Window{TenantID: "t", Scope: "account", TargetID: "x", FromMs: ms}
	a := totals(t, s, p, x)
	if a[0].Used != 30 || a[0].Revision <= 0 || a[0] != a[1] {
		t.Fatal(a)
	}
	// Cross-device and altered payloads stay charged once, against their
	// original event time, account, pool and model.
	budgetIngest(t, s, "t", "b", g, first)
	tampered := first
	tampered.ServiceTier = "priority"
	budgetIngest(t, s, "t", "a", g, tampered)
	if dc, pc, _ := eventFlags(t, s, "t", first.EID); dc != 1 || pc != 1 {
		t.Fatal(dc, pc)
	}
	if got := totals(t, s, p, x); !slices.Equal(got, a) {
		t.Fatal(got)
	}
	next := GrantAuth{Kind: "share", AccountID: "y", PoolID: "pool", ActiveFromMs: ms + 2500}
	budgetIngest(t, s, "t", "b", next, mkEvent("y", "second", baseNow, 1, 50, 5))
	// A delayed upload from X must still stop Y on the common pool budget.
	budgetIngest(t, s, "t", "a", g, event("old", 100))
	got := totals(t, s, p, x)
	if got[0].Used != 100 || got[1].Used != 45 || got[0].Revision <= a[0].Revision || got[1].Revision != got[0].Revision {
		t.Fatal(got)
	}
	// No charges for B, an unactivated grant, a future timestamp or an
	// event in the reportable grace period after expiry.
	next.Kind = "lease"
	budgetIngest(t, s, "t", "b", next, event("lease", 3000))
	next.Kind = "share"
	next.ActiveFromMs = 0
	budgetIngest(t, s, "t", "b", next, event("inactive", 3000))
	next.ActiveFromMs = ms
	budgetIngest(t, s, "t", "b", next, mkEvent("future", "g", baseNow.Add(time.Second), 1, 10, 5))
	next.EndsAt = start.Unix() + 3
	budgetIngest(t, s, "t", "b", next, event("expired", 3000))
	next.PoolID = "elsewhere"
	budgetIngest(t, s, "t", "b", next, event("otherpool", 1))
	budgetIngest(t, s, "other", "c", g, first)
	left := p
	left.ToMs = baseNow.UnixMilli()
	right := p
	right.FromMs = left.ToMs
	if got = totals(t, s, p, x, left, right); got[0].Used != 100 || got[1].Used != 45 || got[2].Used != 45 || got[3].Used != 55 {
		t.Fatal(got)
	}
}

func TestBudgetLongPackAndErasure(t *testing.T) {
	s := newStore(t)
	start := baseNow.Add(-23 * time.Minute)
	g := GrantAuth{Kind: "share", AccountID: "a", PoolID: "p", ActiveFromMs: start.Add(-time.Hour).UnixMilli()}
	w := budget.Window{TenantID: "t", Scope: "pool", TargetID: "p", FromMs: start.UnixMilli()}
	budgetIngest(t, s, "t", "d", g, mkEvent("older", "g", start.Add(-time.Millisecond), 1, 1, 2), mkEvent("1", "g", start, 1, 200, 50), mkEvent("2", "g", start.Add(time.Minute), 1, 50, 5))
	before := totals(t, s, w)[0]
	if before.Used != 305 {
		t.Fatal(before)
	}
	s.SetNow(fixedClock(baseNow.AddDate(0, 14, 0)))
	for i := 0; i < 3; i++ {
		if n, err := s.PruneOldEvents(1); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if got := totals(t, s, w)[0]; got != before {
			t.Fatalf("prune %d: %+v", i, got)
		}
	}
	s.RunMaintenance()
	if count(t, s, "SELECT count(*) FROM budget_attribution") != 0 || count(t, s, "SELECT count(*) FROM budget_rollup") != 2 {
		t.Fatal("incorrect compaction")
	}
	if got := totals(t, s, w)[0]; got != before {
		t.Fatal(got)
	}
	if err := s.UpsertDeviceStatus("t", "d", usage.UsageStatusRequest{State: usage.StateActive, CoveredSeconds24h: 1}, false); err != nil {
		t.Fatal(err)
	}
	request, err := s.RequestTenantErasure("t")
	if err != nil {
		t.Fatal(err)
	}
	if got := totals(t, s, w)[0]; !got.Unknown || got.Revision <= before.Revision {
		t.Fatal(got)
	}
	newStart := request.ErasedBeforeMs + 1
	s.SetNow(fixedClock(time.UnixMilli(newStart)))
	budgetIngest(t, s, "t", "d", g, mkEvent("post", "g", s.Now(), 1, 100, 10))
	if _, err = s.ProcessTenantErasures(1); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "SELECT count(*) FROM budget_rollup WHERE first_ms<=?", request.ErasedBeforeMs) != 0 {
		t.Fatal("erased totals survived")
	}
	for _, tbl := range []string{"budget_boundary", "budget_coverage"} {
		if count(t, s, "SELECT count(*) FROM "+tbl) != 0 {
			t.Fatalf("not erased: %s", tbl)
		}
	}
	w.FromMs = newStart
	if got := totals(t, s, w)[0]; got.Used != 110 || got.Unknown {
		t.Fatal(got)
	}
}

func TestBudgetWeightedPrecisionAndUnknown(t *testing.T) {
	s := newStore(t)
	g := GrantAuth{Kind: "share", AccountID: "a", ActiveFromMs: baseNow.UnixMilli()}
	cal := &budget.Calibration{Ready: true, Capacity: 1000, Weights: []budget.Weight{
		{Model: "gpt-5", ServiceTier: "standard", Input: budget.Scale, Output: 5 * budget.Scale, Cached: budget.Scale / 20},
		{Model: "gpt-5", ServiceTier: "fast", Input: 2 * budget.Scale, Output: 10 * budget.Scale, Cached: budget.Scale / 10},
	}}
	w := budget.Window{TenantID: "t", Scope: "account", TargetID: "a", Calibration: cal}
	var events []usage.WireUsageEvent
	for i := range 20 {
		e := mkEvent(time.Unix(int64(i), 0).String(), "g", baseNow, 1, 1, 0)
		e.Tokens.CachedInput = 1
		e.ServiceTier = "default"
		events = append(events, e)
	}
	e := mkEvent("fast", "g", baseNow, 1, 1000, 100)
	e.ServiceTier = "priority"
	e.Tokens.CachedInput, e.Tokens.CacheWriteInput = 800, 0
	budgetIngest(t, s, "t", "d", g, append(events, e)...)
	if got := totals(t, s, w)[0]; got.Used != 1481 || got.Unknown {
		t.Fatalf("weighted: %+v", got)
	}
	raw := w
	raw.Calibration = nil
	if got := totals(t, s, raw)[0]; got.Used != 1120 {
		t.Fatalf("raw: %+v", got)
	}
	cal.Weights[0].Cached = math.MaxInt64
	if got := totals(t, s, w)[0]; got.Used != int64(math.MaxInt64/budget.Scale*20)+int64(math.MaxInt64%budget.Scale*20/budget.Scale)+1480 || got.Unknown {
		t.Fatalf("wide intermediates %+v", got)
	}
	cal.Weights[0].Cached = budget.Scale / 20
	for i, tier := range []string{"", "priority", "default"} {
		now := baseNow.Add(time.Duration(i+1) * time.Second)
		s.SetNow(fixedClock(now))
		v := mkEvent("unpriced-"+tier, "g", now, 1, 100, 5)
		v.ServiceTier = tier
		w.FromMs = now.UnixMilli()
		if i == 2 {
			v.Model = "new-model"
		}
		budgetIngest(t, s, "t", "d", g, v)
		if got := totals(t, s, w)[0]; !got.Unknown || got.UnknownReason != budget.ReasonMissingWeight {
			t.Fatalf("unpriced %d %+v", i, got)
		}
		got, missing, err := s.BudgetReview(w)
		if err != nil || got != totals(t, s, w)[0] || len(missing) != 1 || missing[0].Tokens <= 0 || missing[0].Reason != budget.ReasonMissingWeight {
			t.Fatal(got, missing, err)
		}
		if i == 2 && (missing[0].Tokens != 105 || missing[0].Model != v.Model || missing[0].ServiceTier != tier) {
			t.Fatal(missing)
		}
	}
}

func TestBudgetGenerationReopen(t *testing.T) {
	p := t.TempDir() + "/usage.db"
	s := openAt(t, p, "a", "b", baseNow)
	generation := s.BudgetGeneration()
	s.Close()
	s = openAt(t, p, "a", "b", baseNow)
	defer s.Close()
	if len(generation) != 32 || s.BudgetGeneration() != generation || newStore(t).BudgetGeneration() == generation {
		t.Fatal("ledger generation changed or reused")
	}
}

// A late event may precede an already registered partial-hour split. Test
// both read/ingest orderings, as well as the erasure split inside one hour.
func TestBudgetLateBoundariesAndErasure(t *testing.T) {
	s := newStore(t)
	start := baseNow.Add(-25 * time.Minute)
	g := GrantAuth{Kind: "share", AccountID: "a", PoolID: "p", ActiveFromMs: start.UnixMilli()}
	p := budget.Window{TenantID: "t", Scope: "pool", TargetID: "p", FromMs: start.Add(5 * time.Minute).UnixMilli()}
	a := budget.Window{TenantID: "t", Scope: "account", TargetID: "a", FromMs: start.Add(3 * time.Minute).UnixMilli(), ToMs: start.Add(9 * time.Minute).UnixMilli()}
	if zero := totals(t, s, p)[0]; zero != (budget.Total{}) {
		t.Fatal(zero)
	}
	at := func(i int) usage.WireUsageEvent {
		return mkEvent(start.Add(time.Duration(i)*time.Minute).String(), "g", start.Add(time.Duration(i)*time.Minute), 1, 3, 2)
	}
	budgetIngest(t, s, "t", "d", g, at(8), at(0), at(5), at(9), at(3))
	if got := totals(t, s, a, p); got[0].Used != 15 || got[1].Used != 15 {
		t.Fatal(got)
	}
	budgetIngest(t, s, "t", "d", g, at(4), at(2), at(6))
	if got := totals(t, s, p, a); got[0].Used != 20 || got[1].Used != 25 {
		t.Fatal(got)
	}
	s.SetNow(fixedClock(start.Add(10 * time.Minute)))
	req, err := s.RequestTenantErasure("t")
	if err != nil {
		t.Fatal(err)
	}
	s.SetNow(fixedClock(baseNow))
	budgetIngest(t, s, "t", "d", g, at(11))
	p.FromMs = req.ErasedBeforeMs + 1
	if got := totals(t, s, p)[0]; got.Unknown || got.Used != 5 {
		t.Fatal(got)
	}
	if _, err = s.ProcessTenantErasures(1); err != nil {
		t.Fatal(err)
	}
	if got := totals(t, s, p)[0]; got.Unknown || got.Used != 5 {
		t.Fatal(got)
	}
}

func TestBudgetMeterFailureIsAtomic(t *testing.T) {
	s := newStore(t)
	g := GrantAuth{Kind: "share", AccountID: "a", ActiveFromMs: 1}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_budget BEFORE INSERT ON budget_rollup
		BEGIN SELECT RAISE(ABORT,'test contention'); END`); err != nil {
		t.Fatal(err)
	}
	req := usage.UsageBatchRequest{KeyVersion: s.KeyVersion(), Events: []usage.WireUsageEvent{mkEvent("x", "g", baseNow, 1, 4, 2)}}
	if _, err := s.IngestBatch("t", "d", req, map[string]GrantAuth{"g": g}); err == nil {
		t.Fatal("credit failure accepted")
	}
	for _, table := range []string{"usage_event", "usage_hourly", "budget_attribution", "budget_revision", "budget_rollup"} {
		if count(t, s, "SELECT count(*) FROM "+table) != 0 {
			t.Fatalf("partial commit in %s", table)
		}
	}
	s.db.Exec("DROP TRIGGER fail_budget")
	budgetIngest(t, s, "t", "d", g, req.Events...)
	if got := totals(t, s, budget.Window{TenantID: "t", Scope: "account", TargetID: "a"})[0]; got.Used != 6 || got.Revision != 1 {
		t.Fatal(got)
	}
}

func TestRadarWindowRebaseAndReasons(t *testing.T) {
	s := newStore(t)
	start := baseNow.Add(-time.Minute).UnixMilli() + 17
	g := GrantAuth{Kind: "share", AccountID: "a", ActiveFromMs: start - 1}
	c := &budget.Calibration{Radar: &budget.Quote{PriceVersion: 1}, PriceVersion: 1}
	w := budget.Window{TenantID: "t", Scope: "account", TargetID: "a", FromMs: start, ToMs: start + 2, Calibration: c, Generation: s.BudgetGeneration()}
	if v := totals(t, s, w)[0]; !v.Unknown || v.UnknownReason != budget.ReasonMissingBaseline {
		t.Fatal(v)
	}
	c.Capacity, c.Ready = 1, true
	if v := totals(t, s, w)[0]; !v.Unknown || v.UnknownReason != budget.ReasonMissingPrice {
		t.Fatal(v)
	}
	c.Prices = &budget.PriceBook{Version: 1, Models: map[string][]budget.Band{"gpt-5/standard": {{Price: [4]int64{100000, 100000, 100000, 100000}}}}}
	for _, d := range []int64{2, 1, -1, 0} {
		budgetIngest(t, s, "t", "d", g, mkEvent(time.UnixMilli(start+d).String(), "g", time.UnixMilli(start+d), 1, 10, 5))
	}
	got := totals(t, s, w)[0]
	if got.Unknown || got.Used != 4 {
		t.Fatal(got)
	}
	book := c.Prices
	c.Prices = &budget.PriceBook{Version: 1}
	review, missing, err := s.BudgetReview(w)
	if err != nil || review != totals(t, s, w)[0] || len(missing) != 1 || missing[0].Tokens != 30 || missing[0].Reason != budget.ReasonMissingPrice {
		t.Fatal(review, missing, err)
	}
	c.Prices = book
	w.Previous = &got
	w.FromMs++
	if v := totals(t, s, w)[0]; v.Unknown || v.Used != 2 {
		t.Fatal(v)
	}
}
