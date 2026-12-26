package usagestore

import (
	"math"
	"slices"
	"sync"
)

// QuotaProjection belongs to one reading. The dashboard must still check the
// service period and whether that reading is the one it is showing.
type QuotaProjection struct {
	QuotaWindow
	From, At, EmptyAt int64
}

type forecastCache struct {
	sync.Mutex
	byCard  map[string]cachedForecast
	sweepAt int64
	epoch   uint64
}
type cachedForecast struct {
	tenant     string
	projection QuotaProjection
}

// ForecastTTL bounds the lifetime of a projection in seconds from its reading.
const ForecastTTL = 15 * 60

// QuotaForecast never queries usage.db on the path of a state request.
func (s *Store) QuotaForecast(card, tenant string) QuotaProjection {
	c := &s.forecasts
	c.Lock()
	defer c.Unlock()
	if p := c.byCard[card]; tenant != "" && p.tenant == tenant {
		return p.projection
	}
	return QuotaProjection{}
}

// Called on the existing history writer, after commit. Missing or late history
// can suppress a forecast, never delay delivery of an account.
func (s *Store) updateForecast(r QuotaReading) {
	now := s.Now().Unix()
	if r.TenantID == "" || r.At > now || now-r.At >= ForecastTTL {
		return
	}
	c := &s.forecasts
	c.Lock()
	epoch := c.epoch
	c.Unlock()
	var soonest QuotaProjection
	for _, w := range r.Windows {
		if w.Remaining <= 0 || w.ResetAt <= now {
			soonest = QuotaProjection{}
			break
		}
		age := r.At - (w.ResetAt - w.Seconds)
		switch w.Seconds {
		case 18000:
			if w.Remaining > 20 || age < 80*60 {
				continue
			}
		case 604800:
			if w.Remaining > 85 || age < 86400 {
				continue
			}
		default:
			continue
		}
		run := s.forecastRun(r, w)
		if len(run) == 0 {
			continue
		}
		empty := run.emptyAt(w)
		if empty > now && (soonest.EmptyAt == 0 || empty < soonest.EmptyAt) {
			soonest = QuotaProjection{w, run[0].from, r.At, empty}
		}
	}
	c.Lock()
	defer c.Unlock()
	if epoch != c.epoch {
		return
	}
	if c.byCard == nil {
		c.byCard = make(map[string]cachedForecast)
	}
	if now >= c.sweepAt {
		for id, v := range c.byCard {
			if now-v.projection.At >= ForecastTTL {
				delete(c.byCard, id)
			}
		}
		c.sweepAt = now + ForecastTTL
	}
	if previous := c.byCard[r.AccountID].projection.At; previous > r.At && previous <= now {
		return
	}
	if soonest.EmptyAt == 0 {
		delete(c.byCard, r.AccountID)
		return
	}
	c.byCard[r.AccountID] = cachedForecast{r.TenantID, soonest}
}

func (c *forecastCache) forget(tenant string) {
	c.Lock()
	defer c.Unlock()
	c.epoch++ // An in-flight lookup must not repopulate the cache after erasure.
	for id, v := range c.byCard {
		if v.tenant == tenant {
			delete(c.byCard, id)
		}
	}
}

type quotaRun []quotaRow

// Read the contiguous tail, not the downsampled cross-owner admin chart.
// The primary key supports walking backwards up to the first break.
func (s *Store) forecastRun(r QuotaReading, w QuotaWindow) quotaRun {
	rows, err := s.db.Query(`SELECT from_at,to_at,remaining,reset_at,tenant_id FROM quota_history
 WHERE account_id=? AND window_seconds=? AND from_at<=?
 AND from_at>COALESCE((SELECT erased_before_ms/1000 FROM tenant_erasure_tombstones WHERE tenant_id=?),0)
 ORDER BY from_at DESC`, r.AccountID, w.Seconds, r.At, r.TenantID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	start := w.ResetAt - w.Seconds
	if w.Seconds == 18000 {
		start = max(start, r.At-80*60)
	}
	var run quotaRun
	next, left := r.At, w.Remaining
	for rows.Next() {
		var x quotaRow
		if rows.Scan(&x.from, &x.to, &x.remaining, &x.reset, &x.tenant) != nil {
			return nil
		}
		if len(run) == 0 && (x.to != r.At || x.remaining != w.Remaining || x.reset != w.ResetAt) {
			return nil
		}
		if x.tenant != r.TenantID || next-x.to > quotaGap || x.remaining < left ||
			x.to < w.ResetAt-w.Seconds || x.reset < w.ResetAt-quotaResetSlack || x.reset > w.ResetAt+quotaResetSlack {
			break
		}
		// Keep the sample just before the cutoff for interpolation.
		x.from = min(x.to, max(x.from, start))
		run = append(run, x)
		if x.from <= start {
			break
		}
		next, left = x.from, x.remaining
	}
	if rows.Err() != nil {
		return nil
	}
	slices.Reverse(run)
	return run
}

// A flat row spans all its samples. Between rows use elapsed time, not the
// number of readings: the scheduler can change pace at any point.
func (run quotaRun) at(t int64) float64 {
	i, _ := slices.BinarySearchFunc(run, t, func(x quotaRow, t int64) int { return int(x.to - t) })
	x := run[i]
	if x.from <= t {
		return x.remaining
	}
	prev := run[i-1]
	return prev.remaining + (x.remaining-prev.remaining)*float64(t-prev.to)/float64(x.from-prev.to)
}

func (run quotaRun) emptyAt(w QuotaWindow) int64 {
	first, last := run[0], run[len(run)-1]
	elapsed := last.to - first.from
	if w.Seconds == 604800 {
		if elapsed < 86400 {
			return 0
		}
		left := weeklyLeft(elapsed, w.ResetAt-last.to, w.Remaining, first.remaining, run.at(last.to-86400))
		if left <= 0 {
			return 0
		}
		return last.to + int64(math.Ceil(left))
	}
	// Do not manufacture three confirmations by interpolating a single drop.
	if elapsed < 80*60 || len(run) < 4 {
		return 0
	}
	var recent [9]float64
	for i := range recent {
		recent[i] = run.at(last.to - int64(i)*600)
	}
	left := fiveHourLeft(recent, w.ResetAt-last.to)
	if left <= 0 {
		return 0
	}
	return last.to + int64(math.Ceil(left))
}

func weeklyLeft(elapsed, untilReset int64, left, initial, yesterday float64) float64 {
	if elapsed < 86400 || initial-left < 15 || left <= 0 {
		return 0
	}
	speed := min((initial-left)/float64(elapsed), (yesterday-left)/86400)
	if speed <= 0 {
		return 0
	}
	eta := left / speed
	// For a distant warning, allow a slowdown worth half a week's quota.
	// Keep a near warning for smaller overruns. Neither margin shifts the date.
	if eta*10 <= float64(untilReset) || eta <= 72*3600 && speed*float64(untilReset) >= left+50 {
		return eta
	}
	return 0
}

// One estimate from each of three overlapping hours. Compare absolute
// depletion times, not the number of minutes remaining at different times.
func fiveHourLeft(recent [9]float64, untilReset int64) float64 {
	if recent[0] <= 0 || recent[0] > 20 || recent[0] > 10 && recent[6]-recent[0] > 20 {
		return 0
	}
	var eta float64
	for i := 0; i < 3; i++ {
		left := recent[i]
		half, hour := recent[i+3]-left, recent[i+6]-left
		if recent[i+1] <= left || half < 3 || hour <= 0 {
			return 0
		}
		a, b := 1800*left/half, 3600*left/hour
		offset := float64(i * 600)
		if math.Abs(a-b) > 1200 || max(a, b) > 7200 || max(a, b)+1800 >= float64(untilReset)+offset {
			return 0
		}
		estimate := (a+b)/2 - offset
		if i == 0 {
			eta = estimate
		} else if math.Abs(estimate-eta) > 1200 {
			return 0
		}
	}
	return eta
}
