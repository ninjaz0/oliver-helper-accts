package budget

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
)

// Agent Speed schema 2, METRICS section 9. Keep only validated OpenAI rates.
// Keys are model + "/" + service tier. Each rate is pico-USD per token.
type PriceBook struct {
	Version int               `json:"version"`
	Models  map[string][]Band `json:"models"`
}
type Band struct {
	From, Until, Above int64
	Price              [4]int64
}

type priceSet struct {
	Above                                  int64
	Input, CachedInput, CacheWrite, Output *float64
}
type schedule struct {
	Prices priceSet
	Tiers  []priceSet
}
type speed struct {
	schedule
	Periods []struct {
		From, To string
		schedule
	}
}

func priceTime(s string) (int64, bool) {
	if s == "" {
		return 0, true
	}
	for _, layout := range []string{"2006-01-02", "2006-01-02T15:04Z", time.RFC3339} {
		if v, err := time.Parse(layout, s); err == nil {
			return v.UnixMilli(), true
		}
	}
	return 0, false
}

func bands(s speed) ([]Band, error) {
	var result []Band
	invalid := errors.New("不支持的 OpenAI 计价区间")
	add := func(r schedule, from, until int64) error {
		previous := int64(-1)
		for i, p := range append([]priceSet{r.Prices}, r.Tiers...) {
			if (i == 0 && p.Above != 0) || p.Above <= previous || p.Input == nil || p.Output == nil {
				return invalid
			}
			previous = p.Above
			b := Band{From: from, Until: until, Above: p.Above}
			for j, v := range []*float64{p.Input, p.CachedInput, p.CacheWrite, p.Output} {
				if v == nil {
					v = p.Input
				}
				if *v <= 0 || *v > 10000 || math.Abs(math.Round(*v*1e6)-*v*1e6) > 0.00001 {
					return invalid
				}
				b.Price[j] = int64(math.Round(*v * 1e6))
			}
			result = append(result, b)
		}
		return nil
	}
	if err := add(s.schedule, 0, 0); err != nil {
		return nil, err
	}
	for _, period := range s.Periods {
		from, a := priceTime(period.From)
		until, b := priceTime(period.To)
		if !a || !b || (until != 0 && until <= from) || from == 0 && until == 0 {
			return nil, invalid
		}
		if err := add(period.schedule, from, until); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func ParsePrices(body []byte) (*PriceBook, error) {
	var p struct {
		Schema, Version int
		Currency, Unit  string
		Models          []struct {
			ID, Provider string
			Aliases      []string
			speed
			Fast, Ultrafast *speed
		}
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	invalid := errors.New("OpenAI 价表格式不符")
	if p.Schema != 2 || p.Version < 1 || p.Currency != "USD" || p.Unit != "perMillionTokens" || len(p.Models) > 4096 {
		return nil, invalid
	}
	book := &PriceBook{Version: p.Version, Models: map[string][]Band{}}
	for _, m := range p.Models {
		if m.Provider != "openai" {
			continue
		}
		for tier, s := range map[string]*speed{"standard": &m.speed, "fast": m.Fast, "ultrafast": m.Ultrafast} {
			if s == nil {
				continue
			}
			entries, err := bands(*s)
			if err != nil {
				return nil, err
			}
			for _, name := range append([]string{m.ID}, m.Aliases...) {
				key := name + "/" + tier
				if name == "" || strings.Contains(name, "/") || book.Models[key] != nil {
					return nil, invalid
				}
				book.Models[key] = entries
			}
		}
	}
	if len(book.Models) == 0 {
		return nil, invalid
	}
	return book, nil
}

// CostMicroUSD applies the context threshold to one response's total input,
// including all cache activity. Select date overrides before context bands.
// Round once per response, like the upstream samples. Counts are disjoint:
// uncached input, cached input, written cache, output including reasoning.
func (b *PriceBook) CostMicroUSD(model string, atMS int64, counts [4]int64) (int64, bool) {
	if b == nil {
		return 0, false
	}
	// Agent Speed METRICS 3.2/9: a Codex speed preference is not a
	// confirmed billed tier. Only explicit model suffixes change API value.
	// Local token-weight calibration still fits the observed speeds separately.
	tier := "standard"
	model = strings.TrimPrefix(model, "openai/")
	switch {
	case strings.HasSuffix(model, "-ultrafast"):
		model, tier = strings.TrimSuffix(model, "-ultrafast"), "ultrafast"
	case strings.HasSuffix(model, "-fast"):
		model, tier = strings.TrimSuffix(model, "-fast"), "fast"
	}
	rates, ok := b.responseRates(model+"/"+tier, atMS, counts)
	if !ok {
		return 0, false
	}
	return responseCost(rates, counts)
}

func (b *PriceBook) responseRates(key string, atMS int64, counts [4]int64) ([4]int64, bool) {
	input := counts[0] + counts[1] + counts[2]
	var chosen [4]int64
	for _, r := range b.Models[key] {
		if atMS < r.From || r.Until > 0 && atMS >= r.Until || r.Above > 0 && input <= r.Above {
			continue
		}
		chosen = r.Price
	}
	return chosen, chosen[0] != 0
}

func responseCost(chosen, counts [4]int64) (int64, bool) {
	var total int64
	for j, n := range counts {
		if n < 0 || n > 100_000_000 || n > 0 && (chosen[j] <= 0 || chosen[j] > (math.MaxInt64-Scale/2-total)/n) {
			return 0, false
		}
		total += n * chosen[j]
	}
	return (total + Scale/2) / Scale, true
}
