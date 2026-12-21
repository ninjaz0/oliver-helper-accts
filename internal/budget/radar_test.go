package budget

import (
	"strings"
	"testing"
	"time"
)

func TestRadarSourceSelection(t *testing.T) {
	now := int64(1000)
	remote := Radar{Quotes: map[string]Quote{
		"plus":   {Plan: "plus", PriceVersion: 19, MicroUSD: 100000000, UpdatedAt: 900, ExpiresAt: 1800},
		"pro100": {Plan: "pro100", PriceVersion: 19, MicroUSD: 1053000000, UpdatedAt: 900, ExpiresAt: 1800},
		"pro200": {Plan: "pro200", PriceVersion: 19, MicroUSD: 2112000000, UpdatedAt: 900, ExpiresAt: 1800},
		"pro500": {Plan: "pro500", PriceVersion: 19, MicroUSD: 5254000000, UpdatedAt: 900, ExpiresAt: 1800},
	}}
	for plan, q := range remote.Quotes {
		c, d := Select(plan, nil, remote, now)
		if c == nil || c.Radar == nil || c.Capacity != q.MicroUSD || d.Source != SourceRadar || d.Reason != "insufficient" {
			t.Fatal(plan, c, d)
		}
	}
	c := &Calibration{Ready: true, Version: "local-v1", Capacity: 999999, PriceVersion: 19}
	for _, tc := range []struct {
		estimate int64
		source   string
	}{{85000000, SourceLocal}, {115000000, SourceLocal}, {84999999, SourceRadar}, {115000001, SourceRadar}, {0, SourceRadar}} {
		c.WeeklyMicroUSD = tc.estimate
		_, d := Select("plus", c, remote, now)
		if d.Source != tc.source {
			t.Fatal(tc, d)
		}
	}
	c.WeeklyMicroUSD = 116000000
	for _, p := range []string{"pro100", "pro200", "pro500"} {
		selected, d := Select(p, c, remote, now)
		if selected != c || d.Capacity != c.Capacity*PlanFactor(p) || d.LocalMicroUSD != 116000000*PlanFactor(p) {
			t.Fatal(d)
		}
	}
	c.WeeklyMicroUSD = 50000000
	if selected, d := Select("pro200", c, remote, now); selected.Capacity != 2112000000 || d.Reason != "deviation" {
		t.Fatal(d)
	}
	if selected, d := Select("pro200", c, remote, 1800); selected != nil || d.Reason != "expired" {
		t.Fatal(d)
	}
	c.PriceVersion = 18
	if _, d := Select("plus", c, remote, now); d.Reason != "unpriced" {
		t.Fatal(d)
	}
	if selected, _ := Select("plus", nil, Radar{}, now); selected != nil {
		t.Fatal("invented a missing public amount")
	}
}

func TestRadarReadOnlyEligibleWeeklyMedian(t *testing.T) {
	now := time.Unix(1797835562, 0)
	const group = `{"vendor":"openai","plan":"prolite","sampleBasis":"account_window","window":{"kind":"sevenDay","minutes":10080,"name":null},"priceVersion":19,"updatedAt":"2026-12-21T06:45:59Z","freshForSeconds":43200,"sampleCount":3,"dataStatus":"available","capMicroUsd":1052972591,"weightedMeanCapMicroUsd":888}`
	const header = `{"contract":"deng-quota-estimates/1","reportingSpecVersion":7,"enabled":true,"accountDeduplicated":true,"unit":"api_equivalent_micro_usd","method":"confidence_coverage_weighted_median_p10_low_p90_high","asOf":"2026-12-21T06:46:01Z","dataStatus":"available","groups":[`
	const frame = header + group + "]}"
	for _, change := range [][2]string{
		{"sevenDay", "fiveHour"}, {"10080", "300"}, {"null", `"monthly"`}, {`"openai"`, `"other"`}, {"account_window", "other"}, {"prolite", "team"},
		{`"sampleCount":3`, `"sampleCount":2`}, {"1052972591", "0"}, {"43200", "1"}, {"06:45:59", "07:45:59"},
		{`"enabled":true`, `"enabled":false`}, {"api_equivalent_micro_usd", "total_tokens"}, {"weighted_median", "weighted_mean"},
		{`"reportingSpecVersion":7`, `"reportingSpecVersion":8`}, {`"sampleBasis"`, `"tier":"fast","sampleBasis"`},
	} {
		if _, err := ParseRadar([]byte(strings.Replace(frame, change[0], change[1], 1)), now); err == nil {
			t.Fatal(change)
		}
	}
	var all []string
	for _, p := range []string{"plus", "prolite", "pro", "promax"} {
		all = append(all, strings.Replace(group, "prolite", p, 1))
	}
	all = append(all, strings.NewReplacer("06:45:59", "06:45:50", "1052972591", "1999").Replace(group))
	result, err := ParseRadar([]byte(header+strings.Join(all, ",")+"]}"), now)
	if err != nil || len(result.Quotes) != 4 {
		t.Fatal(result, err)
	}
	for _, p := range Plans {
		if result.Quotes[p].MicroUSD != 1052972591 {
			t.Fatal(p, result)
		}
	}
}

func TestRadarPerResponsePrice(t *testing.T) {
	const raw = `{"schema":2,"version":19,"currency":"USD","unit":"perMillionTokens","models":[{"id":"gpt-test","aliases":["gpt-alias"],"provider":"openai","prices":{"input":8,"cachedInput":0.4,"cacheWrite":10,"output":40},"tiers":[{"above":272000,"input":16,"cachedInput":0.8,"cacheWrite":20,"output":60}],"fast":{"prices":{"input":16,"output":80},"periods":[{"to":"2026-12-01","prices":{"input":10,"output":50}}]}}]}`
	p, err := ParsePrices([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	for _, tc := range []struct {
		model  string
		ts     int64
		counts [4]int64
		want   int64
	}{
		{"gpt-test", at, [4]int64{1, 10, 1, 1}, 62},
		{"gpt-alias", at, [4]int64{0, 2}, 1},
		{"gpt-test", at, [4]int64{272000}, 2176000},
		{"gpt-test", at, [4]int64{272000, 1}, 4352001},
		{"openai/gpt-test-fast", at, [4]int64{0, 1, 1, 1}, 112},
		{"gpt-test-fast", at - 1, [4]int64{0, 1, 1, 1}, 70},
	} {
		got, ok := p.CostMicroUSD(tc.model, tc.ts, tc.counts)
		if !ok || got != tc.want {
			t.Fatal(tc, got, ok)
		}
	}
	for _, model := range []string{"other", "gpt-test-ultrafast"} {
		if _, ok := p.CostMicroUSD(model, at, [4]int64{1}); ok {
			t.Fatal(model)
		}
	}
	for _, val := range []string{"0", "-0.5", "0.00000001", "10001"} {
		if _, err = ParsePrices([]byte(strings.Replace(raw, "0.4", val, 1))); err == nil {
			t.Fatal(val)
		}
	}
}
