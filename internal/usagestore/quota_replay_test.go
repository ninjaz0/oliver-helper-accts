package usagestore

import (
	"math"
	"os"
	"slices"
	"testing"
)

// One reading every ten minutes. Only the generator sees the whole period.
// Keep the same stream as the design experiment, including its random start.
type quotaSeed uint32

func (s *quotaSeed) draw() float64 {
	*s = 1664525*(*s) + 1013904223
	return float64(*s) / 4294967296
}
func (s *quotaSeed) pick(n int) int { return int(float64(n) * s.draw()) }

var quotaPatterns = []string{"steady", "short sessions", "burst", "break", "variable", "front loaded", "back loaded"}

func (s *quotaSeed) curve(h []float64, pattern int, exhausted bool) (start int, demand float64) {
	u := s.draw()
	demand = 50 + 49*u
	if exhausted {
		demand = 101 + 79*u
	}
	day, start := s.pick(7), s.pick(144)
	var daily [8]float64
	for i := range daily {
		daily[i] = .3 + 1.4*s.draw()
	}
	shift, duration := 2+3*s.draw(), 12+s.pick(13)
	burst, length, mult := 1+s.pick(720), 6+s.pick(18), 3+5*s.draw()
	stop, change, pause := 8+s.pick(15), 9+s.pick(11), 10+s.pick(15)
	n := len(h) - 1
	h[0] = 0
	for j := range n {
		d, clock := (j+start)/144, (j+start)%144
		rate := 1.
		if n == 1008 {
			switch pattern {
			case 1:
				if clock < 108 || clock >= 108+duration {
					rate = 0
				}
			case 2:
				if j >= burst && j < burst+length {
					rate = mult
				}
			case 3:
				if (day+d)%7 >= 5 || clock < 54 || clock >= 102 {
					rate = 0
				}
			case 4:
				rate = daily[d]
			case 5, 6:
				if (float64(j)/144 < shift) == (pattern == 5) {
					rate = mult
				}
			}
		} else {
			switch pattern {
			case 1:
				if j >= stop {
					rate = 0
				}
			case 2, 6:
				if j >= change {
					rate = mult
				}
			case 3:
				if j >= pause && j < pause+6 {
					rate = 0
				}
			case 4:
				rate = daily[j/6]
			case 5:
				if j < change {
					rate = mult
				}
			}
		}
		h[j+1] = h[j] + rate*(.8+.4*s.draw())
	}
	for j := range h {
		h[j] = max(0, 100-math.Round(demand*h[j]/h[n]))
	}
	return start, demand
}

type replayStats struct {
	cycles, shown, correct, exact, falseAlarms, near, nearFalse int
	withinHalfHour, earlyHalfHour, far, farExact, farClose      int
	lead                                                        []int
}

func (r *replayStats) add(start, zero, at int, seconds float64, demand float64) {
	if zero < 0 {
		if demand >= 90 {
			r.near++
			if at > 0 {
				r.nearFalse++
			}
		}
		if at > 0 {
			r.falseAlarms++
		}
		return
	}
	r.cycles++
	if at == 0 {
		return
	}
	r.shown++
	r.lead = append(r.lead, (zero-at)*10)
	diff := (start+zero)/144 - ((start+at)*600+int(math.Ceil(seconds)))/86400
	if math.Abs(float64(zero-at)*600-seconds) <= 1800 {
		r.withinHalfHour++
	}
	if zero-at >= 3 {
		r.earlyHalfHour++
	}
	if seconds > 48*3600 {
		r.far++
		if diff == 0 {
			r.farExact++
		}
		if diff >= -1 && diff <= 1 {
			r.farClose++
		}
	}
	if diff == 0 {
		r.exact++
	}
	if diff >= -1 && diff <= 1 {
		r.correct++
	}
}

// A missed cycle contributes zero. Excluding short leads must not improve the
// median across people who run out. lead is sorted and omits those zeroes.
func (r *replayStats) median(count int) int {
	if count == 0 {
		return 0
	}
	value := func(index int) int {
		index -= count - r.shown
		if index < 0 {
			return 0
		}
		return r.lead[index]
	}
	return (value((count-1)/2) + value(count/2)) / 2
}

func (r *replayStats) log(t *testing.T, name string, weekly bool) {
	t.Helper()
	slices.Sort(r.lead)
	lead, all := r.median(r.shown), r.median(r.cycles)
	t.Logf("%s: shown %d/%d, lead %d min (%d with misses), false %d/%d, near %d/%d", name, r.shown, r.cycles, lead, all, r.falseAlarms, r.cycles, r.nearFalse, r.near)
	if weekly {
		t.Logf("same day %d, ±1 day %d, of which >48h %d/%d/%d (same/close/shown)", r.exact, r.correct, r.farExact, r.farClose, r.far)
	} else {
		t.Logf("within half hour %d, warned at least half hour ahead %d", r.withinHalfHour, r.earlyHalfHour)
	}
}

// ACCTS_FORECAST_REPLAY=1 go test ./internal/usagestore -run TestQuotaReplay -v
func TestQuotaReplay(t *testing.T) {
	n := 100
	full := os.Getenv("ACCTS_FORECAST_REPLAY") == "1"
	if full {
		n = 2000
	}
	for _, size := range []int{1008, 30} {
		var seed quotaSeed = 20261227
		var total replayStats
		var alternatives [4]replayStats
		h := make([]float64, size+1)
		for k, name := range quotaPatterns {
			var group replayStats
			for _, out := range []bool{false, true} {
				for z := 0; z < n; z++ {
					start, target := seed.curve(h, k, out)
					zero := slices.Index(h, 0)
					if zero == size { // first zero at reset is unobservable
						z--
						continue
					}
					var at int
					var eta float64
					var times [4]int
					var predictions [4]float64
					for j := 8; j < size && h[j] > 0; j++ {
						remaining := int64((size - j) * 600)
						if size == 30 {
							var recent [9]float64
							for i := range recent {
								recent[i] = h[j-i]
							}
							if eta = fiveHourLeft(recent, remaining); eta > 0 {
								at = j
								break
							}
							continue
						}
						if j < 144 {
							continue
						}
						elapsed := int64(j * 600)
						if at == 0 {
							eta = weeklyLeft(elapsed, remaining, h[j], h[0], h[j-144])
							if eta > 0 {
								at = j
							}
						}
						if !full || h[j] > 85 {
							continue
						}
						speed := min((100-h[j])/float64(elapsed), (h[j-144]-h[j])/86400)
						if speed <= 0 {
							continue
						}
						for i, divisor := range []float64{2, 3, 4, 6} {
							if times[i] == 0 && h[j]/speed*divisor <= float64(remaining) {
								times[i] = j
								predictions[i] = h[j] / speed
							}
						}
					}
					group.add(start, zero, at, eta, target)
					total.add(start, zero, at, eta, target)
					if full && size == 1008 {
						for i := range alternatives {
							alternatives[i].add(start, zero, times[i], predictions[i], target)
						}
					}
				}
			}
			group.log(t, name, size == 1008)
			if group.shown < n/2 {
				t.Errorf("no useful warning for %s", name)
			}
		}
		total.log(t, "selected", size == 1008)
		if size == 30 {
			if total.shown*4 < 3*total.cycles || total.falseAlarms*100 > 5*total.cycles || total.withinHalfHour*10 < 9*total.shown {
				t.Error("five-hour replay regressed")
			}
			continue
		}
		// The small sample has more variation around zero. Check the
		// all-cycle median on the full set used to select the policy.
		if total.shown*10 < 9*total.cycles || total.median(total.shown) < 1440 || full && total.median(total.cycles) < 1440 {
			t.Error("weekly warnings too rare or too late")
		}
		if full {
			for i, name := range []string{"1/2", "1/3", "1/4", "1/6"} {
				alternatives[i].log(t, name, true)
			}
		}
		if total.falseAlarms*100 > 5*total.cycles || total.nearFalse*100 > 12*total.near {
			t.Error("too many false warnings")
		}
	}
}
