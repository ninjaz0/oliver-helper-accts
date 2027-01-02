package usagestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

var (
	// ErrTenantRequired is returned by every Tenant* query given an empty tenant id.
	ErrTenantRequired = errors.New("tenant id is required")
	// ErrInvalidFilter wraps every query-parameter validation error.
	ErrInvalidFilter = errors.New("invalid usage filter")
)

const (
	GranularityHour = "hour"
	GranularityDay  = "day"

	ByTenant  = "tenant"
	ByAccount = "account"
	ByDevice  = "device"
	ByModel   = "model"

	defaultQueryRange = 30 * 24 * time.Hour

	// Clients send a report every five minutes. After two missed updates
	// do not present a stopped or crashed collector as currently active.
	collectorTimeout  = 10 * time.Minute
	effectiveStateSQL = `CASE WHEN collection_state = 'active' AND (status_reported_at = 0 OR status_reported_at <= ?) THEN 'partial' ELSE collection_state END`
)

// UsageTotals are observed token sums. Cached/cache-write are subsets of
// Input and reasoning is a subset of Output; ObservedTotal = Input + Output.
type UsageTotals struct {
	EventCount      int64 `json:"eventCount"`
	Input           int64 `json:"input"`
	NonCachedInput  int64 `json:"nonCachedInput"`
	CachedInput     int64 `json:"cachedInput"`
	CacheWriteInput int64 `json:"cacheWriteInput"`
	Output          int64 `json:"output"`
	ReasoningOutput int64 `json:"reasoningOutput"`
	ObservedTotal   int64 `json:"observedTotal"`
}

func (u *UsageTotals) add(v tokenSums) {
	u.EventCount += v.n
	u.Input += v.inp
	u.CachedInput += v.cached
	u.CacheWriteInput += v.cacheWrite
	u.Output += v.outp
	u.ReasoningOutput += v.reasoning
	u.NonCachedInput = max(0, u.Input-u.CachedInput-u.CacheWriteInput)
	u.ObservedTotal = u.Input + u.Output
}

// QueryFilter selects usage. Time range is [FromMs, ToMs); hour buckets are
// included when their start lies in the range, archived days when their local
// midnight does. Zero ToMs means now; zero FromMs means ToMs - 30 days.
type QueryFilter struct {
	FromMs           int64
	ToMs             int64
	Timezone         string // IANA tz, default "Asia/Shanghai"
	Granularity      string // "hour" | "day"
	IncludeEstimated bool
	TenantID         string
	AccountID        string
	DeviceID         string
	Model            string
	By               string // "tenant" | "account" | "device" | "model"
}

type SummaryResult struct {
	AutoReview       *UsageTotals   `json:"autoReview,omitempty"`
	FromMs           int64          `json:"fromMs"`
	ToMs             int64          `json:"toMs"`
	Timezone         string         `json:"timezone"`
	Formal           UsageTotals    `json:"formal"`
	Estimated        UsageTotals    `json:"estimated"`
	ActiveDevices    int            `json:"activeDevices"`
	ConflictEvents   int64          `json:"conflictEvents"`
	PayloadConflicts int64          `json:"payloadConflicts"`
	DeviceStates     map[string]int `json:"deviceStates"`
}

type SeriesPoint struct {
	Bucket    string      `json:"bucket"` // RFC3339 (hour) or YYYY-MM-DD (day) in requested Timezone
	Formal    UsageTotals `json:"formal"`
	Estimated UsageTotals `json:"estimated"`
}

type BreakdownRow struct {
	Key       string      `json:"key"`
	Conflict  bool        `json:"conflict,omitempty"`
	Formal    UsageTotals `json:"formal"`
	Estimated UsageTotals `json:"estimated"`
}

type DeviceStatusRow struct {
	DeviceID          string `json:"deviceId"`
	TenantID          string `json:"tenantId"`
	CollectionState   string `json:"collectionState"`
	CollectorVersion  string `json:"collectorVersion"`
	LastSyncAt        int64  `json:"lastSyncAt"`
	CoveredSeconds24h int64  `json:"coveredSeconds24h"`
	GapNotManagedMin  int64  `json:"gapNotManagedMin"`
	GapAgentDownMin   int64  `json:"gapAgentDownMin"`
	OversizeLines     int64  `json:"oversizeLines"`
	UnknownFormat     int64  `json:"unknownFormat"`
	DroppedOutbox     int64  `json:"droppedOutbox"`
	StatusReportedAt  int64  `json:"statusReportedAt"` // Unix seconds, zero for legacy/sync-only rows
	UpdatedAt         int64  `json:"updatedAt"`
}

type QuotaPoint struct {
	HourUTC                int64    `json:"hourUtc"`
	SampledAt              int64    `json:"sampledAt"`
	PrimaryPercent         *float64 `json:"primaryPercent"`
	PrimaryWindowSeconds   *int64   `json:"primaryWindowSeconds"`
	PrimaryResetAt         *int64   `json:"primaryResetAt"`
	SecondaryPercent       *float64 `json:"secondaryPercent"`
	SecondaryWindowSeconds *int64   `json:"secondaryWindowSeconds"`
	SecondaryResetAt       *int64   `json:"secondaryResetAt"`
}

// ---- Platform scope (empty TenantID = all tenants) ----

func (s *Store) PlatformSummary(f QueryFilter) (SummaryResult, error) { return s.summary(f) }
func (s *Store) PlatformSeries(f QueryFilter) ([]SeriesPoint, error)  { return s.series(f) }
func (s *Store) PlatformBreakdown(f QueryFilter) ([]BreakdownRow, error) {
	return s.breakdown(f)
}
func (s *Store) PlatformDeviceStatuses(tenantID string) ([]DeviceStatusRow, error) {
	return s.deviceStatuses(tenantID)
}

// ---- Tenant scope (never empty, never crosses tenants) ----

func tenantScope(tenantID string, f QueryFilter) (QueryFilter, error) {
	if strings.TrimSpace(tenantID) == "" {
		return f, ErrTenantRequired
	}
	f.TenantID = tenantID
	return f, nil
}

func (s *Store) TenantSummary(tenantID string, f QueryFilter) (SummaryResult, error) {
	f, err := tenantScope(tenantID, f)
	if err != nil {
		return SummaryResult{}, err
	}
	return s.summary(f)
}

func (s *Store) TenantSeries(tenantID string, f QueryFilter) ([]SeriesPoint, error) {
	f, err := tenantScope(tenantID, f)
	if err != nil {
		return nil, err
	}
	return s.series(f)
}

func (s *Store) TenantBreakdown(tenantID string, f QueryFilter) ([]BreakdownRow, error) {
	f, err := tenantScope(tenantID, f)
	if err != nil {
		return nil, err
	}
	if f.By == ByTenant {
		return nil, fmt.Errorf("%w: breakdown by tenant is not allowed in tenant scope", ErrInvalidFilter)
	}
	return s.breakdown(f)
}

func (s *Store) TenantDeviceStatuses(tenantID string) ([]DeviceStatusRow, error) {
	if strings.TrimSpace(tenantID) == "" {
		return nil, ErrTenantRequired
	}
	return s.deviceStatuses(tenantID)
}

type ReportResult struct {
	Summary   SummaryResult  `json:"summary"`
	Daily     []SeriesPoint  `json:"daily"`
	Breakdown []BreakdownRow `json:"breakdown"`
}

// QueryReport reads all three sections from one snapshot. Daily buckets
// include archived days, which cannot be resolved to individual hours.
func (s *Store) QueryReport(raw QueryFilter) (ReportResult, error) {
	f, err := s.normalize(raw)
	if err != nil {
		return ReportResult{}, err
	}
	if f.Granularity != GranularityDay {
		return ReportResult{}, fmt.Errorf("%w: report requires daily granularity", ErrInvalidFilter)
	}
	tx, err := s.readTx()
	if err != nil {
		return ReportResult{}, err
	}
	defer tx.Rollback()
	var result ReportResult
	if result.Summary, err = s.summaryTx(tx, f); err != nil {
		return ReportResult{}, err
	}
	if result.Daily, err = s.seriesTx(tx, f); err != nil {
		return ReportResult{}, err
	}
	if result.Breakdown, err = s.breakdownTx(tx, f); err != nil {
		return ReportResult{}, err
	}
	return result, nil
}

func (s *Store) TenantReport(tenantID string, raw QueryFilter) (ReportResult, error) {
	f, err := tenantScope(tenantID, raw)
	if err != nil {
		return ReportResult{}, err
	}
	if f.By == ByTenant {
		return ReportResult{}, fmt.Errorf("%w: breakdown by tenant is not allowed in tenant scope", ErrInvalidFilter)
	}
	return s.QueryReport(f)
}

// ---- implementation ----

type normFilter struct {
	reviewOnly bool
	QueryFilter
	loc *time.Location
}

func (s *Store) normalize(f QueryFilter) (normFilter, error) {
	if f.Timezone == "" {
		f.Timezone = defaultPlatformTimezone
	}
	loc, err := time.LoadLocation(f.Timezone)
	if err != nil || strings.TrimSpace(f.Timezone) == "" {
		return normFilter{}, fmt.Errorf("%w: invalid timezone %q", ErrInvalidFilter, f.Timezone)
	}
	if f.ToMs == 0 {
		f.ToMs = s.Now().UnixMilli()
	}
	if f.FromMs == 0 {
		f.FromMs = f.ToMs - defaultQueryRange.Milliseconds()
	}
	if f.FromMs < 0 || f.ToMs <= f.FromMs {
		return normFilter{}, fmt.Errorf("%w: invalid time range", ErrInvalidFilter)
	}
	switch f.Granularity {
	case "":
		f.Granularity = GranularityDay
	case GranularityDay, GranularityHour:
	default:
		return normFilter{}, fmt.Errorf("%w: invalid granularity %q", ErrInvalidFilter, f.Granularity)
	}
	return normFilter{QueryFilter: f, loc: loc}, nil
}

// dimFilters returns the tenant/account/device/model WHERE fragment.
func (f normFilter) dimFilters() (string, []any) {
	var b strings.Builder
	if f.reviewOnly {
		b.WriteString(" AND model = 'codex-auto-review'")
	} else {
		b.WriteString(" AND model <> 'codex-auto-review'")
	}
	var args []any
	for _, c := range []struct{ col, val string }{
		{"tenant_id", f.TenantID}, {"account_id", f.AccountID}, {"device_id", f.DeviceID}, {"model", f.Model},
	} {
		if c.val != "" {
			b.WriteString(" AND " + c.col + " = ?")
			args = append(args, c.val)
		}
	}
	return b.String(), args
}

// aggRow is one aggregate from hourly (hourUTC set) or archive (dayStart/localDate set).
type aggRow struct {
	archived  bool
	hourUTC   int64
	localDate string
	key       string
	quality   int
	vals      tokenSums
}

// readTx starts the transaction every multi-table read runs in, so a
// concurrent ArchiveOldHourly move (hourly -> day archive) is observed either
// entirely before or entirely after: never double counted, never a gap.
func (s *Store) readTx() (*sql.Tx, error) {
	return s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
}

// collect aggregates hourly (and optionally archive) rows in range, grouped by
// quality, optionally by hour/day, and optionally by keyCol. It must run inside
// the caller's read transaction.
func (s *Store) collect(tx *sql.Tx, f normFilter, keyCol string, perTime, withArchive, onlyFormal bool) ([]aggRow, error) {
	dims, dimArgs := f.dimFilters()
	if onlyFormal {
		dims += fmt.Sprintf(" AND quality = %d", usage.QualityObservedHigh)
	}
	keyExpr := "''"
	if keyCol != "" {
		keyExpr = keyCol
	}
	sums := "SUM(event_count), SUM(inp), SUM(cached), SUM(cache_write), SUM(outp), SUM(reasoning)"

	var out []aggRow
	// Hour buckets whose start lies in [from, to).
	fromSec := (f.FromMs + 999) / 1000
	toSec := (f.ToMs + 999) / 1000
	timeExpr, group := "0", ""
	if perTime {
		timeExpr, group = "hour_utc", "hour_utc, "
	}
	q := fmt.Sprintf("SELECT %s, %s, quality, %s FROM usage_hourly WHERE hour_utc >= ? AND hour_utc < ?%s GROUP BY %s%s quality",
		timeExpr, keyExpr, sums, dims, group, groupKey(keyCol))
	rows, err := tx.Query(q, append([]any{fromSec, toSec}, dimArgs...)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r aggRow
		if err := rows.Scan(&r.hourUTC, &r.key, &r.quality, &r.vals.n, &r.vals.inp, &r.vals.cached, &r.vals.cacheWrite, &r.vals.outp, &r.vals.reasoning); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if !withArchive {
		return out, nil
	}

	// Archived local days: coarse SQL prefilter with slack, exact check in Go
	// against each row's own archive timezone.
	fromDate := time.UnixMilli(f.FromMs).UTC().AddDate(0, 0, -2).Format("2006-01-02")
	toDate := time.UnixMilli(f.ToMs).UTC().AddDate(0, 0, 2).Format("2006-01-02")
	q = fmt.Sprintf("SELECT local_date, timezone, %s, quality, %s FROM usage_day_archive WHERE local_date >= ? AND local_date <= ?%s GROUP BY local_date, timezone, %s quality",
		keyExpr, sums, dims, groupKey(keyCol))
	rows, err = tx.Query(q, append([]any{fromDate, toDate}, dimArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	locs := map[string]*time.Location{}
	for rows.Next() {
		var r aggRow
		var tz string
		if err := rows.Scan(&r.localDate, &tz, &r.key, &r.quality, &r.vals.n, &r.vals.inp, &r.vals.cached, &r.vals.cacheWrite, &r.vals.outp, &r.vals.reasoning); err != nil {
			return nil, err
		}
		loc, ok := locs[tz]
		if !ok {
			if loc, err = time.LoadLocation(tz); err != nil {
				loc = time.UTC
			}
			locs[tz] = loc
		}
		day, err := time.ParseInLocation("2006-01-02", r.localDate, loc)
		if err != nil {
			continue
		}
		if ms := day.UnixMilli(); ms < f.FromMs || ms >= f.ToMs {
			continue
		}
		r.archived = true
		out = append(out, r)
	}
	return out, rows.Err()
}

func groupKey(keyCol string) string {
	if keyCol == "" {
		return ""
	}
	return keyCol + ","
}

func addQuality(formal, estimated *UsageTotals, quality int, v tokenSums) {
	switch quality {
	case usage.QualityObservedHigh:
		formal.add(v)
	case usage.QualityObservedEstimated:
		estimated.add(v)
	}
}

func (s *Store) summary(raw QueryFilter) (SummaryResult, error) {
	f, err := s.normalize(raw)
	if err != nil {
		return SummaryResult{}, err
	}
	tx, err := s.readTx()
	if err != nil {
		return SummaryResult{}, err
	}
	defer tx.Rollback()
	return s.summaryTx(tx, f)
}

func (s *Store) summaryTx(tx *sql.Tx, f normFilter) (SummaryResult, error) {
	res := SummaryResult{FromMs: f.FromMs, ToMs: f.ToMs, Timezone: f.Timezone, DeviceStates: map[string]int{}}

	// Estimated is always reported separately in the summary (never merged into Formal).
	rows, err := s.collect(tx, f, "device_id", false, true, false)
	if err != nil {
		return SummaryResult{}, err
	}
	devices := map[string]struct{}{}
	for _, r := range rows {
		addQuality(&res.Formal, &res.Estimated, r.quality, r.vals)
		if !f.IncludeEstimated && r.quality != usage.QualityObservedHigh {
			continue
		}
		if r.key == usage.ConflictDeviceID {
			res.ConflictEvents += r.vals.n
		} else if r.vals.n > 0 {
			devices[r.key] = struct{}{}
		}
	}
	res.ActiveDevices = len(devices)

	reviews := f
	reviews.reviewOnly = true
	auto, err := s.collect(tx, reviews, "", false, true, !f.IncludeEstimated)
	if err != nil {
		return SummaryResult{}, err
	}
	for _, row := range auto {
		if res.AutoReview == nil {
			res.AutoReview = &UsageTotals{}
		}
		res.AutoReview.add(row.vals)
	}

	dims, dimArgs := f.dimFilters()
	if !f.IncludeEstimated {
		dims += " AND quality = ?"
		dimArgs = append(dimArgs, usage.QualityObservedHigh)
	}
	if err := tx.QueryRow("SELECT COUNT(*) FROM usage_event WHERE payload_conflict = 1 AND logged_ms >= ? AND logged_ms < ?"+dims,
		append([]any{f.FromMs, f.ToMs}, dimArgs...)...).Scan(&res.PayloadConflicts); err != nil {
		return SummaryResult{}, err
	}

	q := "SELECT " + effectiveStateSQL + ", COUNT(*) FROM usage_device_status WHERE 1 = 1"
	args := []any{s.Now().Add(-collectorTimeout).Unix()}
	if f.TenantID != "" {
		q += " AND tenant_id = ?"
		args = append(args, f.TenantID)
	}
	if f.DeviceID != "" {
		q += " AND device_id = ?"
		args = append(args, f.DeviceID)
	}
	st, err := tx.Query(q+" GROUP BY 1", args...)
	if err != nil {
		return SummaryResult{}, err
	}
	defer st.Close()
	for st.Next() {
		var state string
		var n int
		if err := st.Scan(&state, &n); err != nil {
			return SummaryResult{}, err
		}
		res.DeviceStates[state] = n
	}
	return res, st.Err()
}

func (s *Store) series(raw QueryFilter) ([]SeriesPoint, error) {
	f, err := s.normalize(raw)
	if err != nil {
		return nil, err
	}
	tx, err := s.readTx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return s.seriesTx(tx, f)
}

func (s *Store) seriesTx(tx *sql.Tx, f normFilter) ([]SeriesPoint, error) {
	day := f.Granularity == GranularityDay

	rows, err := s.collect(tx, f, "", true, day, !f.IncludeEstimated)
	if err != nil {
		return nil, err
	}
	type acc struct {
		sortKey int64
		point   SeriesPoint
	}
	buckets := map[string]*acc{}
	for _, r := range rows {
		var label string
		var sortKey int64
		switch {
		case r.archived:
			label = r.localDate
			if t, err := time.ParseInLocation("2006-01-02", r.localDate, f.loc); err == nil {
				sortKey = t.Unix()
			}
		case day:
			t := time.Unix(r.hourUTC, 0).In(f.loc)
			label = t.Format("2006-01-02")
			sortKey = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, f.loc).Unix()
		default:
			label = time.Unix(r.hourUTC, 0).In(f.loc).Format(time.RFC3339)
			sortKey = r.hourUTC
		}
		a := buckets[label]
		if a == nil {
			a = &acc{sortKey: sortKey, point: SeriesPoint{Bucket: label}}
			buckets[label] = a
		}
		addQuality(&a.point.Formal, &a.point.Estimated, r.quality, r.vals)
	}
	list := make([]*acc, 0, len(buckets))
	for _, a := range buckets {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].sortKey != list[j].sortKey {
			return list[i].sortKey < list[j].sortKey
		}
		return list[i].point.Bucket < list[j].point.Bucket
	})
	out := make([]SeriesPoint, 0, len(list))
	for _, a := range list {
		out = append(out, a.point)
	}
	return out, nil
}

func (s *Store) breakdown(raw QueryFilter) ([]BreakdownRow, error) {
	f, err := s.normalize(raw)
	if err != nil {
		return nil, err
	}
	tx, err := s.readTx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return s.breakdownTx(tx, f)
}

func (s *Store) breakdownTx(tx *sql.Tx, f normFilter) ([]BreakdownRow, error) {
	var keyCol string
	switch f.By {
	case ByTenant:
		keyCol = "tenant_id"
	case ByAccount:
		keyCol = "account_id"
	case ByDevice:
		keyCol = "device_id"
	case ByModel:
		keyCol = "model"
	default:
		return nil, fmt.Errorf("%w: invalid breakdown dimension %q", ErrInvalidFilter, f.By)
	}

	rows, err := s.collect(tx, f, keyCol, false, true, !f.IncludeEstimated)
	if err != nil {
		return nil, err
	}
	byKey := map[string]*BreakdownRow{}
	for _, r := range rows {
		b := byKey[r.key]
		if b == nil {
			b = &BreakdownRow{Key: r.key, Conflict: f.By == ByDevice && r.key == usage.ConflictDeviceID}
			byKey[r.key] = b
		}
		addQuality(&b.Formal, &b.Estimated, r.quality, r.vals)
	}
	out := make([]BreakdownRow, 0, len(byKey))
	for _, b := range byKey {
		if b.Formal.EventCount == 0 && b.Estimated.EventCount == 0 {
			continue
		}
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool {
		ti := out[i].Formal.ObservedTotal + out[i].Estimated.ObservedTotal
		tj := out[j].Formal.ObservedTotal + out[j].Estimated.ObservedTotal
		if ti != tj {
			return ti > tj
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

func (s *Store) deviceStatuses(tenantID string) ([]DeviceStatusRow, error) {
	q := `SELECT device_id, tenant_id, ` + effectiveStateSQL + `, collector_version, last_sync_at, covered_seconds_24h,
		gap_not_managed_min, gap_agent_down_min, oversize_lines, unknown_format, dropped_outbox, status_reported_at, updated_at
		FROM usage_device_status`
	args := []any{s.Now().Add(-collectorTimeout).Unix()}
	if tenantID != "" {
		q += " WHERE tenant_id = ?"
		args = append(args, tenantID)
	}
	rows, err := s.db.Query(q+" ORDER BY tenant_id, device_id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeviceStatusRow{}
	for rows.Next() {
		var r DeviceStatusRow
		if err := rows.Scan(&r.DeviceID, &r.TenantID, &r.CollectionState, &r.CollectorVersion, &r.LastSyncAt, &r.CoveredSeconds24h,
			&r.GapNotManagedMin, &r.GapAgentDownMin, &r.OversizeLines, &r.UnknownFormat, &r.DroppedOutbox, &r.StatusReportedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AccountQuotaHistory returns hourly quota snapshots with hour_utc in
// [fromSec, toSec) (toSec 0 = unbounded). Platform admins only.
func (s *Store) AccountQuotaHistory(accountID string, fromSec, toSec int64) ([]QuotaPoint, error) {
	if strings.TrimSpace(accountID) == "" {
		return nil, fmt.Errorf("%w: account id is required", ErrInvalidFilter)
	}
	if toSec <= 0 {
		toSec = 1<<62 - 1
	}
	rows, err := s.db.Query(`SELECT hour_utc, sampled_at, primary_percent, primary_window_seconds, primary_reset_at,
		secondary_percent, secondary_window_seconds, secondary_reset_at
		FROM account_quota_hourly WHERE account_id = ? AND hour_utc >= ? AND hour_utc < ? ORDER BY hour_utc`,
		accountID, fromSec, toSec)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []QuotaPoint{}
	for rows.Next() {
		var p QuotaPoint
		if err := rows.Scan(&p.HourUTC, &p.SampledAt, &p.PrimaryPercent, &p.PrimaryWindowSeconds, &p.PrimaryResetAt,
			&p.SecondaryPercent, &p.SecondaryWindowSeconds, &p.SecondaryResetAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
