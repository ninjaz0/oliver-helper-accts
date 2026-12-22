package usagestore

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// The generator's known costs (1, 0.5, 2, 5) and doubled Fast costs are
// deliberately not provided to CalibratePlus. Each period has one reset.
func recordPlusWeek(t *testing.T, s *Store, account string, week int, rate float64) {
	t.Helper()
	start := baseNow.AddDate(0, 0, -week*7)
	g := GrantAuth{AccountID: account, Kind: "share", ActiveFromMs: start.UnixMilli()}
	weekly, short := int64(604800), int64(18000)
	reset := start.Add(7 * 24 * time.Hour).Unix()
	shortReset := start.Add(5 * time.Hour).Unix()
	shortPct := 60.0
	for i := 0; i <= 10; i++ {
		at := start.Add(time.Duration(i) * 5 * time.Minute)
		s.SetNow(fixedClock(at))
		if i > 0 {
			e := mkEvent(fmt.Sprintf("%s-%d-%d", account, week, i), "g", at, 1, 2000, 0)
			e.Tokens = []usage.TokenCounts{
				{Input: 2000, ReportedTotal: 2000},
				{Input: 4000, CachedInput: 4000, ReportedTotal: 4000},
				{Input: 1000, CacheWriteInput: 1000, ReportedTotal: 1000},
				{Output: 400, ReasoningOutput: 200, ReportedTotal: 400},
				{Input: 1000, Output: 200, ReportedTotal: 1200},
			}[(i-1)%5]
			e.ServiceTier = "default"
			if i > 5 {
				e.ServiceTier = "priority"
			}
			budgetIngest(t, s, "t", "dev-"+account, g, e)
		}
		if err := s.UpsertDeviceStatus("t", "dev-"+account, usage.UsageStatusRequest{State: usage.StateActive,
			CoveredSeconds24h: 1 + int64(i)*300}, false); err != nil {
			t.Fatal(err)
		}
		pct := 15 + float64(min(i, 5)*2+max(i-5, 0)*4)*rate
		q := QuotaSample{AccountID: account, PlanType: "plus", SampledAt: at.Unix(),
			PrimaryPercent: &shortPct, PrimaryWindowSeconds: &short, PrimaryResetAt: &shortReset,
			SecondaryPercent: &pct, SecondaryWindowSeconds: &weekly, SecondaryResetAt: &reset}
		if i%2 == 0 {
			q.PrimaryPercent, q.SecondaryPercent = q.SecondaryPercent, q.PrimaryPercent
			q.PrimaryWindowSeconds, q.SecondaryWindowSeconds = q.SecondaryWindowSeconds, q.PrimaryWindowSeconds
			q.PrimaryResetAt, q.SecondaryResetAt = q.SecondaryResetAt, q.PrimaryResetAt
		}
		if err := s.RecordQuotaSample(q); err != nil {
			t.Fatal(err)
		}
	}
	s.SetNow(fixedClock(baseNow))
}

func TestCalibratePlusFromObservedUsage(t *testing.T) {
	s := newStore(t)
	run := func(ids ...string) budget.Calibration {
		t.Helper()
		c, err := s.CalibratePlus(ids)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := run("a"); c.Ready || c.Samples != 0 || c.Reason == "" {
		t.Fatal(c)
	}
	recordPlusWeek(t, s, "a", 3, 1)
	recordPlusWeek(t, s, "a", 2, 1)
	if c := run("a"); c.Ready || c.Samples != 2 {
		t.Fatal(c)
	}
	recordPlusWeek(t, s, "a", 1, 1)
	if c := run("b"); c.Ready || c.Samples != 0 {
		t.Fatal("unselected account", c)
	}
	c := run("a", "a")
	detailed, parts, err := s.CalibratePlusDetails([]string{"a", "a", "b"}, nil)
	if err != nil || !reflect.DeepEqual(c, detailed) || len(parts) != 2 || parts[0].AccountID != "a" || parts[0].Samples != 3 || parts[1].Samples != 0 || parts[1].Reason == "" {
		t.Fatal(detailed, parts, err)
	}
	if !c.Ready || c.Error != 0 || c.Accounts != 1 || c.Samples != 3 || c.ValidationSamples != 1 || c.Version == "" || c.Capacity != 100000 || c.Reference != "gpt-5" {
		t.Fatal(c)
	}
	if w, ok := weightsFor(&c, "gpt-5", "standard"); !ok || w != [4]int64{1_000_000, 500_000, 2_000_000, 5_000_000} {
		t.Fatal(w, ok)
	}
	if w, ok := weightsFor(&c, "gpt-5", "fast"); !ok || w != [4]int64{2_000_000, 1_000_000, 4_000_000, 10_000_000} {
		t.Fatal(w, ok)
	}
	if got := run("a"); !reflect.DeepEqual(c, got) {
		t.Fatalf("unstable: %+v", got)
	}
	// Every account-week contributes 30k reference units. The same raw
	// sample counts are charged independently using the published snapshot.
	w := budget.Window{TenantID: "t", Scope: "account", TargetID: "a", Calibration: &c}
	if got := totals(t, s, w)[0]; got.Used != 90000 || got.Unknown {
		t.Fatal(got)
	}
	recordPlusWeek(t, s, "b", 3, 1)
	recordPlusWeek(t, s, "b", 2, 1)
	recordPlusWeek(t, s, "b", 1, 1)
	if got := run("b", "a"); !got.Ready || got.Samples != 6 || got.Accounts != 2 || got.Version != c.Version {
		t.Fatal(got)
	}
	if _, err := s.RequestTenantErasure("t"); err != nil {
		t.Fatal(err)
	}
	if got := run("a", "b"); got.Ready || got.Samples != 0 {
		t.Fatal("pending erasure included", got)
	}
	if _, err := s.ProcessTenantErasures(3); err != nil {
		t.Fatal(err)
	}
	if got := run("a", "b"); got.Ready || got.Samples != 0 {
		t.Fatal("erased measurement returned", got)
	}
}

func TestCalibratePlusRejectsUnreliableEvidence(t *testing.T) {
	for name, query := range map[string]string{
		"unmatched percentages": "DELETE FROM usage_event",
		"credits":               "UPDATE budget_probe SET extra=1",
		"pro":                   "UPDATE budget_probe SET plan='pro'",
		"short only":            "UPDATE budget_probe SET primary_window_seconds=18000, secondary_window_seconds=18000",
		"ended window":          "UPDATE budget_probe SET primary_reset_at=sampled_at,secondary_reset_at=sampled_at",
		"different resets":      "UPDATE budget_probe SET primary_reset_at=sampled_at+500,secondary_reset_at=sampled_at+500",
		"capped":                "UPDATE budget_probe SET primary_percent=100,secondary_percent=100",
		"rollback":              "UPDATE budget_probe SET primary_percent=100-primary_percent,secondary_percent=100-secondary_percent",
		"tiny change":           "UPDATE budget_probe SET primary_percent=primary_percent/10,secondary_percent=secondary_percent/10",
		"unknown speed":         "UPDATE usage_event SET service_tier=''",
		"conflict":              "UPDATE usage_event SET device_conflict=1",
		"collector gap":         "UPDATE budget_coverage SET gap_managed=at_ms",
		"blind upload":          "DELETE FROM budget_coverage",
		"late event":            "UPDATE usage_event SET received_ms=logged_ms+960000",
		"paused":                "UPDATE budget_coverage SET healthy=0",
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			recordPlusWeek(t, s, "a", 1, 1)
			if _, err := s.db.Exec(query); err != nil {
				t.Fatal(err)
			}
			if c, err := s.CalibratePlus([]string{"a"}); err != nil || c.Samples != 0 || c.Ready {
				t.Fatal(c, err)
			}
		})
	}
}

func TestCalibratePlusWithheldWeek(t *testing.T) {
	s := newStore(t)
	recordPlusWeek(t, s, "a", 3, 1)
	recordPlusWeek(t, s, "a", 2, 1)
	recordPlusWeek(t, s, "a", 1, 1.5)
	c, err := s.CalibratePlus([]string{"a"})
	if err != nil || c.Ready || c.Capacity != 100000 || c.Error < 0.33 || c.Version != "" {
		t.Fatal(c, err)
	}
	s.SetNow(fixedClock(baseNow.AddDate(0, 0, 100)))
	s.RunMaintenance()
	for _, table := range []string{"budget_probe", "budget_coverage"} {
		if count(t, s, "SELECT COUNT(*) FROM "+table) > 0 {
			t.Fatal("retained expired data", table)
		}
	}
}

func TestFitRatesRejectsConfounding(t *testing.T) {
	rows := []plusInterval{
		{counts: [4]float64{1000, 0, 0, 100}, points: 5},
		{counts: [4]float64{2000, 0, 0, 200}, points: 10},
	}
	if _, ok := fitRates(rows); ok {
		t.Fatal("linearly dependent columns")
	}
	rows[1].counts[3] = 50
	rows[1].points = 1
	if _, ok := fitRates(rows); ok {
		t.Fatal("negative inferred coefficient")
	}
}

func TestRadarComparableLocalEstimate(t *testing.T) {
	s := newStore(t)
	for week := 1; week <= 3; week++ {
		recordPlusWeek(t, s, "x", week, 1)
	}
	prices := &budget.PriceBook{Version: 19, Models: map[string][]budget.Band{
		"gpt-5/standard": {{Price: [4]int64{1000000, 500000, 2000000, 5000000}}},
	}}
	c, err := s.CalibratePlusWithPrices([]string{"x"}, prices)
	// Each week has 20,000 micro-USD of API equivalent for 30 percentage
	// points. This is independent of the local fitted Fast multiplier.
	if err != nil || !c.Ready || c.Capacity != 100000 || c.PriceVersion != 19 || c.WeeklyMicroUSD != 66667 {
		t.Fatal(c, err)
	}
	delete(prices.Models, "gpt-5/standard")
	missing, err := s.CalibratePlusWithPrices([]string{"x"}, prices)
	if err != nil || !missing.Ready || missing.WeeklyMicroUSD != 0 || missing.Version == c.Version {
		t.Fatal(missing, err)
	}
}
