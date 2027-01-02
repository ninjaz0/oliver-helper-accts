package budget

import "testing"

func TestPersonalRates(t *testing.T) {
	b := &PriceBook{Models: map[string][]Band{"gpt-5/standard": {{Price: [4]int64{1250000, 125000, 1250000, 10000000}}}}}
	for _, tc := range []struct {
		model, tier string
		counts      [4]int64
		want        int64
	}{
		{"gpt-5.6", "default", [4]int64{1000, 1000, 1000, 1000}, 40500},
		{"gpt-6.3-astra", "priority", [4]int64{1000, 1000, 0, 1000}, 96800},
		{"gpt-6.2-astra-fast", "fast", [4]int64{1000}, 16000},
		{"gpt-6.2-sol", "ultrafast", [4]int64{1000}, 12000},
		{"gpt-6.1-sol", "standard", [4]int64{272001}, 544002},
		{"gpt-6.1-sol", "priority", [4]int64{272001}, 1360005},
		{"gpt-6.1-terra", "fast", [4]int64{0, 1000}, 125},
		{"gpt-6-luna", "fast", [4]int64{0, 1000}, 25},
		{"gpt-6-astra-ultrafast", "default", [4]int64{0, 0, 0, 1000}, 400000},
	} {
		if got, estimated, ok := b.PersonalMicroUSD(tc.model, tc.tier, 0, tc.counts); !ok || estimated || got != tc.want {
			t.Fatal(tc, got, ok)
		}
	}
}

func TestStandardEstimate(t *testing.T) {
	b := &PriceBook{Models: map[string][]Band{"gpt-5/standard": {{Price: [4]int64{1250000, 125000, 2500000, 10000000}}}}}
	for _, tc := range []struct {
		model, tier string
		want        int64
	}{
		{"gpt-6.3-astra", "", 8000},
		{"gpt-6.3-astra", "ultrafast", 8000},
		{"gpt-6-sol", "", 2000},
		{"gpt-6-luna", "", 100},
		{"gpt-5.6-luna", "fast", 200},
		{"gpt-6-sol", "other", 2000},
		{"gpt-5", "default", 1250},
	} {
		counts := [4]int64{500, 0, 500, 0}
		if got, estimated, ok := b.PersonalMicroUSD(tc.model, tc.tier, 0, counts); !ok || !estimated || got != tc.want {
			t.Error(tc, got, ok)
		}
		if got, ok := b.ReferenceMicroUSD(tc.model, tc.tier, 0, counts); !ok || got != tc.want {
			t.Error(tc, got, ok)
		}
	}
	if _, _, ok := b.PersonalMicroUSD("unknown", "", 0, [4]int64{1}); ok {
		t.Fatal("unknown model priced")
	}
}

func TestWrittenInputChargedOnce(t *testing.T) {
	b := &PriceBook{}
	for _, counts := range [][4]int64{{1000, 80000, 19000, 1000}, {20000, 80000, 0, 1000}} {
		if got, _, ok := b.PersonalMicroUSD("gpt-6.3-astra", "default", 0, counts); !ok || got != 232000 {
			t.Error(counts, got, ok)
		}
		if got, ok := b.ReferenceMicroUSD("gpt-6.3-astra", "priority", 0, counts); !ok || got != 464000 {
			t.Error(counts, got, ok)
		}
	}
}
