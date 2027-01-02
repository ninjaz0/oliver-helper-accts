package usagestore

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
)

func TestSeparateAutoReview(t *testing.T) {
	s := newStore(t)
	a := mkEvent("check", "g", baseNow.Add(-time.Hour), 1, 200, 40)
	a.Model = "codex-auto-review"
	b := mkEvent("task", "g", baseNow.Add(-time.Hour), 1, 100, 10)
	g := GrantAuth{Kind: "share", AccountID: "a", ActiveFromMs: baseNow.Add(-2 * time.Hour).UnixMilli()}
	budgetIngest(t, s, "t", "d", g, a, b)
	f := QueryFilter{By: ByModel, Granularity: GranularityDay}
	r, err := s.QueryReport(f)
	if err != nil || r.Summary.AutoReview == nil || r.Summary.AutoReview.EventCount != 1 || r.Summary.AutoReview.ObservedTotal != 240 ||
		r.Summary.Formal.EventCount != 1 || r.Summary.Formal.ObservedTotal != 110 ||
		len(r.Daily) != 1 || r.Daily[0].Formal.ObservedTotal != 110 || len(r.Breakdown) != 1 || r.Breakdown[0].Key != "gpt-5" {
		t.Fatal(r, err)
	}
	w := budget.Window{TenantID: "t", Scope: "account", TargetID: "a", FromMs: g.ActiveFromMs, ToMs: baseNow.UnixMilli()}
	if v := totals(t, s, w)[0]; v.Unknown || v.Used != 110 {
		t.Fatal(v)
	}
	if count(t, s, "SELECT COUNT(*) FROM usage_event") != 2 {
		t.Fatal("ledger changed")
	}
	s.SetNow(fixedClock(baseNow.AddDate(2, 0, 0)))
	if n, err := s.ArchiveOldHourly(10); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	f.FromMs = baseNow.Add(-48 * time.Hour).UnixMilli()
	f.ToMs = baseNow.Add(24 * time.Hour).UnixMilli()
	if archive, err := s.QueryReport(f); err != nil || archive.Summary.AutoReview == nil || *archive.Summary.AutoReview != *r.Summary.AutoReview ||
		archive.Summary.Formal != r.Summary.Formal || len(archive.Breakdown) != 1 || len(archive.Daily) != 1 {
		t.Fatal(archive, err)
	}
}

func TestPriceSelectionByPeriod(t *testing.T) {
	s := newStore(t)
	a := mkEvent("task", "g", baseNow.Add(-time.Hour), 1, 1000, 10)
	a.Model = "gpt-5.6-sol"
	a.ServiceTier = "default"
	a.Tokens.CachedInput = 0
	a.Tokens.CacheWriteInput = 0
	g := GrantAuth{Kind: "share", AccountID: "a", ActiveFromMs: baseNow.Add(-2 * time.Hour).UnixMilli()}
	budgetIngest(t, s, "t", "d", g, a)
	q := budget.Quote{Plan: "plus", PriceVersion: 21, MicroUSD: 100000, ExpiresAt: baseNow.Unix() + 3600}
	book := &budget.PriceBook{Version: 21, Models: map[string][]budget.Band{"gpt-5.6-sol/standard": {{Price: [4]int64{4e6, 4e5, 5e6, 20e6}}}}}
	old := &budget.Calibration{Ready: true, Capacity: 100000, PriceVersion: 21, Radar: &q, Prices: book}
	next, _ := budget.Select("plus", nil, budget.Radar{Quotes: map[string]budget.Quote{"plus": q}}, baseNow.Unix())
	next.Prices = book
	w := budget.Window{TenantID: "t", Scope: "account", TargetID: "a", FromMs: g.ActiveFromMs, ToMs: baseNow.UnixMilli(), Calibration: old}
	n := w
	n.Calibration = next
	if v := totals(t, s, w, n); v[0].Used != 4200 || v[1].Used != 5300 || v[1].Estimated || v[0].Unknown || v[1].Unknown {
		t.Fatal(v)
	}

	review := mkEvent("review", "g", baseNow.Add(-time.Hour), 1, 1000, 10)
	review.Model = "codex-auto-review"
	budgetIngest(t, s, "t", "d", g, review)
	if v := totals(t, s, w, n); v[0].Unknown || v[1].Unknown || v[0].Used != 4200 || v[1].Used != 5300 {
		t.Fatal(v)
	}
	a.EID = eidOf("unknown-tier")
	a.ServiceTier = ""
	budgetIngest(t, s, "t", "d", g, a)
	if v := totals(t, s, w, n); v[0].Unknown || v[0].Used != 8400 || v[1].Unknown || !v[1].Estimated || v[1].Used != 10600 {
		t.Fatal(v)
	}
	a.EID, a.Model = eidOf("unknown-price"), "new-model"
	budgetIngest(t, s, "t", "d", g, a)
	if v := totals(t, s, w, n); !v[0].Unknown || !v[1].Unknown || v[1].UnknownReason != budget.ReasonMissingPrice {
		t.Fatal(v)
	}
}
