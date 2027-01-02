package usagestore

import (
	"database/sql"
	"errors"
	"math"
	"math/big"
	"sort"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

// A report may arrive late. Its timestamp cannot fall in the reporting grace
// interval or in the future. Activation ranges are more precise than ClosedAt.
func (g GrantAuth) chargeable(e usage.WireUsageEvent, receivedMs int64) bool {
	if g.Kind != "share" || e.Quality != usage.QualityObservedHigh || e.LoggedMs > receivedMs {
		return false
	}
	if g.EndsAt > 0 && e.LoggedMs >= g.EndsAt*1000 {
		return false
	}
	active := func(from, to int64) bool {
		return from > 0 && e.LoggedMs >= from && (to == 0 || e.LoggedMs < to)
	}
	if len(g.ActiveRanges) == 0 {
		return active(g.ActiveFromMs, g.ActiveToMs) && (g.ClosedAt == 0 || e.LoggedMs < g.ClosedAt*1000)
	}
	for _, span := range g.ActiveRanges {
		if active(span[0], span[1]) {
			return true
		}
	}
	return false
}

func bumpBudgetRevision(tx *sql.Tx, tenant string) error {
	_, err := tx.Exec(`INSERT INTO budget_revision(tenant_id, revision) VALUES(?,1)
	    ON CONFLICT(tenant_id) DO UPDATE SET revision=revision+1`, tenant)
	return err
}

// BudgetTotals takes a single consistent snapshot across all supplied rules.
// It uses the immutable, de-duplicated event ledger, independent of reporting
// buckets that can change ownership following a cross-device duplicate.
func (s *Store) BudgetTotals(windows []budget.Window) ([]budget.Total, error) {
	out := make([]budget.Total, len(windows))
	if len(windows) == 0 {
		return out, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cutoff := s.Now().UnixMilli() - retentionMs
	for i, w := range windows {
		if out[i], err = windowTotal(tx, w, cutoff, nil); err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}

type UnmeteredUsage struct {
	Model       string `json:"model"`
	ServiceTier string `json:"serviceTier"`
	Reason      string `json:"reason"`
	Tokens      int64  `json:"tokens"`
}

type missingUsage map[[3]string]int64

func (m missingUsage) add(model, tier, reason string, counts ...int64) {
	if m == nil {
		return
	}
	for _, n := range counts {
		m[[3]string{model, tier, reason}] += n
	}
}

// BudgetReview collects diagnostics on demand, outside the periodic reconciler.
func (s *Store) BudgetReview(w budget.Window) (budget.Total, []UnmeteredUsage, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return budget.Total{}, nil, err
	}
	defer tx.Rollback()
	missing := missingUsage{}
	total, err := windowTotal(tx, w, s.Now().UnixMilli()-retentionMs, missing)
	if err != nil {
		return budget.Total{}, nil, err
	}
	items := make([]UnmeteredUsage, 0, len(missing))
	for key, n := range missing {
		items = append(items, UnmeteredUsage{Model: key[0], ServiceTier: key[1], Reason: key[2], Tokens: n})
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.ServiceTier != b.ServiceTier {
			return a.ServiceTier < b.ServiceTier
		}
		return a.Reason < b.Reason
	})
	return total, items, nil
}

func windowTotal(tx *sql.Tx, w budget.Window, cutoff int64, missing missingUsage) (budget.Total, error) {
	var t budget.Total
	if strings.TrimSpace(w.TenantID) == "" || strings.TrimSpace(w.TargetID) == "" ||
		(w.Scope != "account" && w.Scope != "pool") || w.FromMs < 0 || (w.ToMs != 0 && w.ToMs <= w.FromMs) {
		return t, errors.New("usagestore: invalid budget window")
	}
	var erased int64
	err := tx.QueryRow(`SELECT COALESCE((SELECT revision FROM budget_revision WHERE tenant_id=?1),0),
	    COALESCE((SELECT erased_before_ms FROM tenant_erasure_tombstones WHERE tenant_id=?1),0)`, w.TenantID).Scan(&t.Revision, &erased)
	if err != nil {
		return t, err
	}
	if erased > 0 && w.FromMs <= erased {
		t.Unknown, t.UnknownReason = true, budget.ReasonErased
		return t, nil
	}
	if w.Calibration != nil && w.Calibration.Radar != nil {
		return radarTotal(tx, w, t, cutoff, missing)
	}
	if c := w.Calibration; c != nil && (!c.Ready || c.Capacity <= 0 || len(c.Weights) == 0) {
		t.Unknown, t.UnknownReason = true, budget.ReasonMissingBaseline
		return t, nil
	}

	for _, boundary := range []int64{w.FromMs, w.ToMs} {
		if err := splitBudgetHour(tx, w.TenantID, boundary, cutoff); err != nil {
			return t, err
		}
	}
	end := w.ToMs
	if end == 0 {
		end = math.MaxInt64
	}
	field := "account_id"
	if w.Scope == "pool" {
		field = "pool_id"
	}
	// Mark a split through historical data that was never registered while
	// the raw data existed. Never round a requested scope to a nearby hour.
	rows, err := tx.Query(`
	SELECT model,service_tier,SUM(net),SUM(cached),SUM(written),SUM(outp),
	           MAX(first_ms<?3 OR last_ms>=?4)
	  FROM budget_rollup
	  WHERE model<>'codex-auto-review' AND tenant_id=?1 AND `+field+`=?2 AND last_ms>=?3 AND first_ms<?4
	    AND start_ms>=?5 AND start_ms<?4
	  GROUP BY model,service_tier`, w.TenantID, w.TargetID, w.FromMs, end, w.FromMs/3600000*3600000)
	if err != nil {
		return t, err
	}
	defer rows.Close()
	var units big.Int
	for rows.Next() {
		var model, tier string
		var values [4]int64
		var partial bool
		if err := rows.Scan(&model, &tier, &values[0], &values[1], &values[2], &values[3], &partial); err != nil {
			return t, err
		}
		weights, ok := weightsFor(w.Calibration, model, tier)
		if partial {
			t.Unknown, t.UnknownReason = true, budget.ReasonIncompleteWindow
			continue
		}
		if !ok {
			missing.add(model, tier, budget.ReasonMissingWeight, values[:]...)
			if !t.Unknown {
				t.Unknown, t.UnknownReason = true, budget.ReasonMissingWeight
			}
			continue
		}
		for i, n := range values {
			if n > 0 && weights[i] <= 0 {
				missing.add(model, tier, budget.ReasonMissingWeight, n)
				if !t.Unknown {
					t.Unknown, t.UnknownReason = true, budget.ReasonMissingWeight
				}
				continue
			}
			var amount big.Int
			amount.Mul(big.NewInt(n), big.NewInt(weights[i]))
			units.Add(&units, &amount)
		}
	}
	if err := rows.Err(); err != nil {
		return t, err
	}
	// One division after the entire sum: sub-unit cache hits accumulate and
	// a positive integer cap is reached exactly when the true amount crosses it.
	units.Quo(&units, big.NewInt(budget.Scale))
	if !units.IsInt64() {
		return t, errors.New("usagestore: budget total overflow")
	}
	t.Used = units.Int64()
	return t, nil
}

// Radar allowances are weekly. Price the original deduplicated responses,
// not the hourly roll-up: long context and rounding apply per response.
func radarTotal(tx *sql.Tx, w budget.Window, t budget.Total, cutoff int64, missing missingUsage) (budget.Total, error) {
	c := w.Calibration
	if !c.Ready || c.Capacity <= 0 {
		t.Unknown, t.UnknownReason = true, budget.ReasonMissingBaseline
		return t, nil
	}
	if c.Prices == nil || c.Prices.Version != c.PriceVersion || c.Radar.PriceVersion != c.PriceVersion {
		t.Unknown, t.UnknownReason = true, budget.ReasonMissingPrice
		return t, nil
	}
	if w.ToMs == 0 || w.ToMs-w.FromMs > 7*86400000 || w.FromMs < cutoff {
		t.Unknown, t.UnknownReason = true, budget.ReasonIncompleteWindow
		return t, nil
	}
	// A tenant revision alone cannot prove that a cached amount used this
	// exact start, end, target and price book. Reprice the bounded week.
	field := "account_id"
	if w.Scope == "pool" {
		field = "pool_id"
	}
	rows, err := tx.Query(`SELECT model,service_tier,logged_ms,net,cached,written,outp FROM budget_source
		WHERE model<>'codex-auto-review' AND tenant_id=? AND `+field+`=? AND logged_ms>=? AND logged_ms<?`, w.TenantID, w.TargetID, w.FromMs, w.ToMs)
	if err != nil {
		return t, err
	}
	defer rows.Close()
	for rows.Next() {
		var model, tier string
		var at int64
		var counts [4]int64
		if err := rows.Scan(&model, &tier, &at, &counts[0], &counts[1], &counts[2], &counts[3]); err != nil {
			return t, err
		}
		var amount int64
		var ok bool
		switch c.Tariff {
		case "":
			amount, ok = c.Prices.CostMicroUSD(model, at, counts)
		case budget.Personal202701:
			var estimated bool
			amount, estimated, ok = c.Prices.PersonalMicroUSD(model, tier, at, counts)
			t.Estimated = t.Estimated || estimated
		}
		if !ok {
			missing.add(model, tier, budget.ReasonMissingPrice, counts[:]...)
			t.Unknown, t.UnknownReason = true, budget.ReasonMissingPrice
			continue
		}
		if amount > math.MaxInt64-t.Used {
			missing.add(model, tier, budget.ReasonOverflow, counts[:]...)
			if !t.Unknown {
				t.Unknown, t.UnknownReason = true, budget.ReasonOverflow
			}
			continue
		}
		t.Used += amount
	}
	return t, rows.Err()
}

// Split only on the first registration of a non-calendar boundary. This
// also covers a race where the first usage upload beats rule reconciliation.
// A normal refresh reads compact totals without rescanning raw events.
func splitBudgetHour(tx *sql.Tx, tenant string, boundary, cutoff int64) error {
	const hour = 3600000
	start := boundary / hour * hour
	if start == boundary || start < cutoff {
		return nil
	}
	res, err := tx.Exec("INSERT OR IGNORE INTO budget_boundary(tenant_id,at_ms) VALUES(?,?)", tenant, boundary)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); n == 0 || err != nil {
		return err
	}
	var dirty bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM budget_rollup WHERE tenant_id=?
		AND start_ms>=? AND start_ms<? AND last_ms>=?)`, tenant, start, boundary, boundary).Scan(&dirty)
	if err != nil || !dirty {
		return err
	}
	if _, err = tx.Exec("DELETE FROM budget_rollup WHERE tenant_id=? AND start_ms>=? AND start_ms<?", tenant, start, start+hour); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO budget_rollup(tenant_id,account_id,pool_id,start_ms,model,service_tier,
		first_ms,last_ms,net,cached,written,outp)
		SELECT tenant_id,account_id,pool_id,start_ms,model,service_tier,
			MIN(logged_ms),MAX(logged_ms),SUM(net),SUM(cached),SUM(written),SUM(outp)
		FROM budget_source WHERE tenant_id=? AND logged_ms>=? AND logged_ms<?
		GROUP BY tenant_id,account_id,pool_id,start_ms,model,service_tier`, tenant, start, start+hour)
	return err
}

func planTier(tier string) string {
	switch tier {
	case "priority", "fast":
		return "fast"
	case "default", "standard":
		return "standard"
	case "ultrafast":
		return "ultrafast"
	default:
		return ""
	}
}

func weightsFor(c *budget.Calibration, model, tier string) ([4]int64, bool) {
	if c == nil {
		return [4]int64{budget.Scale, budget.Scale, budget.Scale, budget.Scale}, true
	}
	tier = planTier(tier)
	if model != "" && model != "unknown" && tier != "" {
		for _, w := range c.Weights {
			if w.Model == model && planTier(w.ServiceTier) == tier {
				return [4]int64{w.Input, w.Cached, w.CacheWrite, w.Output}, true
			}
		}
	}
	return [4]int64{}, false
}
