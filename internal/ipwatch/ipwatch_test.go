package ipwatch

import (
	"net/netip"
	"testing"
	"time"
)

var (
	base = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	a1   = netip.MustParseAddr("203.0.113.1")
	a2   = netip.MustParseAddr("203.0.113.2")
)

func at(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

func TestJudge(t *testing.T) {
	st := func(a netip.Addr, from, to int, k Kind) Stretch { return Stretch{a, at(from), at(to), k} }
	for name, tc := range map[string]struct {
		in       []Stretch
		now      int
		same     bool
		fresh    bool
		kind     Kind
		lasted   int
		fromZero int
	}{
		"nothing":                          {nil, 100, false, false, Clear, 0, 0},
		"one address":                      {[]Stretch{st(a1, 0, 120, Hit)}, 124, false, true, Hit, 120, 0},
		"counts to the latest sample only": {[]Stretch{st(a1, 0, 110, Hit)}, 124, false, true, Hit, 110, 0},
		"no sample for long":               {[]Stretch{st(a1, 0, 100, Hit)}, 116, false, false, Hit, 100, 0},
		"another listed address goes on":   {[]Stretch{st(a2, 65, 130, Hit), st(a1, 0, 60, Hit)}, 131, false, true, Hit, 130, 0},
		"but not for a score":              {[]Stretch{st(a2, 65, 130, Hit), st(a1, 0, 60, Hit)}, 131, true, true, Hit, 65, 65},
		"one good sample starts over":      {[]Stretch{st(a1, 70, 130, Hit), st(a2, 65, 65, Clear), st(a1, 0, 60, Hit)}, 131, false, true, Hit, 60, 70},
		"an unsure one as well":            {[]Stretch{st(a1, 70, 130, Hit), st(a2, 65, 65, Unsure), st(a1, 0, 60, Hit)}, 131, false, true, Hit, 60, 70},
		"three rounds may be missing":      {[]Stretch{st(a1, 75, 130, Hit), st(a1, 0, 60, Hit)}, 131, false, true, Hit, 130, 0},
		"but not more":                     {[]Stretch{st(a1, 76, 130, Hit), st(a1, 0, 60, Hit)}, 131, false, true, Hit, 54, 76},
		"clear and unsure are both not hit": {[]Stretch{st(a2, 65, 130, Unsure), st(a1, 30, 60, Clear), st(a1, 0, 25, Hit)}, 131,
			false, true, Unsure, 100, 30},
	} {
		v := Judge(tc.in, at(tc.now), tc.same)
		if v.Fresh != tc.fresh || v.Now != tc.kind || v.For != time.Duration(tc.lasted)*time.Second || len(tc.in) > 0 && !v.Since.Equal(at(tc.fromZero)) {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

// What two real computers behind a proxy that loses packets reported after they
// had left a listed country, in seconds. Neither ever had a minute in one piece.
var (
	lossyA = [][2]int{{0, 20}, {36, 36}, {45, 61}, {81, 81}, {90, 96}, {106, 112}, {126, 126}, {137, 137}}
	lossyB = [][2]int{{0, 17}, {36, 41}, {73, 73}, {83, 83}, {93, 93}, {103, 103}}
)

func TestRecovered(t *testing.T) {
	good := func(seen [][2]int, before ...Stretch) (out []Stretch) {
		out = append(out, before...)
		for _, s := range seen {
			out = append([]Stretch{{a1, at(s[0]), at(s[1]), Clear}}, out...)
		}
		return out
	}
	hit := func(from, to int) Stretch { return Stretch{a2, at(from), at(to), Hit} }
	for name, tc := range map[string]struct {
		in   []Stretch
		want int
	}{
		"nothing":                         {nil, 0},
		"in one piece":                    {good([][2]int{{0, 60}}), 60},
		"a listed one now":                {[]Stretch{hit(70, 75), {a1, at(0), at(65), Clear}}, 0},
		"a listed one starts it over":     {good([][2]int{{70, 90}}, hit(65, 65), Stretch{a1, at(0), at(60), Clear}), 20},
		"the way over does not count":     {good([][2]int{{10, 30}}, hit(-60, 0)), 20},
		"a short gap counts":              {good([][2]int{{0, 20}, {35, 55}}), 55},
		"of a longer one only a part":     {good([][2]int{{0, 20}, {80, 100}}), 55},
		"after a long one it starts over": {good([][2]int{{0, 50}, {171, 191}}), 20},
		"unsure is not listed":            {[]Stretch{{a2, at(25), at(60), Unsure}, {a1, at(0), at(20), Clear}}, 60},
		"the first real one":              {good(lossyA, hit(-90, -5)), 131},
		"the second real one":             {good(lossyB, hit(-16, -6)), 82},
		"a clock that was put back":       {[]Stretch{{a1, at(40), at(30), Clear}, {a1, at(0), at(50), Clear}}, 50},
	} {
		if got := Recovered(tc.in); got != time.Duration(tc.want)*time.Second {
			t.Errorf("%s: %v, want %d s", name, got, tc.want)
		}
	}
	// Such a network never has the time in one piece, also not after an hour.
	for _, seen := range [][][2]int{lossyA, lossyB} {
		if v := Judge(good(seen), at(seen[len(seen)-1][1]), false); v.For >= time.Minute {
			t.Error("not a test of the gaps", v)
		}
	}
}

// Losing samples makes nobody a computer that was in a listed country for longer.
func TestGapsStillEndASeriesOfHits(t *testing.T) {
	if v := Judge([]Stretch{{a1, at(76), at(130), Hit}, {a1, at(0), at(60), Hit}}, at(131), false); v.For != 54*time.Second {
		t.Fatal(v)
	}
}

// A clock that was put back must not make a series longer than it was.
func TestJudgeAfterClockChange(t *testing.T) {
	v := Judge([]Stretch{{a1, at(50), at(40), Hit}}, at(41), false)
	if v.For != 0 {
		t.Fatal(v)
	}
}

func TestRegion(t *testing.T) {
	listed := func(iso string) bool { return iso == "CN" || iso == "HK" }
	for _, tc := range []struct {
		local, other string
		want         Kind
	}{
		{"CN", "", Hit}, {"CN", "CN", Hit}, {"CN", "HK", Unsure}, {"HK", "CN", Unsure}, {"CN", "JP", Unsure}, {"JP", "CN", Unsure},
		{"JP", "", Clear}, {"JP", "US", Unsure}, {"TW", "", Clear}, {"", "", Unsure}, {"", "CN", Unsure}, {"", "JP", Unsure},
	} {
		if got := Region(listed, tc.local, tc.other); got != tc.want {
			t.Errorf("%q %q: %v, want %v", tc.local, tc.other, got, tc.want)
		}
	}
}

func TestScore(t *testing.T) {
	n := func(v int) *int { return &v }
	for _, tc := range []struct {
		score *int
		age   time.Duration
		want  Kind
	}{
		{nil, 0, Unsure}, {n(59), 0, Hit}, {n(60), 0, Clear}, {n(0), 0, Hit}, {n(59), MaxAge, Hit}, {n(59), MaxAge + 1, Unsure}, {n(100), MaxAge + 1, Unsure},
	} {
		if got := Score(tc.score, base.Add(-tc.age), base, 60); got != tc.want {
			t.Errorf("%v %v: %v, want %v", tc.score, tc.age, got, tc.want)
		}
	}
	if Score(n(1), time.Time{}, base, 60) != Unsure {
		t.Error("an answer that does not say how old it is must not count")
	}
}

func TestLimit(t *testing.T) {
	for hosting, want := range map[int]int{0: -1, 1: -1, 9: -1, 10: 5, 25: 5, 29: 5, 30: 6, 100: 20} {
		if got := Limit(hosting); got != want {
			t.Errorf("%d: %d, want %d", hosting, got, want)
		}
	}
}
