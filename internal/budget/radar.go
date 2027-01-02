package budget

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// CodexRadar's overview cards use the weighted median of the unnamed,
// account-deduplicated 7-day window, denominated in micro-USD of API usage.
// The hourly history chart, subscription prices and token totals are different metrics.
const (
	RadarURL            = "https://speed-api.codexradar.com/api/agent-speed/public/quota-estimates"
	PriceURL            = "https://raw.githubusercontent.com/zoefix/agent-speed/main/spec/assets/prices-schema-2.json"
	MaxDeviationPercent = 15
	SourceRadar         = "codexradar"
	SourceLocal         = "local"
)

var Plans = []string{"plus", "pro100", "pro200", "pro500"}

func PlanFactor(plan string) int64 {
	switch plan {
	case "plus":
		return 1
	case "pro100":
		return 10
	case "pro200":
		return 20
	case "pro500":
		return 50
	}
	return 0
}

type Quote struct {
	Plan         string `json:"plan"`
	MicroUSD     int64  `json:"microUsd"`
	PriceVersion int    `json:"priceVersion"`
	Samples      int    `json:"samples"`
	UpdatedAt    int64  `json:"updatedAt"`
	ExpiresAt    int64  `json:"expiresAt"`
}

type Radar struct {
	AsOf   int64            `json:"asOf"`
	Quotes map[string]Quote `json:"quotes"`
}

func ParseRadar(body []byte, now time.Time) (Radar, error) {
	var p struct {
		Contract, Unit, Method, DataStatus   string
		ReportingSpecVersion, MinimumDevices int
		AccountDeduplicated, Enabled         bool
		AsOf                                 time.Time
		Groups                               []struct {
			Vendor, Plan, SampleBasis, DataStatus string
			Tier                                  *string
			Window                                struct {
				Kind    string
				Name    *string
				Minutes int
			}
			UpdatedAt                    time.Time
			FreshForSeconds, CapMicroUSD int64
			PriceVersion, SampleCount    int
		}
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return Radar{}, err
	}
	future := now.Add(2 * time.Minute)
	if p.Contract != "deng-quota-estimates/1" || p.ReportingSpecVersion != 7 || p.Unit != "api_equivalent_micro_usd" ||
		p.Method != "confidence_coverage_weighted_median_p10_low_p90_high" || !p.Enabled || !p.AccountDeduplicated || p.DataStatus != "available" ||
		p.AsOf.IsZero() || p.AsOf.After(future) || now.Sub(p.AsOf) > 12*time.Hour {
		return Radar{}, errors.New("CodexRadar 周额度格式或时间无效")
	}
	names := map[string]string{"plus": "plus", "prolite": "pro100", "pro": "pro200", "promax": "pro500"}
	out := Radar{AsOf: p.AsOf.UnixMilli(), Quotes: make(map[string]Quote)}
	for _, g := range p.Groups {
		plan := names[g.Plan]
		if plan == "" || g.Vendor != "openai" || g.Tier != nil || g.Window.Kind != "sevenDay" || g.Window.Name != nil ||
			g.Window.Minutes != 10080 || g.SampleBasis != "account_window" || g.SampleCount < max(3, p.MinimumDevices) || g.DataStatus != "available" ||
			g.PriceVersion <= 0 || g.CapMicroUSD <= 0 || g.CapMicroUSD > 1_000_000_000_000 || g.UpdatedAt.After(future) || g.UpdatedAt.After(p.AsOf.Add(2*time.Minute)) ||
			g.FreshForSeconds <= 0 || g.FreshForSeconds > 7*86400 {
			continue
		}
		at := g.UpdatedAt.Unix()
		if at <= out.Quotes[plan].UpdatedAt || at+g.FreshForSeconds <= now.Unix() {
			continue
		}
		out.Quotes[plan] = Quote{Plan: plan, MicroUSD: g.CapMicroUSD, PriceVersion: g.PriceVersion, Samples: g.SampleCount, UpdatedAt: at, ExpiresAt: at + g.FreshForSeconds}
	}
	if len(out.Quotes) == 0 {
		return Radar{}, errors.New("CodexRadar 暂无有效周额度样本")
	}
	return out, nil
}

// Decision is the source a new personal period would select. Only the pricing
// inputs of that decision get pinned to a rule. Samples are never user spend.
type Decision struct {
	Plan          string `json:"plan"`
	Source        string `json:"source"`
	Reason        string `json:"reason"`
	LocalMicroUSD int64  `json:"localMicroUsd,omitempty"`
	Radar         *Quote `json:"radar,omitempty"`
	Version       string `json:"version,omitempty"`
	Capacity      int64  `json:"capacity,omitempty"`
}

func Select(plan string, local *Calibration, radar Radar, now int64) (*Calibration, Decision) {
	d := Decision{Plan: plan, Source: "pending", Reason: "unavailable"}
	factor := PlanFactor(plan)
	if factor == 0 {
		return nil, d
	}
	q, found := radar.Quotes[plan]
	if found {
		d.Radar = &q
	}
	validLocal := local != nil && local.Ready && local.Capacity > 0 && local.Capacity <= 1_000_000_000_000_000/factor && local.Error <= 0.15
	if validLocal && local.WeeklyMicroUSD > 0 && local.WeeklyMicroUSD <= 1_000_000_000_000_000/factor && (!found || local.PriceVersion == q.PriceVersion) {
		d.LocalMicroUSD = local.WeeklyMicroUSD * factor
	}
	// Compare integers before rounding. Exactly 15% still uses our own fit.
	diff := d.LocalMicroUSD - q.MicroUSD
	if diff < 0 {
		diff = -diff
	}
	switch {
	case !validLocal:
		d.Reason = "insufficient"
	case found && d.LocalMicroUSD == 0:
		d.Reason = "unpriced"
	case found && diff*100 > q.MicroUSD*MaxDeviationPercent:
		d.Reason = "deviation"
	default:
		d.Source, d.Reason, d.Version, d.Capacity = SourceLocal, "validated", local.Version, local.Capacity*factor
		return local, d
	}
	if !found || q.ExpiresAt <= now || q.UpdatedAt > now+120 {
		if found {
			d.Reason = "expired"
		}
		return nil, d
	}
	d.Source = SourceRadar
	d.Capacity = q.MicroUSD
	d.Version = fmt.Sprintf("radar-%s-v%d-%d-%s", plan, q.PriceVersion, q.MicroUSD, Personal202701)
	return &Calibration{Tariff: Personal202701, Ready: true, Capacity: d.Capacity, Version: d.Version, PriceVersion: q.PriceVersion, Radar: &q}, d
}

func Decisions(local *Calibration, radar Radar, now int64) []Decision {
	out := make([]Decision, 0, len(Plans))
	for _, p := range Plans {
		_, d := Select(p, local, radar, now)
		out = append(out, d)
	}
	return out
}
