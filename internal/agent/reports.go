package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/report"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type ReportParams struct {
	Checkup     bool             `json:"checkup,omitempty"`
	LoginSite   *string          `json:"loginSite,omitempty"`
	Confirmed   bool             `json:"confirmed,omitempty"`
	PreviewID   string           `json:"previewId,omitempty"`
	Kind        string           `json:"kind"`
	Category    string           `json:"category"`
	Title       string           `json:"title"`
	Description string           `json:"description"`
	Contact     string           `json:"contact"`
	IncludeLogs bool             `json:"includeLogs"`
	CrashIDs    []string         `json:"crashIds"`
	UIErrors    []report.UIError `json:"uiErrors"`
	ShellLogs   string           `json:"shellLogs"`
	AppVersion  string           `json:"appVersion"`
	ID          string           `json:"id"`
	All         bool             `json:"all"`
}

type ReportResult struct {
	ClientReportID string `json:"clientReportId"`
	Anonymous      bool   `json:"anonymous"`
	Status         string `json:"status"`
	ID             string `json:"id,omitempty"`
	Message        string `json:"message"`
}

type queuedReport struct {
	Target    string         `json:"target"`
	Anonymous bool           `json:"anonymous"`
	Request   report.Request `json:"request"`
}

type Reporter struct {
	ReportServerURL string
	Dir             string
	Core            *Core // nil for the desktop fallback
	mu              sync.Mutex
	previewKey      string
	preview         queuedReport
}

func IsReportMethod(m string) bool {
	return m == "retry_crash_report" || m == "get_report_outbox" || m == "delete_queued_report" || m == "get_pending_crashes" || m == "dismiss_crash" || m == "preview_report" || m == "submit_report"
}

var errReportTarget = errors.New("无法确认反馈接收服务器，请检查本机配置")

func (c *Core) canVerifyReportLocked() bool {
	return c.canAuthenticateUploadLocked() && c.isEnrolledLocked()
}

// AutoSendEnabled also works before the shell has a ready Core snapshot.
func (r *Reporter) AutoSendEnabled() bool {
	cfg, _, err := r.config()
	return err == nil && cfg.AutoSendCrashReports
}

func (r *Reporter) config() (UIConfig, bool, error) {
	var cfg UIConfig
	var enrolled bool
	if c := r.Core; c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.unconfirmedServer {
			return UIConfig{}, false, errReportTarget
		}
		cfg, enrolled = c.cfg, c.canVerifyReportLocked()
	} else {
		raw, err := readOptionalFile(filepath.Join(r.Dir, "ui-config.json"))
		if err != nil {
			return cfg, false, errReportTarget
		}
		if raw == nil {
			cfg.ServerURL = defaultServerURLFromEnv()
		} else if json.Unmarshal(raw, &cfg) != nil {
			return UIConfig{}, false, errReportTarget
		}
	}
	if _, err := ValidateServerURL(cfg.ServerURL, cfg.InsecureLocal); err != nil {
		return UIConfig{}, false, errReportTarget
	}
	if r.ReportServerURL != "" {
		cfg.ReportServerURL = r.ReportServerURL
	}
	if cfg.ReportServerURL == "" {
		cfg.ReportServerURL = os.Getenv("OLIVER_ACCTS_REPORT_URL")
	}
	cfg.ReportServerURL = strings.TrimRight(strings.TrimSpace(cfg.ReportServerURL), "/")
	if !enrolled && cfg.ReportServerURL != "" {
		if _, err := ValidateServerURL(cfg.ReportServerURL, cfg.InsecureLocal); err != nil {
			return UIConfig{}, false, errReportTarget
		}
	}
	return cfg, enrolled, nil
}

func targetKey(cfg UIConfig, anonymous bool) string {
	if anonymous {
		if cfg.BindingID != "" || cfg.DeviceID != "" || cfg.Username != "" {
			return store.HashSHA256(strings.Join([]string{cfg.ServerURL, cfg.ReportServerURL, cfg.TenantID, cfg.DeviceID, cfg.BindingID, cfg.Username}, "\x00"))
		}
		if cfg.ReportServerURL != "" {
			return store.HashSHA256(cfg.ReportServerURL)
		}
		return store.HashSHA256(cfg.ServerURL)
	}
	return store.HashSHA256(cfg.ServerURL + "|" + cfg.TenantID + "|" + cfg.DeviceID)
}

// AppVersion is injected separately from the numeric IPC build.
var AppVersion string

// Give every selected record space, even after JSON escaping. A single large
// trace must never squeeze a later one out of an acknowledged submission.
func crashExcerpt(records []PendingCrash, budget int) string {
	var out strings.Builder
	for i, c := range records {
		if i > 0 {
			fmt.Fprintf(&out, "\n--- %s %s ---\n", c.Process, c.At)
		}
		part := report.Bytes(c.Stack, budget)
		out.WriteString(part)
		if len(part) < len(c.Stack) {
			out.WriteString("\n[堆栈已截断]")
		}
	}
	return out.String()
}

func (r *Reporter) assemble(ctx context.Context, p ReportParams, anonymous bool) (report.Request, error) {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	id := fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	req := report.Request{ClientReportID: id, Kind: p.Kind, Category: p.Category, Description: p.Description, Contact: p.Contact, Title: p.Title, OS: runtime.GOOS, Arch: runtime.GOARCH, AppVersion: p.AppVersion}
	if req.AppVersion == "" {
		req.AppVersion = AppVersion
		if req.AppVersion == "" {
			req.AppVersion = handshake("", 2, SnapshotSchemaVersion).Build
		}
	}
	if !req.Valid() {
		return req, errors.New("上报参数无效")
	}
	req.OccurredAt = time.Now().UTC().Format(time.RFC3339)
	var selected []PendingCrash
	if len(p.CrashIDs) > 0 {
		list, err := updateCrashes(r.Dir, nil)
		if err != nil {
			return req, err
		}
		for _, item := range list {
			if !slices.Contains(p.CrashIDs, item.ID) {
				continue
			}
			if r.Core == nil && item.Process != "desktop" && item.Kind != "helper" {
				return req, errors.New("请在后台服务恢复后上报此记录")
			}
			item.Stack = report.Diagnostic(item.Stack)
			selected = append(selected, item)
			if req.Crash == nil {
				req.Crash = &report.Crash{Process: item.Process, ExitCode: item.ExitCode}
				req.OccurredAt = item.At
				if req.Title == "" {
					req.Title = item.Summary
				}
			}
		}
		if len(selected) != len(p.CrashIDs) {
			return req, errors.New("找不到所选崩溃记录")
		}
	}
	if req.Title == "" {
		req.Title = p.Description
	}
	if p.IncludeLogs {
		if c := r.Core; c != nil && !anonymous {
			d, err := c.dispatch(ctx, "export_diagnostics", nil)
			if err != nil {
				return req, err
			}
			raw, err := json.Marshal(d)
			if err != nil {
				return req, err
			}
			if err = json.Unmarshal(raw, &req.Diagnostics); err != nil {
				return req, err
			}
			if active, ok := req.Diagnostics["activeAccount"].(map[string]any); ok && active["source"] == "personal" {
				delete(active, "id")
			}
			req.Logs = ProcessLog(r.Dir, "agent").Tail(384 << 10)
		}
		req.Logs += report.Bytes(report.Diagnostic(p.ShellLogs), 128<<10)
		req.UIErrors = p.UIErrors
	}
	req.Sanitize()
	// Limit the actual encoded bytes, including JSON escaping, before preview.
	limit := report.DeviceLimit
	if anonymous {
		limit = report.AnonymousLimit
	}
	var stackBudget int
	if len(selected) > 0 {
		stackBudget = min(512<<10, limit)/len(selected) - 256
		req.Crash.Stack = crashExcerpt(selected, stackBudget)
	}
	for {
		raw, err := json.Marshal(req)
		if err != nil {
			return req, err
		}
		if len(raw) <= limit {
			return req, nil
		}
		switch {
		case len(req.Logs) > 0:
			n := max(len(req.Logs)/2, len(req.Logs)-(len(raw)-limit))
			_, req.Logs, _ = strings.Cut(req.Logs[len(req.Logs)-n:], "\n")
		case len(req.UIErrors) > 0:
			req.UIErrors = req.UIErrors[1:]
		case req.Diagnostics != nil:
			req.Diagnostics = nil
		case stackBudget > 256:
			stackBudget /= 2
			req.Crash.Stack = crashExcerpt(selected, stackBudget)
		default:
			return req, errors.New("上报内容过大")
		}
	}
}

// Pending limits fallback operations to shell records, including helper
// exits observed by the shell. The helper owns its own runtime tracebacks.
func (r *Reporter) Pending() ([]PendingCrash, error) {
	list, err := PendingCrashes(r.Dir)
	if r.Core == nil {
		list = slices.DeleteFunc(list, func(c PendingCrash) bool { return c.Process != "desktop" && c.Kind != "helper" })
	}
	return list, err
}

func (r *Reporter) Call(ctx context.Context, m string, p ReportParams) (any, error) {
	switch m {
	case "retry_crash_report":
		return r.resendCrash(ctx, p.ID)
	case "get_report_outbox", "delete_queued_report":
		return r.manage(m, p)
	case "get_pending_crashes":
		return r.Pending()
	case "dismiss_crash":
		if r.Core != nil {
			return true, DismissCrashes(r.Dir, []string{p.ID}, p.All)
		}
		list, err := r.Pending()
		if err != nil {
			return nil, err
		}
		var ids []string
		for _, c := range list {
			if p.All || p.ID == c.ID {
				ids = append(ids, c.ID)
			}
		}
		return true, DismissCrashes(r.Dir, ids, false)
	case "preview_report", "submit_report":
	default:
		return nil, errors.New("未知操作")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var cfg UIConfig
	var enrolled bool
	var err error
	if p.LoginSite != nil {
		// An edited address is not a trusted destination for attachments or automatic retries.
		if r.Core != nil || p.Category != "login" || p.Kind != "error" || p.IncludeLogs || len(p.CrashIDs) != 0 || !p.Confirmed {
			return nil, errReportTarget
		}
		if _, err := ValidateServerURL(*p.LoginSite, false); err != nil {
			return nil, errReportTarget
		}
		p.ShellLogs, p.UIErrors = "", nil
		if local, _, e := r.config(); e == nil {
			cfg.CAPath = local.CAPath
		}
		cfg.ServerURL = *p.LoginSite
	} else {
		cfg, enrolled, err = r.config()
		if err != nil {
			return nil, err
		}
	}
	if p.Checkup && (p.Kind != "manual" || p.Category != "other" || p.IncludeLogs || p.Contact != "" || len(p.CrashIDs) != 0 || m == "submit_report" && p.PreviewID == "") {
		return nil, errors.New("请重新预览体检结果")
	}
	target := targetKey(cfg, !enrolled)
	// Changing logs between preview and submit must not silently add data.
	fields := p
	fields.PreviewID = ""
	fields.ShellLogs = ""
	fields.UIErrors = nil
	raw, _ := json.Marshal(fields)
	key := store.HashSHA256(target + string(raw))
	if p.Checkup {
		// Re-enrollment may reuse a device ID. A preview belongs to one login.
		key = store.HashSHA256(key + "|" + cfg.BindingID)
	}
	q := r.preview
	if m == "submit_report" && p.PreviewID != "" && (p.PreviewID != q.Request.ClientReportID || r.previewKey != key) {
		return nil, errors.New("预览已失效，请重新查看将发送的内容")
	}
	if m == "preview_report" || p.PreviewID == "" {
		req, err := r.assemble(ctx, p, !enrolled)
		if err != nil {
			return nil, err
		}
		q = queuedReport{target, !enrolled, req}
	}
	if m == "preview_report" {
		r.previewKey = key
		r.preview = q
		if p.Checkup {
			// Local preview metadata. Only q.Request is queued or transmitted.
			destination := cfg.ServerURL
			if !enrolled && cfg.ReportServerURL != "" {
				destination = cfg.ReportServerURL
			}
			return struct {
				report.Request
				Anonymous   bool   `json:"anonymous"`
				Destination string `json:"destination"`
			}{q.Request, !enrolled, destination}, nil
		}
		return q.Request, nil
	}
	var id string
	if p.LoginSite != nil {
		id, err = r.postTo(ctx, q, cfg, false)
		if err != nil && reportFailure(err) == "" {
			return nil, errors.New("反馈未送达，未排队。请核对站点后手动重试")
		}
	} else {
		id, err = r.post(ctx, q)
	}
	result := ReportResult{Status: "sent", ID: id, Message: "已发送，编号 " + id}
	if err != nil {
		if status := reportFailure(err); status != "" {
			_ = r.record(q, status, "", false)
			return nil, err
		}
		if err = r.queue(q); err != nil {
			if errors.Is(err, errOutboxFull) {
				return nil, err
			}
			return nil, errors.New("无法保存问题反馈，请稍后再试")
		}
		result = ReportResult{Status: "queued", Message: "已保存，稍后自动重试"}
	} else if r.record(q, "sent", id, false) != nil {
		result.Message += "（本机回执保存失败）"
	}
	result.ClientReportID = q.Request.ClientReportID
	result.Anonymous = q.Anonymous
	r.previewKey = ""
	r.preview = queuedReport{}
	if len(p.CrashIDs) > 0 {
		_ = DismissCrashes(r.Dir, p.CrashIDs, false)
	}
	return result, nil
}

var (
	errReportRate = errors.New("反馈请求已被限流（429），请稍后手动重试")
	errReportTLS  = errors.New("匿名反馈 TLS 握手失败，请检查证书或通过 OLIVER_ACCTS_REPORT_URL 配置独立反馈地址")
	errRejected   = errors.New("上报未被接受，请检查内容后重试")
	// errIdentity means the queued report targets a server/device identity the
	// client no longer has; it may come back after a re-login, so it only expires.
	errIdentity = errors.New("上报身份已变化")
)

// staleIdentityAge bounds how long an outbox entry waits for its identity to return.
const staleIdentityAge = 7 * 24 * time.Hour

var reportID = regexp.MustCompile(`^R-[A-Z0-9]{6,16}$`)

func reportFailure(err error) string {
	switch {
	case errors.Is(err, errReportRate):
		return "rate_limited"
	case errors.Is(err, errRejected):
		return "rejected"
	case errors.Is(err, errReportTarget), errors.Is(err, errReportTLS):
		return "configuration_error"
	case errors.Is(err, errIdentity):
		return "identity_changed"
	}
	return ""
}
func (r *Reporter) post(ctx context.Context, q queuedReport) (string, error) {
	cfg, enrolled, err := r.config()
	if err != nil {
		return "", err
	}
	return r.postTo(ctx, q, cfg, enrolled)
}

func (r *Reporter) postTo(ctx context.Context, q queuedReport, cfg UIConfig, enrolled bool) (string, error) {
	var err error
	if q.Target != targetKey(cfg, q.Anonymous) || !q.Anonymous && !enrolled {
		return "", errIdentity
	}
	var hc *http.Client
	if q.Anonymous {
		if cfg.ReportServerURL != "" {
			if _, e := ValidateServerURL(cfg.ReportServerURL, cfg.InsecureLocal); e != nil {
				return "", errReportTarget
			}
			cfg.ServerURL = cfg.ReportServerURL
		}
		hc, err = NewBearerClient("", cfg.CAPath)
		if err != nil {
			return "", errReportTarget
		}
	} else {
		c := r.Core
		c.mu.Lock()
		if targetKey(c.cfg, false) != q.Target || !c.canVerifyReportLocked() {
			c.mu.Unlock()
			return "", errIdentity
		}
		hc, _, err = c.buildClientLocked()
		c.mu.Unlock()
	}
	if err != nil {
		return "", err
	}
	defer hc.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := json.Marshal(q.Request)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(cfg.ServerURL, "/")+"/agent/v1/reports", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	process := "agent"
	if r.Core == nil {
		process = "desktop"
	}
	resp, err := hc.Do(req)
	if err != nil {
		_ = ProcessLog(r.Dir, process).Line("WARN", "report", "发送请求失败")
		if q.Anonymous && cfg.ReportServerURL == "" {
			detail := strings.ToLower(err.Error())
			if strings.Contains(detail, "tls:") || strings.Contains(detail, "x509:") {
				return "", errReportTLS
			}
		}
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		_ = ProcessLog(r.Dir, process).Line("WARN", "report", fmt.Sprintf("HTTP %d", resp.StatusCode))
		// Never resend an authenticated preview anonymously or discard a crash
		// when the server rejects the current identity.
		if resp.StatusCode == http.StatusTooManyRequests {
			return "", errReportRate
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", errIdentity
		}
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 408 {
			return "", errRejected
		}
		return "", errors.New("上报请求失败")
	}
	var res struct{ ID string }
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&res) != nil || !reportID.MatchString(res.ID) {
		return "", errors.New("上报响应无效")
	}
	if c := r.Core; c != nil {
		c.mu.Lock()
		c.appendLogLocked("report", "已提交问题反馈 "+res.ID)
		c.mu.Unlock()
	}
	return res.ID, nil
}

func (r *Reporter) outbox() string { return filepath.Join(r.Dir, "reports", "outbox") }

func (r *Reporter) retry(ctx context.Context) {
	dir := r.outbox()
	if _, err := os.Lstat(dir); err == nil {
		if unlock, err := reportLock(dir, outboxPatience); err == nil {
			_, _ = r.historyLocked("", nil)
			r.recoverableLocked("", false)
			unlock()
		}
	}
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, f.Name())
		raw, err := readOptionalFile(path)
		var q queuedReport
		if err != nil || json.Unmarshal(raw, &q) != nil || !q.Request.Valid() || f.Name() != q.Request.ClientReportID+".json" {
			continue
		}
		q.Request.Sanitize()
		id, err := r.post(ctx, q)
		status := reportFailure(err)
		switch {
		case err == nil:
			status = "sent"
		case errors.Is(err, errReportTarget):
			continue // No confirmed destination. Keep the original queue intact.
		case errors.Is(err, errIdentity):
			info, e := f.Info()
			if e != nil || time.Since(info.ModTime()) <= staleIdentityAge {
				continue
			}
			status = "expired"
		case status == "":
			continue
		}
		if err := r.record(q, status, id, true); err != nil {
			_ = ProcessLog(r.Dir, "agent").Line("WARN", "report", "保存反馈回执失败")
			continue
		}
		if r.Core != nil {
			cfg, verified, e := r.config()
			if e != nil || verified == q.Anonymous || targetKey(cfg, !verified) != q.Target {
				continue
			}
			event := "report_failed"
			if status == "sent" {
				event = "report_sent"
			}
			r.Core.emit(event, map[string]string{"id": id, "clientReportId": q.Request.ClientReportID, "status": status})
		}
	}
}

// A permanent refusal applies to this batch and identity for the current
// session only. Keep the originals available for manual review and submission.
func (c *Core) autoReportCrashes(ctx context.Context, refused string) string {
	list, err := PendingCrashes(c.stateDir)
	if err != nil || len(list) == 0 {
		return ""
	}
	cfg, verified, err := c.reports.config()
	if err != nil || !cfg.AutoSendCrashReports {
		return ""
	}
	p := ReportParams{Kind: "crash", Category: "crash", IncludeLogs: true}
	for _, item := range list {
		p.CrashIDs = append(p.CrashIDs, item.ID)
	}
	key := targetKey(cfg, !verified) + strings.Join(p.CrashIDs, "\n")
	if key == refused {
		return refused
	}
	p.ShellLogs = ProcessLog(c.stateDir, "desktop").Tail(128 << 10)
	if _, err := c.reports.Call(ctx, "submit_report", p); reportFailure(err) != "" {
		c.emit("report_failed", map[string]string{"status": reportFailure(err)})
		return key
	}
	return ""
}

func (c *Core) reportLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	var refused string
	for {
		c.reports.retry(ctx)
		refused = c.autoReportCrashes(ctx, refused)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-c.reportWake:
		}
	}
}
