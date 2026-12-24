package server

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/redact"
	"github.com/ninjaz0/oliver-helper-accts/internal/report"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

var volatile = regexp.MustCompile(`(?i)\b[a-z]+_[a-z0-9-]{8,}\b|[0-9a-f-]{8,}|0x[0-9a-f]+|[0-9]+`)

// fingerprint groups errors by kind, normalized title and the top three
// application frames. Recorder, recover and runtime frames are skipped because
// every panic shares them, and only the trailing argument list is stripped so
// method frames keep their receiver and name.
func fingerprint(kind, title, stack string) string {
	var frames []string
	for _, line := range strings.Split(stack, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "goroutine ") || strings.HasPrefix(line, "created by ") ||
			strings.HasPrefix(line, "runtime.") || strings.HasPrefix(line, "runtime/debug.") || strings.HasPrefix(line, "panic(") ||
			strings.Contains(line, ".go:") || strings.Contains(line, "ErrorRecorder") || strings.Contains(line, "serveRecorded") ||
			strings.Contains(line, "trackRequests") {
			continue
		}
		name := line
		if strings.HasSuffix(name, ")") {
			if i := strings.LastIndex(name, "("); i > 0 {
				name = name[:i]
			}
		}
		frames = append(frames, name)
		if len(frames) == 3 {
			break
		}
	}
	return store.HashSHA256(kind + "|" + volatile.ReplaceAllString(strings.Join(strings.Fields(title), " ")+"|"+strings.Join(frames, "|"), "#"))
}

// clientIP is the anonymous-report rate-limit key. Behind a trusted reverse
// proxy every request arrives from the proxy, so use the address that proxy
// appended: the rightmost X-Forwarded-For entry (client-supplied entries to its
// left are spoofable), falling back to X-Real-IP.
func (s *Server) clientIP(r *http.Request) string {
	if s.trustProxy {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			parts := strings.Split(xff[len(xff)-1], ",")
			if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
				return ip.String()
			}
		}
		if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); ip != nil {
			return ip.String()
		}
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	// Anonymous clients cannot fill all of the collectors while a device is sending.
	anonymous := r.Header.Get("Authorization") == ""
	if anonymous {
		select {
		case s.anonymousSlots <- struct{}{}:
			defer func() { <-s.anonymousSlots }()
		default:
			writeErr(w, http.StatusTooManyRequests, store.ErrReportLimit.Error())
			return
		}
	}
	select {
	case s.reportSlots <- struct{}{}:
		defer func() { <-s.reportSlots }()
	default:
		writeErr(w, http.StatusTooManyRequests, store.ErrReportLimit.Error())
		return
	}
	var dev store.Device
	limit := int64(report.AnonymousLimit)
	if !anonymous {
		d, ok := s.requireDevice(w, r)
		if !ok {
			return
		}
		dev = d
		limit = report.DeviceLimit
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var p report.Request
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, 413, "上报内容过大")
		} else {
			writeErr(w, 400, "无法读取上报内容")
		}
		return
	}
	if json.Unmarshal(raw, &p) != nil || !p.Valid() {
		writeErr(w, 400, "上报参数无效")
		return
	}
	p.Sanitize()
	payload, err := json.Marshal(p.Payload)
	if err != nil || len(payload) > int(limit) {
		writeErr(w, 413, "上报内容过大")
		return
	}
	ip := s.clientIP(r)
	stack := ""
	if p.Crash != nil {
		stack = p.Crash.Stack
	} else if len(p.UIErrors) > 0 {
		stack = p.UIErrors[len(p.UIErrors)-1].Stack
	}
	id, dup, err := s.store.CreateReport(p.ClientReportID, store.ClientReport{
		DeviceID: dev.ID, TenantID: dev.TenantID, ClientIP: ip,
		Kind: p.Kind, Category: p.Category, Title: p.Title,
		Description: p.Description, Contact: p.Contact,
		AppVersion: p.AppVersion, OS: p.OS, Arch: p.Arch,
		Fingerprint: fingerprint(p.Kind, p.Title, stack), Payload: payload,
	})
	if errors.Is(err, store.ErrReportLimit) {
		writeErr(w, 429, err.Error())
		return
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "duplicate": dup})
}

func (s *Server) registerErrorRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/reports", s.requireAuth(true, s.handleHistory))
	mux.HandleFunc("GET /api/token-events", s.requireAuth(true, s.handleHistory))
	mux.HandleFunc("GET /api/audit-logs", s.requireAuth(true, s.handleHistory))
	mux.HandleFunc("GET /api/swap-requests", s.requireAuth(false, s.handleHistory))
	mux.HandleFunc("GET /api/error-logs/summary", s.requireAuth(true, func(w http.ResponseWriter, r *http.Request, a authCtx) {
		counts, err := s.store.ErrorSummary()
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, 200, counts)
	}))
	mux.HandleFunc("POST /api/error-logs/seen", s.requireAuth(true, func(w http.ResponseWriter, r *http.Request, a authCtx) {
		var batch store.SeenBatch
		if !decodeJSON(w, r, &batch, 65536) {
			return
		}
		if n := len(batch.Reports) + len(batch.Errors); n == 0 || n > 200 {
			writeErr(w, 400, "请选择 1 至 200 条记录")
			return
		}
		versions, err := s.store.MarkErrorsSeen(batch)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"versions": versions})
	}))
	for _, path := range []string{"GET /api/client-reports", "GET /api/client-reports/{id}", "GET /api/client-reports/{id}/download", "PATCH /api/client-reports/{id}", "DELETE /api/client-reports/{id}", "GET /api/server-errors", "GET /api/server-errors/{id}", "POST /api/server-errors/{id}/resolve", "POST /api/server-errors/{id}/reopen", "DELETE /api/server-errors/{id}"} {
		mux.HandleFunc(path, s.requireAuth(true, s.handleErrors))
	}
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request, a authCtx) {
	q := r.URL.Query()
	f := store.HistoryFilter{TenantID: strings.TrimSpace(q.Get("tenantId")), Status: q.Get("status"), TargetType: q.Get("targetType"), Query: q.Get("q")}
	if a.role != "platform" {
		if a.tenantID == "" || (f.TenantID != "" && f.TenantID != a.tenantID) {
			writeStoreErr(w, store.ErrForbidden)
			return
		}
		f.TenantID = a.tenantID
	}
	for key, dst := range map[string]*int{"limit": &f.Limit, "offset": &f.Offset} {
		if raw := q.Get(key); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 0 || (key == "limit" && (v < 1 || v > 200)) {
				writeErr(w, 400, "分页参数无效")
				return
			}
			*dst = v
		}
	}
	var items any
	var total int
	var err error
	switch r.Pattern {
	case "GET /api/audit-logs":
		items, total, err = s.store.AuditLogsPage(f)
	case "GET /api/swap-requests":
		if a.role == "platform" {
			items, total, err = s.store.AdminSwapRequestsPage(f)
		} else {
			items, total, err = s.store.SwapRequestsPage(f)
		}
	case "GET /api/token-events":
		items, total, err = s.store.TokenEventsPage(f)
	case "GET /api/reports":
		var ids []string
		if raw := q.Get("ids"); raw != "" {
			ids = strings.Split(raw, ",")
			if len(ids) > 200 {
				writeErr(w, 400, "最多查询 200 条记录")
				return
			}
		}
		items, total, err = s.store.ReportsPage(store.ReportFilter{IDs: ids, OpenFirst: q.Get("openFirst") == "1", Tenant: f.TenantID, Status: f.Status, Kind: q.Get("kind"), Device: q.Get("device"), Query: f.Query, Limit: f.Limit}, f.Offset)
	default:
		writeStoreErr(w, store.ErrNotFound)
		return
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total})
}

func (s *Server) handleErrors(w http.ResponseWriter, r *http.Request, a authCtx) {
	id := r.PathValue("id")
	client := strings.Contains(r.Pattern, "/client-reports")
	if r.Method == "GET" || r.Method == "HEAD" {
		q := r.URL.Query()
		before, cur, _ := strings.Cut(q.Get("before"), ",")
		at, _ := strconv.ParseInt(before, 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		f := store.ReportFilter{Status: q.Get("status"), Kind: q.Get("kind"), Tenant: q.Get("tenant"), Device: q.Get("device"), Query: q.Get("q"), Component: q.Get("component"), Before: at, BeforeID: cur, Limit: limit}
		if id != "" {
			f = store.ReportFilter{ID: id}
		}
		if client {
			rows, err := s.store.Reports(f)
			if err != nil {
				writeStoreErr(w, err)
				return
			}
			if id == "" {
				writeJSON(w, 200, rows)
				return
			}
			if len(rows) == 0 {
				writeStoreErr(w, store.ErrNotFound)
				return
			}
			if strings.HasSuffix(r.Pattern, "/download") {
				w.Header().Set("Content-Disposition", `attachment; filename="`+rows[0].ID+`.json"`)
			}
			writeJSON(w, 200, rows[0])
			return
		}
		if id == "" {
			f.Status = q.Get("state")
		}
		rows, err := s.store.ServerErrors(f)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		if id == "" {
			writeJSON(w, 200, rows)
			return
		}
		if len(rows) == 0 {
			writeStoreErr(w, store.ErrNotFound)
			return
		}
		writeJSON(w, 200, rows[0])
		return
	}
	var p struct {
		Status, AdminNote *string
		ExpectedVersion   *int64 `json:"expectedVersion"`
	}
	action := "server_error.delete"
	if client {
		action = "client_report.delete"
	}
	if r.Method == "POST" {
		action = "server_error.resolve"
		if strings.HasSuffix(r.Pattern, "/reopen") {
			action = "server_error.reopen"
		}
	}
	if r.Method == "PATCH" {
		action = "client_report.update"
		if !decodeJSON(w, r, &p, 32768) {
			return
		}
		if p.Status == nil && p.AdminNote == nil || p.Status != nil && !slices.Contains([]string{"new", "triaged", "resolved", "ignored"}, *p.Status) {
			writeErr(w, 400, "状态无效")
			return
		}
		if p.AdminNote != nil {
			*p.AdminNote = report.Limit(redact.Text(*p.AdminNote), 4000)
		}
	}
	if raw := r.URL.Query().Get("expectedVersion"); client && r.Method == "DELETE" && raw != "" {
		version, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeErr(w, 400, "报告版本无效")
			return
		}
		p.ExpectedVersion = &version
	}
	var err error
	if client {
		if p.ExpectedVersion == nil {
			writeErr(w, 400, "报告版本无效")
			return
		}
		err = s.store.ChangeReportVersioned(a.actor(), action, id, p.Status, p.AdminNote, *p.ExpectedVersion)
	} else {
		expected := r.URL.Query().Get("expectedVersion")
		if action == "server_error.reopen" && expected == "" {
			writeErr(w, 400, "缺少错误记录版本")
			return
		}
		err = s.store.ChangeError(a.actor(), action, id, expected)
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
