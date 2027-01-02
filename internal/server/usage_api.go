package server

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
)

// Usage views are on-demand endpoints, deliberately separate from the
// /api/state snapshot poll. Platform sessions read through the Platform*
// queries (optionally narrowed by ?tenantId=); tenant sessions always read
// through Tenant*(a.tenantID, …) and any client-supplied tenantId is ignored.

const (
	defaultUsageTimezone   = "Asia/Shanghai"
	defaultUsageRange      = 30 * 24 * time.Hour
	defaultQuotaRange      = 7 * 24 * time.Hour
	maxUsageFilterValueLen = 128
)

func (s *Server) registerUsageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/usage/gaps", s.requireAuth(true, s.handleUsageGaps))
	mux.HandleFunc("GET /api/usage/report", s.requireAuth(false, s.handleUsageBreakdown))
	mux.HandleFunc("GET /api/usage/summary", s.requireAuth(false, s.handleUsageSummary))
	mux.HandleFunc("GET /api/usage/series", s.requireAuth(false, s.handleUsageSeries))
	mux.HandleFunc("GET /api/usage/breakdown", s.requireAuth(false, s.handleUsageBreakdown))
	mux.HandleFunc("GET /api/usage/devices", s.requireAuth(false, s.handleUsageDevices))
	mux.HandleFunc("GET /api/admin/accounts/{id}/quota-history", s.requireAuth(true, s.handleAdminAccountQuotaHistory))
	mux.HandleFunc("POST /api/admin/tenants/{id}/usage/erase", s.requireAuth(true, s.handleAdminTenantUsageErase))
}

func (s *Server) handleUsageGaps(w http.ResponseWriter, r *http.Request, a authCtx) {
	if s.usageStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "用量服务不可用")
		return
	}
	days, err := s.usageStore.PlatformGapDays()
	if err != nil {
		writeUsageErr(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"days": days})
}

func (s *Server) usageNow() time.Time {
	if s.usageStore != nil {
		return s.usageStore.Now()
	}
	return s.store.Now()
}

func (s *Server) usageDefaultTimezone() string {
	if s.usageStore != nil && s.usageStore.PlatformTimezone() != "" {
		return s.usageStore.PlatformTimezone()
	}
	return defaultUsageTimezone
}

func invalidUsageFilter(format string, args ...any) error {
	return fmt.Errorf("%w: %s", usagestore.ErrInvalidFilter, fmt.Sprintf(format, args...))
}

// parseUsageTime accepts RFC 3339 (with or without fractional seconds) or a
// unix-milliseconds integer. Empty returns 0.
func parseUsageTime(name, raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if ms <= 0 {
			return 0, invalidUsageFilter("%s 必须为正的毫秒时间戳", name)
		}
		return ms, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || t.UnixMilli() <= 0 {
		return 0, invalidUsageFilter("%s 时间格式无效", name)
	}
	return t.UnixMilli(), nil
}

// parseUsageRange returns [from, to) in unix ms, defaulting to the last span.
func (s *Server) parseUsageRange(r *http.Request, span time.Duration) (int64, int64, error) {
	q := r.URL.Query()
	from, err := parseUsageTime("from", q.Get("from"))
	if err != nil {
		return 0, 0, err
	}
	to, err := parseUsageTime("to", q.Get("to"))
	if err != nil {
		return 0, 0, err
	}
	if to == 0 {
		to = s.usageNow().UnixMilli()
	}
	if from == 0 {
		from = to - span.Milliseconds()
	}
	if from <= 0 || to <= from {
		return 0, 0, invalidUsageFilter("时间范围无效")
	}
	return from, to, nil
}

func usageFilterValue(name, raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if len(v) > maxUsageFilterValueLen {
		return "", invalidUsageFilter("%s 过长", name)
	}
	return v, nil
}

// parseUsageFilter builds the query filter. The tenant filter is honoured for
// platform sessions only; tenant sessions are scoped by the handler.
func (s *Server) parseUsageFilter(r *http.Request, a authCtx) (usagestore.QueryFilter, error) {
	q := r.URL.Query()
	var f usagestore.QueryFilter
	var err error
	if f.FromMs, f.ToMs, err = s.parseUsageRange(r, defaultUsageRange); err != nil {
		return f, err
	}
	f.Timezone = strings.TrimSpace(q.Get("tz"))
	if f.Timezone == "" {
		f.Timezone = s.usageDefaultTimezone()
	}
	if len(f.Timezone) > 64 || strings.EqualFold(f.Timezone, "Local") {
		return f, invalidUsageFilter("时区无效")
	}
	if _, err := time.LoadLocation(f.Timezone); err != nil {
		return f, invalidUsageFilter("时区无效")
	}
	switch g := strings.TrimSpace(q.Get("granularity")); g {
	case "":
		f.Granularity = usagestore.GranularityDay
	case usagestore.GranularityDay, usagestore.GranularityHour:
		f.Granularity = g
	default:
		return f, invalidUsageFilter("粒度仅支持 hour 或 day")
	}
	switch strings.ToLower(strings.TrimSpace(q.Get("includeEstimated"))) {
	case "1", "true":
		f.IncludeEstimated = true
	}
	for _, p := range []struct {
		name string
		dst  *string
	}{{"accountId", &f.AccountID}, {"deviceId", &f.DeviceID}, {"model", &f.Model}, {"by", &f.By}} {
		if *p.dst, err = usageFilterValue(p.name, q.Get(p.name)); err != nil {
			return f, err
		}
	}
	if a.role == "platform" {
		if f.TenantID, err = usageFilterValue("tenantId", q.Get("tenantId")); err != nil {
			return f, err
		}
	}
	return f, nil
}

func writeUsageErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, usagestore.ErrInvalidFilter):
		msg := strings.TrimPrefix(err.Error(), usagestore.ErrInvalidFilter.Error()+": ")
		writeErr(w, http.StatusBadRequest, msg)
	case errors.Is(err, usagestore.ErrTenantRequired):
		writeErr(w, http.StatusForbidden, "无权访问该用量数据")
	default:
		if rw, ok := w.(*responseStatus); ok {
			rw.msg = "usage query: " + err.Error()
		}
		log.Printf("usage query failed: %s", oauth.SanitizeError(err))
		writeErr(w, http.StatusInternalServerError, "服务端内部错误")
	}
}

func formatUsageMs(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

func formatUsageSec(sec int64) string {
	if sec <= 0 {
		return ""
	}
	return time.Unix(sec, 0).UTC().Format(time.RFC3339)
}

func formatUsageSecPtr(sec *int64) string {
	if sec == nil {
		return ""
	}
	return formatUsageSec(*sec)
}

func shortUsageKey(key string) string {
	if len(key) > 8 {
		return key[:8]
	}
	return key
}

type usageSummaryResponse struct {
	AutoReview       *usagestore.UsageTotals `json:"autoReview,omitempty"`
	Enabled          bool                    `json:"enabled"`
	Available        bool                    `json:"available"` // false when the usage store failed to open
	From             string                  `json:"from"`
	To               string                  `json:"to"`
	Timezone         string                  `json:"timezone"`
	Formal           usagestore.UsageTotals  `json:"formal"`
	Estimated        usagestore.UsageTotals  `json:"estimated"`
	ActiveDevices    int                     `json:"activeDevices"`
	ConflictEvents   int64                   `json:"conflictEvents"`
	PayloadConflicts int64                   `json:"payloadConflicts"`
	DeviceStates     map[string]int          `json:"deviceStates"`
}

func (s *Server) handleUsageSummary(w http.ResponseWriter, r *http.Request, a authCtx) {
	f, err := s.parseUsageFilter(r, a)
	if err != nil {
		writeUsageErr(w, err)
		return
	}
	out := usageSummaryResponse{
		Enabled:      s.usageStore != nil && s.usageEnabled(),
		Available:    s.usageAvailable(),
		From:         formatUsageMs(f.FromMs),
		To:           formatUsageMs(f.ToMs),
		Timezone:     f.Timezone,
		DeviceStates: map[string]int{},
	}
	if s.usageStore == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	var res usagestore.SummaryResult
	if a.role == "platform" {
		res, err = s.usageStore.PlatformSummary(f)
	} else {
		res, err = s.usageStore.TenantSummary(a.tenantID, f)
	}
	if err != nil {
		writeUsageErr(w, err)
		return
	}
	out.From, out.To, out.Timezone = formatUsageMs(res.FromMs), formatUsageMs(res.ToMs), res.Timezone
	out.Formal, out.Estimated = res.Formal, res.Estimated
	out.ActiveDevices, out.ConflictEvents = res.ActiveDevices, res.ConflictEvents
	if a.role == "platform" {
		// Payload conflicts are a platform-internal anomaly signal.
		out.PayloadConflicts = res.PayloadConflicts
		if r.URL.Query().Get("view") != "customer" {
			out.AutoReview = res.AutoReview
		}
	}
	if res.DeviceStates != nil {
		out.DeviceStates = res.DeviceStates
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUsageSeries(w http.ResponseWriter, r *http.Request, a authCtx) {
	f, err := s.parseUsageFilter(r, a)
	if err != nil {
		writeUsageErr(w, err)
		return
	}
	points := []usagestore.SeriesPoint{}
	if s.usageStore != nil {
		var got []usagestore.SeriesPoint
		if a.role == "platform" {
			got, err = s.usageStore.PlatformSeries(f)
		} else {
			got, err = s.usageStore.TenantSeries(a.tenantID, f)
		}
		if err != nil {
			writeUsageErr(w, err)
			return
		}
		if got != nil {
			points = got
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"timezone": f.Timezone, "granularity": f.Granularity, "points": points})
}

type usageBreakdownRow struct {
	Key       string                 `json:"key"`
	Label     string                 `json:"label"`
	SubLabel  string                 `json:"subLabel"`
	Deleted   bool                   `json:"deleted"`
	Conflict  bool                   `json:"conflict"`
	Formal    usagestore.UsageTotals `json:"formal"`
	Estimated usagestore.UsageTotals `json:"estimated"`
}

func (s *Server) handleUsageBreakdown(w http.ResponseWriter, r *http.Request, a authCtx) {
	f, err := s.parseUsageFilter(r, a)
	if err != nil {
		writeUsageErr(w, err)
		return
	}
	report := r.Pattern == "GET /api/usage/report"
	customer := a.role != "platform" || r.URL.Query().Get("view") == "customer"
	if customer {
		if a.role != "platform" {
			f.TenantID = a.tenantID
		}
		if f.TenantID == "" {
			writeErr(w, 400, "客户视图必须指定租户")
			return
		}
	}
	if report && f.Granularity != usagestore.GranularityDay {
		writeErr(w, 400, "报表仅支持 day 粒度")
		return
	}
	if f.By == "" {
		f.By = usagestore.ByModel
	}
	switch f.By {
	case usagestore.ByTenant:
		if customer {
			writeErr(w, http.StatusForbidden, "仅平台管理员可按租户查看用量")
			return
		}
	case usagestore.ByAccount, usagestore.ByDevice, usagestore.ByModel:
	default:
		writeErr(w, http.StatusBadRequest, "by 仅支持 tenant、account、device 或 model")
		return
	}
	result := usagestore.ReportResult{}
	if s.usageStore != nil {
		switch {
		case report && customer:
			result, err = s.usageStore.TenantReport(f.TenantID, f)
		case report:
			result, err = s.usageStore.QueryReport(f)
		case customer:
			result.Breakdown, err = s.usageStore.TenantBreakdown(f.TenantID, f)
		default:
			result.Breakdown, err = s.usageStore.PlatformBreakdown(f)
		}
		if err != nil {
			writeUsageErr(w, err)
			return
		}
	}
	rows, err := s.projectUsageRows(f, result.Breakdown, customer)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !report {
		writeJSON(w, 200, map[string]any{"by": f.By, "rows": rows})
		return
	}
	if customer {
		result.Summary.PayloadConflicts = 0
		result.Summary.AutoReview = nil
	}
	if result.Summary.DeviceStates == nil {
		result.Summary.DeviceStates = map[string]int{}
	}
	if result.Daily == nil {
		result.Daily = []usagestore.SeriesPoint{}
	}
	writeJSON(w, 200, map[string]any{"enabled": s.usageStore != nil && s.usageEnabled(), "available": s.usageAvailable(), "from": formatUsageMs(f.FromMs), "to": formatUsageMs(f.ToMs), "timezone": f.Timezone, "by": f.By, "summary": result.Summary, "daily": result.Daily, "breakdown": rows})
}

// Resolve labels from the same customer snapshot that drives the portal.
// A global name lookup would reveal the current owner’s email after removal.
func (s *Server) customerAccounts(tenant string) (map[string]store.UsageAccountDisplay, error) {
	if tenant == "" {
		return nil, store.ErrForbidden
	}
	snap, err := s.store.BuildSnapshot("tenant", tenant, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[string]store.UsageAccountDisplay, len(snap.Accounts)+len(snap.ExclusiveAccounts))
	for _, a := range snap.Accounts {
		out[a.ID] = store.UsageAccountDisplay{TenantName: store.TenantAccountName(a.Email), PlanType: a.PlanType}
	}
	for _, a := range snap.ExclusiveAccounts {
		out[a.ID] = store.UsageAccountDisplay{TenantName: store.TenantAccountName(a.Email), PlanType: a.PlanType}
	}
	return out, nil
}

func removedAccountLabel(tenant, id string) string {
	// Keep the legacy filter key. The display alias is independent of dates
	// and sort order, and scoped to this tenant even for shared accounts.
	return "已移除账号 #" + store.HashSHA256(tenant + "\x00" + id)[:12]
}

func (s *Server) projectUsageRows(f usagestore.QueryFilter, raw []usagestore.BreakdownRow, customer bool) ([]usageBreakdownRow, error) {
	rows := make([]usageBreakdownRow, 0, len(raw))
	if len(raw) == 0 {
		return rows, nil
	}
	var err error
	keys := make([]string, 0, len(raw))
	for _, row := range raw {
		if row.Key != usage.ConflictDeviceID {
			keys = append(keys, row.Key)
		}
	}
	// Live names come from accts.db at query time; each lookup is independent,
	// so rows of deleted tenants/accounts/devices are kept and labelled.
	var names store.UsageDisplayNames
	switch f.By {
	case usagestore.ByTenant:
		names, err = s.store.LookupUsageDisplayNames(keys, nil, nil)
	case usagestore.ByAccount:
		if customer {
			names.Accounts, err = s.customerAccounts(f.TenantID)
		} else {
			names, err = s.store.LookupUsageDisplayNames(nil, keys, nil)
		}
	case usagestore.ByDevice:
		names, err = s.store.LookupUsageDisplayNames(nil, nil, keys)
	}
	if err != nil {
		return nil, err
	}
	for _, row := range raw {
		out := usageBreakdownRow{Key: row.Key, Formal: row.Formal, Estimated: row.Estimated}
		short := shortUsageKey(row.Key)
		switch f.By {
		case usagestore.ByTenant:
			if name, ok := names.Tenants[row.Key]; ok {
				out.Label = name
			} else {
				out.Label, out.Deleted = "已删除租户 ("+short+")", true
			}
		case usagestore.ByAccount:
			acc, ok := names.Accounts[row.Key]
			switch {
			case ok && !acc.Deleted && !customer:
				out.Label, out.SubLabel = acc.Label, acc.PlanType
			case ok && !acc.Deleted:
				// Tenants never see the platform's internal account label.
				out.Label, out.SubLabel = acc.TenantName, acc.PlanType
			case ok && acc.Deleted && !customer && acc.Label != "":
				out.Label, out.SubLabel, out.Deleted = acc.Label, acc.PlanType, true
			case !customer:
				out.Label, out.Deleted = "已删除账号 ("+short+")", true
			default:
				out.Label, out.Deleted = removedAccountLabel(f.TenantID, row.Key), true
			}
		case usagestore.ByDevice:
			if row.Key == usage.ConflictDeviceID {
				out.Label, out.Conflict = "跨设备冲突（重复同步）", true
			} else if name, ok := names.Devices[row.Key]; ok {
				out.Label = name
			} else {
				out.Label, out.Deleted = "已删除设备 ("+short+")", true
			}
		case usagestore.ByModel:
			if row.Key == "unknown" {
				out.Label = "未知模型"
			} else {
				out.Label = row.Key
			}
		}
		rows = append(rows, out)
	}
	return rows, nil
}

// What the console says about the usage of a computer.
const (
	usageOK     = "ok"     // everything is counted
	usageIdle   = "idle"   // off, or without an account: there is nothing to count
	usageMissed = "missed" // it has an account and part of its usage is not counted
	usagePaused = "paused" // an administrator has turned counting off
)

// A collector is incomplete for a moment whenever hosting starts. After a
// longer outage up to 15 minutes pass before it tries again, and then it catches
// up with everything. It reports every five minutes.
const usageSettles = 20 * time.Minute

// usageStatus judges the last report of a computer. Up to 0.7.2 a client also
// says "partial" as it quits or gives its account back. That is no loss, so it
// only counts for a computer that hosts right now. partialSince is when these
// reports began. One that hosts without any report is not counted either.
//
// The numbers of a report do not matter here: what was thrown away adds up for
// as long as the client is installed, and says nothing about now.
func usageStatus(r usagestore.DeviceStatusRow, hosting time.Duration, partialSince int64, now time.Time) string {
	state := time.Duration(0)
	if r.CollectionState != usage.StateActive {
		// The store turns an old "active" into "partial".
		from := partialSince
		if from == 0 {
			from = r.StatusReportedAt
		}
		state = now.Sub(time.Unix(from, 0))
	}
	switch {
	case hosting == 0:
		return usageIdle
	case r.CollectionState == usage.StatePausedByServer:
		return usagePaused
	case min(hosting, state) >= usageSettles:
		return usageMissed
	}
	return usageOK
}

type usageDeviceRow struct {
	DeviceID          string `json:"deviceId"`
	DeviceName        string `json:"deviceName"`
	OS                string `json:"os"`
	CreatedAt         string `json:"createdAt"`
	TenantID          string `json:"tenantId"`
	TenantName        string `json:"tenantName"`
	Status            string `json:"status"`
	Current           bool   `json:"current"` // the last report is recent
	CollectionState   string `json:"collectionState"`
	CollectorVersion  string `json:"collectorVersion"`
	LastSyncAt        string `json:"lastSyncAt"`
	CoveredSeconds24h int64  `json:"coveredSeconds24h"`
	GapNotManagedMin  int64  `json:"gapNotManagedMin"`
	GapAgentDownMin   int64  `json:"gapAgentDownMin"`
	OversizeLines     int64  `json:"oversizeLines"`
	UnknownFormat     int64  `json:"unknownFormat"`
	DroppedOutbox     int64  `json:"droppedOutbox"`
	UpdatedAt         string `json:"updatedAt"`
	StatusReportedAt  string `json:"statusReportedAt"`
}

// silentComputers finds those that have been hosting for long enough without
// ever having reported anything. The ledger does not know them.
func silentComputers(known []usagestore.DeviceStatusRow, devices []store.DeviceSnapshot, tenantID string, hosting func(string) time.Duration) (silent []usagestore.DeviceStatusRow) {
	reported := make(map[string]bool, len(known))
	for _, r := range known {
		reported[r.DeviceID] = true
	}
	for _, d := range devices {
		if !reported[d.ID] && (tenantID == "" || d.TenantID == tenantID) && hosting(d.ID) >= usageSettles {
			silent = append(silent, usagestore.DeviceStatusRow{DeviceID: d.ID, TenantID: d.TenantID})
		}
	}
	return silent
}

func (s *Server) handleUsageDevices(w http.ResponseWriter, r *http.Request, a authCtx) {
	devices := []usageDeviceRow{}
	if s.usageStore == nil {
		writeJSON(w, http.StatusOK, map[string]any{"devices": devices})
		return
	}
	var raw []usagestore.DeviceStatusRow
	var err error
	tenantID := a.tenantID
	if a.role == "platform" {
		if tenantID, err = usageFilterValue("tenantId", r.URL.Query().Get("tenantId")); err != nil {
			writeUsageErr(w, err)
			return
		}
		raw, err = s.usageStore.PlatformDeviceStatuses(tenantID)
	} else {
		raw, err = s.usageStore.TenantDeviceStatuses(a.tenantID)
	}
	if err != nil {
		writeUsageErr(w, err)
		return
	}
	snap, err := s.store.BuildSnapshot(a.role, a.tenantID, nil)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	since, err := s.store.UsageIncompleteSince()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if s.usageEnabled() {
		raw = append(raw, silentComputers(raw, snap.Devices, tenantID, s.hub.HostingFor)...)
	}
	devicesByID := make(map[string]store.DeviceSnapshot, len(snap.Devices))
	for _, d := range snap.Devices {
		devicesByID[d.ID] = d
	}
	tenants := make(map[string]string, len(snap.Tenants))
	for _, t := range snap.Tenants {
		tenants[t.ID] = t.Name
	}
	now := s.usageNow()
	for _, row := range raw {
		// The ledger keeps the last report of a computer after its removal.
		device, ok := devicesByID[row.DeviceID]
		if !ok || device.TenantID != row.TenantID || device.Status != "active" {
			continue
		}
		d := usageDeviceRow{
			DeviceID: row.DeviceID, DeviceName: device.Name, OS: device.OS, CreatedAt: device.CreatedAt, TenantID: row.TenantID,
			Status:          usageStatus(row, s.hub.HostingFor(row.DeviceID), since[row.DeviceID], now),
			Current:         now.Sub(time.Unix(row.StatusReportedAt, 0)) < 10*time.Minute,
			CollectionState: row.CollectionState, CollectorVersion: row.CollectorVersion,
			StatusReportedAt: formatUsageSec(row.StatusReportedAt), LastSyncAt: formatUsageSec(row.LastSyncAt), UpdatedAt: formatUsageSec(row.UpdatedAt),
			CoveredSeconds24h: row.CoveredSeconds24h, GapNotManagedMin: row.GapNotManagedMin, GapAgentDownMin: row.GapAgentDownMin,
			OversizeLines: row.OversizeLines, UnknownFormat: row.UnknownFormat, DroppedOutbox: row.DroppedOutbox,
		}
		if name, ok := tenants[row.TenantID]; ok {
			d.TenantName = name
		} else {
			d.TenantName = "已删除租户 (" + shortUsageKey(row.TenantID) + ")"
		}
		devices = append(devices, d)
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devices})
}

type quotaHistoryPoint struct {
	HourUTC                string   `json:"hourUtc"`
	SampledAt              string   `json:"sampledAt"`
	PrimaryPercent         *float64 `json:"primaryPercent"`
	PrimaryWindowSeconds   *int64   `json:"primaryWindowSeconds"`
	PrimaryResetAt         string   `json:"primaryResetAt"`
	SecondaryPercent       *float64 `json:"secondaryPercent"`
	SecondaryWindowSeconds *int64   `json:"secondaryWindowSeconds"`
	SecondaryResetAt       string   `json:"secondaryResetAt"`
}

func (s *Server) handleAdminAccountQuotaHistory(w http.ResponseWriter, r *http.Request, _ authCtx) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" || len(id) > maxUsageFilterValueLen {
		writeErr(w, http.StatusBadRequest, "账号 ID 无效")
		return
	}
	fromMs, toMs, err := s.parseUsageRange(r, defaultQuotaRange)
	if err != nil {
		writeUsageErr(w, err)
		return
	}
	points, windows := []quotaHistoryPoint{}, []usagestore.QuotaSeries{}
	chartFailed := false
	if s.usageStore != nil {
		toSec := (toMs-1)/1000 + 1 // ceil without overflowing a positive timestamp
		if windows, err = s.usageStore.QuotaHistory(id, fromMs/1000, toSec); err != nil {
			// The existing hourly report does not depend on the chart.
			windows, chartFailed = []usagestore.QuotaSeries{}, true
		}
		// Include the hour bucket that contains `from`.
		fromSec := (fromMs / 1000) / 3600 * 3600
		raw, err := s.usageStore.AccountQuotaHistory(id, fromSec, toSec)
		if err != nil {
			writeUsageErr(w, err)
			return
		}
		for _, p := range raw {
			points = append(points, quotaHistoryPoint{
				HourUTC:                formatUsageSec(p.HourUTC),
				SampledAt:              formatUsageSec(p.SampledAt),
				PrimaryPercent:         p.PrimaryPercent,
				PrimaryWindowSeconds:   p.PrimaryWindowSeconds,
				PrimaryResetAt:         formatUsageSecPtr(p.PrimaryResetAt),
				SecondaryPercent:       p.SecondaryPercent,
				SecondaryWindowSeconds: p.SecondaryWindowSeconds,
				SecondaryResetAt:       formatUsageSecPtr(p.SecondaryResetAt),
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"accountId": id, "available": s.usageStore != nil, "windows": windows, "chartFailed": chartFailed, "points": points})
}

// validUsageTenantID accepts the tenant id shape used by accts.db
// ("ten_<hex>") and similar safe identifiers.
func validUsageTenantID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// handleAdminTenantUsageErase records an erasure tombstone and returns at
// once; the deletion runs in the usage store's background loop. Retries while
// it is pending keep the original cutoff.
func (s *Server) handleAdminTenantUsageErase(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	if !validUsageTenantID(id) {
		writeErr(w, http.StatusBadRequest, "租户 ID 无效")
		return
	}
	if s.usageStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "用量存储未启用")
		return
	}
	exists, err := s.store.TenantExists(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !exists {
		// Deleted tenants may still have usage history to erase.
		hasData, err := s.usageStore.HasTenantData(id)
		if err != nil {
			writeUsageErr(w, err)
			return
		}
		if !hasData {
			writeErr(w, http.StatusNotFound, "租户不存在")
			return
		}
	}
	s.budgetMu.Lock()
	defer s.budgetMu.Unlock()
	if err := s.store.FreezeBudgets(id); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.signalBudget()
	req, err := s.usageStore.RequestTenantErasure(id)
	if err != nil {
		if errors.Is(err, usagestore.ErrTenantRequired) {
			writeErr(w, http.StatusBadRequest, "租户 ID 无效")
			return
		}
		writeUsageErr(w, err)
		return
	}
	cutoff := time.UnixMilli(req.ErasedBeforeMs).UTC().Format(time.RFC3339)
	detail := fmt.Sprintf("cutoff=%s", cutoff)
	if req.AlreadyPending {
		detail += " (重复请求，沿用原截止时间)"
	}
	if err := s.store.RecordAudit(id, a.actor(), "擦除租户历史用量", "tenant", id, detail); err != nil {
		// The tombstone is durable and retries keep its cutoff, so a retry
		// after this error records the audit without widening the erasure.
		log.Printf("usage erasure audit failed for tenant %s: %s", id, oauth.SanitizeError(err))
		writeStoreErr(w, err)
		return
	}
	log.Printf("usage erasure requested for tenant %s (cutoff %s, already pending %v)", id, cutoff, req.AlreadyPending)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tenantId": id, "status": "pending", "erasedBefore": cutoff})
}

// usageAvailable is false when the store should be open but is not. That is a
// fault, unlike collection being turned off.
func (s *Server) usageAvailable() bool {
	return s.usageStore != nil || !s.usageOn && !s.usageFailed
}

// Device state already excludes suspended owners and omits tenant IDs.
// On the web use the same snapshot as the cards, including for administrators.
func (s *Server) addQuotaForecasts(cards []store.ExclusiveCard, owner string, tenants []store.TenantSnapshot) {
	if s.usageStore == nil || len(cards) == 0 {
		return
	}
	var active map[string]bool
	if owner == "" {
		active = make(map[string]bool, len(tenants))
		for _, t := range tenants {
			active[t.ID] = t.Status == "active"
		}
	}
	now := s.store.Now().Unix()
	for i := range cards {
		a := &cards[i]
		if !a.AutoCandidate || a.Status != "assigned" || a.QuotaError != "" || a.SigninLost || a.ServiceStartedAt() <= 0 {
			continue
		}
		tenant := a.TenantID
		if owner != "" {
			tenant = owner
		} else if !active[tenant] {
			continue
		}
		p := s.usageStore.QuotaForecast(a.ID, tenant)
		if p.At > now || p.At+usagestore.ForecastTTL <= now || p.EmptyAt <= now ||
			p.From < a.ServiceStartedAt() || a.QuotaUpdatedAt != store.FormatTime(p.At) {
			continue
		}
		ends, _ := time.Parse(time.RFC3339, a.EndsAt)
		valid, _ := time.Parse(time.RFC3339, a.QuotaValidUntil)
		until := min(valid.Unix(), p.At+usagestore.ForecastTTL, p.EmptyAt)
		if until <= now || p.EmptyAt >= ends.Unix() {
			continue
		}
		match := false
		for _, w := range a.Quota {
			reset, err := time.Parse(time.RFC3339, w.ResetAt)
			if err != nil || reset.Unix() <= now {
				match = false
				break
			}
			if w.Seconds == p.Seconds && reset.Unix() == p.ResetAt && w.Remaining == p.Remaining {
				match = true
			}
		}
		if match {
			a.QuotaForecast = &store.QuotaForecast{Seconds: p.Seconds, EmptyAt: store.FormatTime(p.EmptyAt), ValidUntil: store.FormatTime(until)}
		}
	}
}
