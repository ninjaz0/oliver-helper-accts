package budget

import "strings"

// See docs/a-mode-quota.md. Keep this schedule immutable for periods already
// pinned to it. These are estimates of included usage for personal plans.
const Personal202701 = "personal-202701"

// Standard credits per million tokens, in thousandths.
type personalRate struct {
	input, cached, output int64
	fastTenths, ultra     int64
}

var personal202701 = map[string]personalRate{
	"gpt-6.3-astra": {200000, 10000, 1000000, 20, 0},
	"gpt-6.2-astra": {200000, 10000, 1000000, 20, 6},
	"gpt-6.2-sol":   {50000, 2500, 250000, 20, 6},
	"gpt-6-astra":   {250000, 25000, 1250000, 25, 8},
	"gpt-6.1-sol":   {50000, 2500, 250000, 25, 8},
	"gpt-6.1-terra": {25000, 1250, 125000, 25, 0},
	"gpt-6-sol":     {50000, 5000, 250000, 25, 0},
	"gpt-6-luna":    {2500, 250, 12500, 25, 0},
	"gpt-5.6-sol":   {125000, 12500, 750000, 0, 0},
	"gpt-5.6-terra": {50000, 5000, 300000, 0, 0},
	"gpt-5.6-luna":  {5000, 500, 30000, 0, 0},
	"gpt-5.6-cyber": {312500, 31250, 1875000, 0, 0},
	"gpt-5.3-codex": {43750, 4375, 350000, 0, 0},
	"gpt-5.2":       {43750, 4375, 350000, 0, 0},
}

// ReferenceMicroUSD uses the same input accounting as the new weekly windows.
func (b *PriceBook) ReferenceMicroUSD(model, tier string, atMS int64, counts [4]int64) (int64, bool) {
	amount, _, ok := b.PersonalMicroUSD(model, tier, atMS, counts)
	return amount, ok
}

// PersonalMicroUSD expresses personal rates in API-equivalent microdollars.
// Estimated means the standard rate was substituted for an unconfirmed rate.
func (b *PriceBook) PersonalMicroUSD(model, tier string, atMS int64, counts [4]int64) (amount int64, estimated, ok bool) {
	if b == nil {
		return 0, false, false
	}
	model = strings.TrimPrefix(model, "openai/")
	switch {
	case strings.HasSuffix(model, "-ultrafast"):
		model, tier = strings.TrimSuffix(model, "-ultrafast"), "ultrafast"
	case strings.HasSuffix(model, "-fast"):
		model, tier = strings.TrimSuffix(model, "-fast"), "fast"
	}
	if model == "gpt-5.6" {
		model = "gpt-5.6-sol"
	}
	r, listed := personal202701[model]
	if !listed {
		// Use the pinned standard API rate when only an API price is known.
		rates, found := b.responseRates(model+"/standard", atMS, counts)
		if !found {
			return 0, false, false
		}
		rates[2] = rates[0]
		amount, ok = responseCost(rates, counts)
		return amount, ok, ok
	}
	var mult int64
	switch tier {
	case "default", "standard":
		mult = 10
	case "priority", "fast":
		mult = r.fastTenths
	case "ultrafast":
		mult = r.ultra * 10
	}
	if mult == 0 {
		mult, estimated = 10, true
	}
	// Written tokens are disjoint from net input and use its rate once.
	const picoPerMilliCredit = Scale / (25 * 1000)
	rates := [4]int64{r.input, r.cached, r.input, r.output}
	for i := range rates {
		rates[i] = rates[i] * picoPerMilliCredit * mult / 10
	}
	amount, ok = responseCost(rates, counts)
	return amount, estimated && ok, ok
}
