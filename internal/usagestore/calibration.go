package usagestore

import (
	"database/sql"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
)

const (
	plusWeekSeconds  = 7 * 24 * 60 * 60
	maxProbeGap      = 15 * 60        // normal scheduler refresh is every 10–12 minutes
	maxCoverageGapMs = 10 * 60 * 1000 // two default collector status periods
	minWeeklyChange  = 10.0           // percentage points, allow for integer readout
)

type measurementKey struct{ model, tier string }
type collectorKey struct{ tenant, device string }
type plusInterval struct {
	startMs, endMs, reset int64
	owner                 collectorKey
	key                   measurementKey
	counts                [4]float64
	points                float64
	invalid               bool
	unpriced              bool
	microUSD              int64
}
type plusWeek struct {
	account string
	reset   int64
	rows    []plusInterval
}

// CalibratePlus considers only explicitly selected, dedicated accounts. It
// reads existing probes and uploads; it never makes a request to the provider.
// Each account is read consistently, releasing the single ledger connection
// between accounts and before fitting a candidate.
func (s *Store) CalibratePlus(accountIDs []string) (budget.Calibration, error) {
	return s.CalibratePlusWithPrices(accountIDs, nil)
}

func (s *Store) CalibratePlusWithPrices(accountIDs []string, prices *budget.PriceBook) (budget.Calibration, error) {
	c, _, err := s.CalibratePlusDetails(accountIDs, prices)
	return c, err
}

type SampleContribution struct {
	AccountID string `json:"accountId"`
	Samples   int    `json:"samples"`
	Reason    string `json:"reason,omitempty"`
}

func (s *Store) CalibratePlusDetails(accountIDs []string, prices *budget.PriceBook) (budget.Calibration, []SampleContribution, error) {
	var details []SampleContribution
	ids := make(map[string]bool)
	for _, id := range accountIDs {
		if id == "" || strings.TrimSpace(id) != id {
			return budget.Calibration{}, nil, errors.New("usagestore: invalid calibration account")
		}
		if !ids[id] {
			details = append(details, SampleContribution{AccountID: id})
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return budget.Calibration{Reason: "请选择专用于标定的 Plus 账号"}, nil, nil
	}
	var weeks []plusWeek
	now := s.Now()
	for i := range details {
		d := &details[i]
		samples, err := s.accountWeeks(d.AccountID, now, prices, d)
		if err != nil {
			return budget.Calibration{}, nil, err
		}
		d.Samples = len(samples)
		weeks = append(weeks, samples...)
	}
	return fitPlus(weeks, prices), details, nil
}

func (s *Store) accountWeeks(account string, now time.Time, prices *budget.PriceBook, d *SampleContribution) ([]plusWeek, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	spans, err := probeIntervals(tx, account, now)
	if err != nil || len(spans) == 0 {
		d.Reason = "没有连续有效且已结束的 Plus 周窗口读数"
		return nil, err
	}
	if err = matchTokens(tx, account, spans, prices); err != nil {
		return nil, err
	}

	var invalid, gaps, matched bool
	owners := make(map[collectorKey][]coveragePoint)
	for i := range spans {
		p := &spans[i]
		if p.invalid || p.owner.device == "" {
			invalid = invalid || p.invalid
			continue
		}
		history, ok := owners[p.owner]
		if !ok {
			history, err = collectorHistory(tx, p.owner, spans[0].startMs, spans[len(spans)-1].endMs)
			if err != nil {
				return nil, err
			}
			owners[p.owner] = history
		}
		if !covered(history, p.startMs, p.endMs) {
			p.invalid = true
			gaps = true
		} else {
			matched = true
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	weeks := usableWeeks(account, spans)
	if len(weeks) == 0 {
		switch {
		case matched:
			d.Reason = "有效周用量变化未达到 10 个百分点或已达 100%"
		case gaps:
			d.Reason = "采集状态不连续或存在缺口"
		case invalid:
			d.Reason = "用量来源、模型或档位混杂，或记录不符合采集要求"
		default:
			d.Reason = "探测区间内无匹配用量"
		}
	}
	return weeks, nil
}

// Invalid samples break continuity. In particular the primary field is not
// assumed to represent the short window, and zero usage is a valid reading.
func probeIntervals(tx *sql.Tx, account string, now time.Time) ([]plusInterval, error) {
	rows, err := tx.Query(`SELECT sampled_at,plan,extra,
		primary_percent, primary_window_seconds,primary_reset_at,
		secondary_percent, secondary_window_seconds,secondary_reset_at
		FROM budget_probe WHERE account_id=?1 AND sampled_at>=?2 AND sampled_at<=?3
		AND sampled_at>COALESCE((SELECT through_ms/1000 FROM budget_probe_floor WHERE account_id=?1),0)
		ORDER BY sampled_at,rowid`, account, now.Unix()-retentionMs/1000, now.Unix()-maxCoverageGapMs/1000)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var prevAt, prevReset int64
	var prevPct float64
	var spans []plusInterval
	for rows.Next() {
		var at int64
		var plan string
		var extra bool
		var p, s sql.NullFloat64
		var pw, pr, sw, sr sql.NullInt64
		if err = rows.Scan(&at, &plan, &extra, &p, &pw, &pr, &s, &sw, &sr); err != nil {
			return nil, err
		}
		used, reset := p, pr.Int64
		if sw.Int64 == plusWeekSeconds {
			used, reset = s, sr.Int64
		}
		// Require exactly one weekly readout and a completed logical week.
		if (pw.Int64 == plusWeekSeconds) == (sw.Int64 == plusWeekSeconds) || plan != "plus" || extra || !used.Valid ||
			used.Float64 < 0 || used.Float64 >= 100 || reset <= at || reset-at > plusWeekSeconds || reset > now.Unix() {
			prevAt = 0
			continue
		}
		if prevAt != 0 && prevReset == reset && at > prevAt && at-prevAt <= maxProbeGap && used.Float64 >= prevPct {
			spans = append(spans, plusInterval{startMs: prevAt * 1000, endMs: at * 1000, reset: reset, points: used.Float64 - prevPct})
		}
		prevAt, prevReset, prevPct = at, reset, used.Float64
	}
	return spans, rows.Err()
}

// Use (start,end] for probe differences, as distinct from the personal rule's
// [start,end). Mixed sources, delayed uploads and ambiguity invalidate the
// interval rather than making the estimated Plus capacity artificially small.
func matchTokens(tx *sql.Tx, account string, spans []plusInterval, prices *budget.PriceBook) error {
	rows, err := tx.Query(`SELECT e.logged_ms,e.tenant_id,e.device_id,e.model,e.service_tier,
		e.inp-e.cached-e.cache_write,e.cached,e.cache_write,e.outp,
		(COALESCE(a.eligible,0)=1 AND e.device_conflict=0 AND e.payload_conflict=0
			AND e.received_ms-e.logged_ms<=? AND e.logged_ms>COALESCE(t.erased_before_ms,0))
		FROM usage_event e LEFT JOIN budget_attribution a USING(tenant_id,eid)
		LEFT JOIN tenant_erasure_tombstones t USING(tenant_id)
		WHERE e.model<>'codex-auto-review' AND e.account_id=? AND e.logged_ms>? AND e.logged_ms<=? ORDER BY e.logged_ms`,
		maxCoverageGapMs, account, spans[0].startMs, spans[len(spans)-1].endMs)
	if err != nil {
		return err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var at int64
		var owner collectorKey
		var key measurementKey
		var x [4]int64
		var ok bool
		if err = rows.Scan(&at, &owner.tenant, &owner.device, &key.model, &key.tier, &x[0], &x[1], &x[2], &x[3], &ok); err != nil {
			return err
		}
		for at > spans[i].endMs {
			i++
		}
		span := &spans[i]
		if at <= span.startMs {
			continue
		}
		key.tier = planTier(key.tier)
		if !ok || key.model == "unknown" || key.tier == "" || (span.owner.device != "" && (owner != span.owner || key != span.key)) {
			span.invalid = true
			continue
		}
		span.owner, span.key = owner, key
		// Compare the standard API value for legacy models independently
		// of the locally fitted speeds.
		price, known := prices.ReferenceMicroUSD(key.model, key.tier, at, x)
		span.addPrice(price, known)
		for j, n := range x {
			span.counts[j] += float64(n)
		}
	}
	return rows.Err()
}

// Keep integer microdollars through aggregation. A partial or overflowing
// interval cannot be used as a weekly price reference.
func (s *plusInterval) addPrice(amount int64, known bool) {
	if !known || amount < 0 || amount > math.MaxInt64-s.microUSD {
		s.unpriced = true
		return
	}
	s.microUSD += amount
}

type coveragePoint struct {
	at, gapManaged, gapAgent int64
	healthy                  bool
}

func collectorHistory(tx *sql.Tx, owner collectorKey, from, to int64) ([]coveragePoint, error) {
	rows, err := tx.Query(`SELECT at_ms,healthy,gap_managed,gap_agent FROM budget_coverage
	  WHERE tenant_id=? AND device_id=? AND at_ms BETWEEN ? AND ? ORDER BY at_ms`,
		owner.tenant, owner.device, from-maxCoverageGapMs, to+maxCoverageGapMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []coveragePoint
	for rows.Next() {
		var v coveragePoint
		if err = rows.Scan(&v.at, &v.healthy, &v.gapManaged, &v.gapAgent); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func covered(history []coveragePoint, from, to int64) bool {
	i := sort.Search(len(history), func(i int) bool { return history[i].at > from }) - 1
	if i < 0 || !history[i].healthy {
		return false
	}
	last := history[i]
	for _, p := range history[i+1:] {
		if !p.healthy || p.at-last.at > maxCoverageGapMs || p.gapAgent != last.gapAgent || p.gapManaged != last.gapManaged {
			return false
		}
		if p.at >= to {
			return true
		}
		last = p
	}
	return false
}

// Batch adjacent unrounded consumption before dividing by a quantized
// change. Never count multiple samples from the same account-week as
// independent weeks, even with gaps or when the model changes.
func usableWeeks(account string, spans []plusInterval) []plusWeek {
	weeks := make(map[int64]*plusWeek)
	var pending plusInterval
	for _, s := range spans {
		if s.invalid || s.owner.device == "" {
			pending = plusInterval{}
			continue
		}
		if pending.endMs == s.startMs && pending.reset == s.reset && pending.key == s.key && pending.owner == s.owner {
			s.startMs = pending.startMs
			s.addPrice(pending.microUSD, !pending.unpriced)
			for i, x := range pending.counts {
				s.counts[i] += x
			}
		}
		if s.points == 0 {
			pending = s
			continue
		}
		pending = plusInterval{}
		w := weeks[s.reset]
		if w == nil {
			w = &plusWeek{account: account, reset: s.reset}
			weeks[s.reset] = w
		}
		w.rows = append(w.rows, s)
	}
	var out []plusWeek
	for _, w := range weeks {
		var points float64
		for _, row := range w.rows {
			points += row.points
		}
		if points >= minWeeklyChange && points < 100 {
			out = append(out, *w)
		}
	}
	return out
}
