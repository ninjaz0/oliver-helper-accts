package store

import (
	"errors"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
)

func TestBudgetAdjustmentCannotChangeUnitsAtEnforcement(t *testing.T) {
	f := newUsageFixture(t, 1)
	s := f.st
	in := allocation(f, 0)
	in.Mode, in.Plan, in.BasisPoints = "plan", "pro100", 2500
	in.State, in.Extra, in.Reason = "observe", 2500000, "测试本期补额"
	if _, err := s.ChangeBudget(in, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("unpriced adjustment", err)
	}
	q := budget.Quote{Plan: in.Plan, MicroUSD: 1053000000, PriceVersion: 19, Samples: 8, UpdatedAt: f.now.Unix(), ExpiresAt: f.now.Unix() + 3600}
	r := budget.Radar{AsOf: f.now.UnixMilli(), Quotes: map[string]budget.Quote{in.Plan: q}}
	prices := budget.PriceBook{Version: q.PriceVersion, Models: map[string][]budget.Band{"m/standard": {{Price: [4]int64{1000000, 1000000, 1000000, 1000000}}}}}
	if err := s.SaveBudgetRadar(r, &prices); err != nil {
		t.Fatal(err)
	}
	observed, err := s.ChangeBudget(in, "platform")
	if err != nil || observed.Budget.Source != budget.SourceRadar || observed.Budget.Limit != 265750000 {
		t.Fatal(observed, err)
	}
	local := budget.Calibration{Ready: true, Capacity: 1000000, WeeklyMicroUSD: 105000000, PriceVersion: q.PriceVersion,
		Version: "local", Weights: []budget.Weight{{Model: "m", Input: 1000000}}}
	if err = s.PublishBudget(local, f.acc, "platform"); err != nil {
		t.Fatal(err)
	}
	in.State, in.Version = "enforce", observed.Budget.Version
	if _, err = s.ChangeBudget(in, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("reused micro-USD as weighted tokens", err)
	}
	in.Extra = 0
	active, err := s.ChangeBudget(in, "platform")
	if err != nil || active.Budget.Source != budget.SourceLocal || active.Budget.Limit != 2500000 {
		t.Fatal(active, err)
	}
}

func TestRadarPinRefreshAndExpiry(t *testing.T) {
	f := newUsageFixture(t, 1)
	s := f.st
	publish := func(micro int64, version int, ttl int64) error {
		r := budget.Radar{AsOf: f.now.UnixMilli(), Quotes: map[string]budget.Quote{"pro100": {Plan: "pro100", MicroUSD: micro, PriceVersion: version, Samples: 8, UpdatedAt: f.now.Unix(), ExpiresAt: f.now.Unix() + ttl}}}
		prices := budget.PriceBook{Version: version, Models: map[string][]budget.Band{"m/standard": {{Price: [4]int64{1000000, 1000000, 1000000, 1000000}}}}}
		return s.SaveBudgetRadar(r, &prices)
	}
	in := allocation(f, 0)
	in.Mode, in.Plan, in.BasisPoints, in.Preview = "plan", "pro100", 2500, true
	if err := publish(1053000000, 19, 43200); err != nil {
		t.Fatal(err)
	}
	a, err := s.ChangeBudget(in, "platform")
	if err != nil || a.Budget.Limit != 263250000 || a.Budget.Source != "codexradar" {
		t.Fatal(a, err)
	}
	in.ExpectedCalibration = a.Budget.CalibrationVersion
	in.Preview = false
	f.now = f.now.Add(60 * time.Second)
	if err = publish(1054000000, 19, 43200); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ChangeBudget(in, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("accepted stale preview", err)
	}
	in.ExpectedCalibration = ""
	if _, err = s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	b := syncBudgetFixture(t, s, 1000, 1)
	if b.Limit != 263500000 || b.Source != "codexradar" {
		t.Fatal(b)
	}
	f.now = f.now.Add(time.Hour)
	if err = publish(1100000000, 20, 43200); err != nil {
		t.Fatal(err)
	}
	if err = publish(990000000, 19, 43200); err == nil {
		t.Fatal("reverted price version")
	}
	windows, err := s.BudgetWindows()
	if err != nil || len(windows) != 1 || windows[0].Calibration.Prices.Version != 19 {
		t.Fatal(windows, err)
	}
	in.BasisPoints, in.Version = 5000, b.Version
	if _, err = s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	b = syncBudgetFixture(t, s, 1000, 1)
	if b.Remaining != 527000000-1000 {
		t.Fatal("repriced current usage", b)
	}
	f.now = time.Unix(b.ResetAt, 0)
	b = syncBudgetFixture(t, s, 0, 1)
	if b.Limit != 550000000 || b.Calibration.PriceVersion != 20 || b.Source != "codexradar" {
		t.Fatal(b)
	}
	f.now = time.Unix(b.ResetAt, 0)
	b = syncBudgetFixture(t, s, 0, 1)
	if b.Status != "pending" || !errors.Is(s.CheckBudget(f.tenant, f.acc[0], GrantShare), ErrBudgetData) {
		t.Fatal("expired reference renewed", b)
	}
	if err = publish(1090000000, 20, 43200); err != nil {
		t.Fatal(err)
	}
	b = syncBudgetFixture(t, s, 50, 2)
	if b.Remaining != 545000000-50 || b.Status != "ok" {
		t.Fatal("pending week did not recover", b)
	}
}
