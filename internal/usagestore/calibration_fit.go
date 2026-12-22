package usagestore

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
)

const maxValidationError = 0.15

func fitPlus(weeks []plusWeek, prices *budget.PriceBook) budget.Calibration {
	var c budget.Calibration
	if len(weeks) == 0 {
		c.Reason = "尚无合格 Plus 周样本。需同段高可信用量、连续采集状态及至少 10 个百分点的周用量变化"
		return c
	}
	sort.Slice(weeks, func(i, j int) bool {
		if weeks[i].reset == weeks[j].reset {
			return weeks[i].account < weeks[j].account
		}
		return weeks[i].reset < weeks[j].reset
	})
	accounts := map[string]bool{}
	for _, w := range weeks {
		accounts[w.account] = true
		for _, r := range w.rows {
			if c.FromAt == 0 || r.startMs/1000 < c.FromAt {
				c.FromAt = r.startMs / 1000
			}
			c.ToAt = max(c.ToAt, r.endMs/1000)
		}
	}
	c.Accounts = len(accounts)
	c.Samples = len(weeks)

	// Hold out the most recent completed week. No training observation may
	// overlap it. Where possible keep an entire account out of the fit, too.
	latest := weeks[len(weeks)-1]
	var train, validation, independent []plusWeek
	for _, w := range weeks {
		if w.reset == latest.reset {
			validation = append(validation, w)
		}
		if w.reset <= latest.reset-plusWeekSeconds {
			train = append(train, w)
			if w.account != latest.account {
				independent = append(independent, w)
			}
		}
	}
	if spansTwoWeeks(independent) {
		train = independent
	}
	if !spansTwoWeeks(train) {
		c.Reason = "需至少两个完整训练周和后续一个独立验证周"
		return c
	}
	groups := map[measurementKey][]plusInterval{}
	for _, w := range train {
		for _, r := range w.rows {
			groups[r.key] = append(groups[r.key], r)
		}
	}
	var keys []measurementKey
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].model == keys[j].model {
			return keys[i].tier < keys[j].tier
		}
		return keys[i].model < keys[j].model
	})
	// A separate model/speed fit prevents a high-volume combination from
	// silently supplying coefficients to an underdetermined one.
	var reference float64
	var n int
	fitted := map[measurementKey][4]float64{}
	for _, k := range keys {
		coef, ok := fitRates(groups[k])
		if !ok || !hasHoldout(validation, k, coef) {
			continue
		}
		fitted[k] = coef
		if k.tier == "standard" && coef[0] > 0 && len(groups[k]) > n {
			n, reference, c.Reference = len(groups[k]), coef[0], k.model
		}
	}
	if reference == 0 {
		c.Reason = "标准速度的净输入、缓存和输出权重缺少独立变化或留出验证，暂不能发布"
		return c
	}
	for _, k := range keys {
		coef, ok := fitted[k]
		if !ok {
			continue
		}
		var v [4]int64
		for j, x := range coef {
			u := math.Round(x / reference * float64(budget.Scale))
			if x > 0 && (u < 1 || u >= math.MaxInt64 || math.IsNaN(u)) {
				ok = false
				break
			}
			v[j] = int64(u)
		}
		if ok {
			c.Weights = append(c.Weights, budget.Weight{Model: k.model, ServiceTier: k.tier, Input: v[0], Cached: v[1], CacheWrite: v[2], Output: v[3]})
		}
	}
	// One capacity per physical account-week. Account-level medians give
	// each selected account the same influence regardless of reporting rate.
	byAccount := map[string][]float64{}
	var qualified []plusWeek
	for _, w := range train {
		totals, _ := measureWeek(w, &c)
		if totals.actual < minWeeklyChange {
			continue
		}
		qualified = append(qualified, w)
		capacity := 100 * totals.units / totals.actual
		if capacity < 1 || capacity >= math.MaxInt64 || math.IsNaN(capacity) {
			c.Reason = "Plus 容量超出可安全计算的范围"
			return c
		}
		rounded := int64(math.Round(capacity))
		if c.MinCapacity == 0 || rounded < c.MinCapacity {
			c.MinCapacity = rounded
		}
		c.MaxCapacity = max(c.MaxCapacity, rounded)
		byAccount[w.account] = append(byAccount[w.account], capacity)
	}
	if !spansTwoWeeks(qualified) {
		c.Reason = "可验证模型覆盖不足两个训练周"
		return c
	}
	var medians []float64
	for _, v := range byAccount {
		medians = append(medians, median(v))
	}
	c.Capacity = int64(math.Round(median(medians)))
	var all validationError
	perGroup := map[measurementKey]validationError{}
	for _, w := range validation {
		total, groups := measureWeek(w, &c)
		if total.actual < minWeeklyChange {
			continue
		}
		c.ValidationSamples++
		all = all.add(total, c.Capacity)
		for k, v := range groups {
			perGroup[k] = perGroup[k].add(v, c.Capacity)
		}
	}
	if c.ValidationSamples == 0 || len(perGroup) != len(c.Weights) {
		c.Reason = "验证周的已覆盖模型用量不足"
		return c
	}
	c.Error = all.diff / all.actual
	if c.Error > maxValidationError {
		c.Reason = "留出周的预测误差超过 15%"
		return c
	}
	for _, e := range perGroup {
		if e.diff/e.actual > maxValidationError {
			c.Reason = "部分模型或速度的验证误差超过 15%"
			return c
		}
	}
	// Derive a comparable API value from the same priced training intervals,
	// without changing local metering weights or leaking the holdout into the fit.
	if prices != nil {
		c.WeeklyMicroUSD = weeklyAPIValue(qualified, &c)
		if c.WeeklyMicroUSD > 0 {
			c.PriceVersion = prices.Version
		}
	}
	// Version only the arithmetic, not changing sample counts or account IDs.
	raw, _ := json.Marshal([]any{c.Reference, c.Capacity, c.Weights, c.WeeklyMicroUSD, c.PriceVersion})
	sum := sha256.Sum256(raw)
	c.Version = fmt.Sprintf("plus-%x", sum[:10])
	c.Ready = true
	if c.Accounts == 1 {
		c.Reason = "仅完成单账号跨周验证"
	}
	return c
}

func weeklyAPIValue(weeks []plusWeek, c *budget.Calibration) int64 {
	grouped := map[string][]float64{}
	for _, w := range weeks {
		var total int64
		var points float64
		for _, row := range w.rows {
			if _, ok := weightsFor(c, row.key.model, row.key.tier); !ok {
				continue
			}
			if row.unpriced || row.microUSD > math.MaxInt64-total {
				return 0
			}
			total += row.microUSD
			points += row.points
		}
		if points < minWeeklyChange || total <= 0 {
			return 0
		}
		projection := float64(total) * 100 / points
		if projection >= math.MaxInt64 || math.IsNaN(projection) {
			return 0
		}
		grouped[w.account] = append(grouped[w.account], projection)
	}
	var values []float64
	for _, v := range grouped {
		values = append(values, median(v))
	}
	if len(values) == 0 {
		return 0
	}
	return int64(math.Round(median(values)))
}

func spansTwoWeeks(weeks []plusWeek) bool {
	return len(weeks) >= 2 && weeks[len(weeks)-1].reset-weeks[0].reset >= plusWeekSeconds
}

func hasHoldout(weeks []plusWeek, key measurementKey, coef [4]float64) bool {
	var seen [4]bool
	for _, w := range weeks {
		for _, r := range w.rows {
			if r.key == key {
				for i, n := range r.counts {
					if n > 0 && coef[i] == 0 {
						return false
					}
					seen[i] = seen[i] || n > 0
				}
			}
		}
	}
	for i, v := range coef {
		if v > 0 && !seen[i] {
			return false
		}
	}
	return true
}

type measurement struct{ units, actual float64 }
type validationError struct{ diff, actual float64 }

func (e validationError) add(m measurement, cap int64) validationError {
	e.diff += math.Abs(m.units*100/float64(cap) - m.actual)
	e.actual += m.actual
	return e
}

func measureWeek(w plusWeek, c *budget.Calibration) (measurement, map[measurementKey]measurement) {
	var total measurement
	groups := map[measurementKey]measurement{}
	for _, r := range w.rows {
		weights, ok := weightsFor(c, r.key.model, r.key.tier)
		if !ok {
			continue
		}
		var units float64
		for i, v := range r.counts {
			units += v * float64(weights[i]) / float64(budget.Scale)
		}
		total.units += units
		total.actual += r.points
		g := groups[r.key]
		g.units += units
		g.actual += r.points
		groups[r.key] = g
	}
	return total, groups
}

func median(v []float64) float64 {
	sort.Float64s(v)
	n := len(v)
	return (v[n/2] + v[(n-1)/2]) / 2
}

// Solve a four-variable nonnegative least-squares fit with no intercept.
// A strictly positive unconstrained solution is also the NNLS solution.
// Otherwise at least one observed component would have zero price at the
// constrained optimum. Reject that combination rather than charging zero.
// Column scaling and a rank check reject confounded token components.
func fitRates(rows []plusInterval) ([4]float64, bool) {
	var m [4][5]float64
	var scale, coef [4]float64
	for _, r := range rows {
		for i, x := range r.counts {
			for j, y := range r.counts {
				m[i][j] += x * y
			}
			m[i][4] += x * r.points
		}
	}
	active := 0
	for i := range scale {
		scale[i] = math.Sqrt(m[i][i])
		if scale[i] == 0 {
			m[i][i], scale[i] = 1, 1
		} else {
			active++
		}
	}
	if active == 0 || len(rows) < active {
		return coef, false
	}
	for i := range m {
		for j := range scale {
			m[i][j] /= scale[i] * scale[j]
		}
		m[i][4] /= scale[i]
	}
	for i := range m {
		pivot := m[i][i]
		if pivot < 1e-6 {
			return coef, false
		}
		for j := i; j <= 4; j++ {
			m[i][j] /= pivot
		}
		for k := range m {
			if k == i {
				continue
			}
			factor := m[k][i]
			for j := i; j <= 4; j++ {
				m[k][j] -= factor * m[i][j]
			}
		}
	}
	for i := range coef {
		v := m[i][4] / scale[i]
		if v > 0 && !math.IsInf(v, 0) {
			coef[i] = v
			active--
		}
	}
	return coef, active == 0
}
