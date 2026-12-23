package agent

import (
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/report"
)

func TestReportFiles(t *testing.T) {
	dir := t.TempDir()
	l := ProcessLog(dir, "agent")
	l.Max = 100
	for range 9 {
		if err := l.Line("ERROR", "test", "rt_SECRET user@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(l.Path + ".3"); err != nil {
		t.Fatal(err)
	}
	if s := l.Tail(100); s == "" || strings.Contains(s, "SECRET") || strings.Contains(s, "user@") {
		t.Fatal(s)
	}
	for range 7 {
		RecordCrash(dir, "desktop", "recovered_panic", 1, "token=SECRET\nstack")
	}
	list, err := PendingCrashes(dir)
	if err != nil || len(list) != 5 || list[0].Stack != "" || strings.Contains(list[0].Summary, "SECRET") {
		t.Fatal(list, err)
	}
	if err = DismissCrashes(dir, nil, true); err != nil {
		t.Fatal(err)
	}
	if list, err = PendingCrashes(dir); len(list) != 0 || err != nil {
		t.Fatal(list, err)
	}
}

func TestReportRetry(t *testing.T) {
	for _, m := range []string{"preview_report", "submit_report", "get_pending_crashes", "dismiss_crash"} {
		if !IsAllowedCoreMethod(m) {
			t.Fatal(m)
		}
	}
	c, home := newTestCore(t)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"access_token":"PRIVATE"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if string(raw) != body {
			t.Errorf("请求与预览不同: %s", raw)
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		_, _ = io.WriteString(w, `{"id":"R-7K3F9Q"}`)
	}))
	defer server.Close()
	c.cfg.ServerURL = server.URL
	c.cfg.InsecureLocal = true
	p := ReportParams{Category: "other", Kind: "manual", Description: "测试", IncludeLogs: true, ShellLogs: "alice@example.com /Users/alice/.codex password=SECRET"}
	v, err := c.reports.Call(t.Context(), "preview_report", p)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	body = string(b)
	if strings.Contains(body, "alice") || strings.Contains(body, "SECRET") || strings.Contains(body, "PRIVATE") || !strings.Contains(body, "a***@example.com") {
		t.Fatal(body)
	}
	p.PreviewID = v.(report.Request).ClientReportID
	other := Reporter{Dir: c.stateDir}
	if _, err = other.Call(t.Context(), "submit_report", p); err == nil {
		t.Fatal("失效预览应拒绝发送")
	}
	p.ShellLogs += "new event"
	v, err = c.reports.Call(t.Context(), "submit_report", p)
	if err != nil || v.(ReportResult).Status != "queued" {
		t.Fatal(v, err)
	}
	file := filepath.Join(c.reports.outbox(), p.PreviewID+".json")
	if _, err = os.Stat(file); err != nil {
		t.Fatal(err)
	}
	c.reports.retry(t.Context())
	if _, err = os.Stat(file); !os.IsNotExist(err) || calls.Load() != 2 {
		t.Fatal(calls.Load(), err)
	}
}

func TestFallbackOnlyUsesShellCrashes(t *testing.T) {
	dir := t.TempDir()
	RecordCrash(dir, "agent", "recovered_panic", 0, "后台堆栈")
	RecordCrash(dir, "desktop", "recovered_panic", 0, "桌面堆栈")
	r := Reporter{Dir: dir}
	list, err := r.Pending()
	if err != nil || len(list) != 1 || list[0].Process != "desktop" {
		t.Fatal(list, err)
	}
	if _, err = r.Call(t.Context(), "dismiss_crash", ReportParams{All: true}); err != nil {
		t.Fatal(err)
	}
	list, err = PendingCrashes(dir)
	if err != nil || len(list) != 1 || list[0].Process != "agent" {
		t.Fatal(list, err)
	}
	if _, err = r.Call(t.Context(), "preview_report", ReportParams{Kind: "crash", Category: "crash", CrashIDs: []string{list[0].ID}}); err == nil {
		t.Fatal("匿名回退不应包含后台堆栈")
	}
}

func TestCrashSinkHousekeeping(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, "crashes")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(folder, name)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(path, old, old)
		return path
	}
	// A dead process's empty sink is reaped; our own live one is kept.
	dead := write("agent-1-999999999.log", "")
	live := write(fmt.Sprintf("agent-1-%d.log", os.Getpid()), "")
	// The helper's own sink captured the panic, so its exit must not add a second record.
	write("agent-2-4242.log", "panic: boom\ngoroutine 1")
	RecordHelperExit(dir, 4242, 2, "后台服务意外退出\npanic: boom")
	list, err := PendingCrashes(dir)
	if err != nil || len(list) != 1 || list[0].ID != "agent-2-4242.log" {
		t.Fatal(list, err)
	}
	if _, err = os.Stat(dead); !os.IsNotExist(err) {
		t.Fatal("dead empty sink kept", err)
	}
	if _, err = os.Stat(live); err != nil {
		t.Fatal("live empty sink removed", err)
	}
	fallback := Reporter{Dir: dir}
	list, err = fallback.Pending()
	if err != nil || len(list) != 1 || list[0].Kind != "helper" || list[0].ExitCode != 2 {
		t.Fatal("helper trace unavailable after disconnect", list, err)
	}
	req, err := fallback.assemble(t.Context(), ReportParams{Kind: "crash", Category: "crash", CrashIDs: []string{list[0].ID}}, true)
	if err != nil || req.Crash == nil || !strings.Contains(req.Crash.Stack, "goroutine 1") {
		t.Fatal("helper trace lost", req.Crash, err)
	}
	// Without a sink for that PID the exit is recorded.
	RecordHelperExit(dir, 4343, 2, "后台服务意外退出")
	if list, err = PendingCrashes(dir); err != nil || len(list) != 2 {
		t.Fatal(list, err)
	}
}

func TestCrashOrderUsesParsedTime(t *testing.T) {
	a := PendingCrash{At: "2026-01-01T00:00:00Z"}
	b := PendingCrash{At: "2026-01-01T00:00:00.1Z"}
	if crashTime(b).Compare(crashTime(a)) <= 0 {
		t.Fatal("fractional second must sort after the whole second")
	}
}

func TestOutboxDropsRejectedReports(t *testing.T) {
	c, _ := newTestCore(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(400)
	}))
	defer server.Close()
	c.cfg.ServerURL = server.URL
	c.cfg.InsecureLocal = true
	enrolled := c.isEnrolledLocked()
	req := report.Request{ClientReportID: "c-" + strings.Repeat("a", 24), Kind: "manual", Category: "other"}
	if !req.Valid() {
		t.Fatal("fixture request invalid")
	}
	q := queuedReport{targetKey(c.cfg, !enrolled), !enrolled, req}
	if err := c.reports.queue(q); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(c.reports.outbox(), req.ClientReportID+".json")
	c.reports.retry(t.Context())
	if _, err := os.Stat(file); !os.IsNotExist(err) || calls.Load() != 1 {
		t.Fatal("rejected report kept in outbox", calls.Load(), err)
	}
}

func TestAnonymousPreviewLimit(t *testing.T) {
	r := Reporter{Dir: t.TempDir()}
	req, err := r.assemble(t.Context(), ReportParams{Kind: "manual", Category: "other", IncludeLogs: true, ShellLogs: strings.Repeat("日志 <测试>\n", 9000)}, true)
	b, _ := json.Marshal(req)
	if err != nil || len(b) > report.AnonymousLimit || len(req.Logs) == 0 {
		t.Fatal(err, len(b), len(req.Logs))
	}
}

func TestReportRejectsUnconfirmedDestination(t *testing.T) {
	for _, cfg := range []string{"{", "null", "", "{}", `{"autoSendCrashReports":true,"serverUrl":42}`} {
		c, _ := newTestCore(t)
		writeTestFile(t, c.configPath(), cfg)
		writeTestFile(t, c.tokenPath, "fixture")
		_ = c.loadConfig()
		for _, r := range []*Reporter{&c.reports, {Dir: c.stateDir}} {
			for _, method := range []string{"preview_report", "submit_report"} {
				if _, err := r.Call(t.Context(), method, ReportParams{Kind: "manual", Category: "other"}); err != errReportTarget {
					t.Fatalf("%s accepted invalid config %q: %v", method, cfg, err)
				}
			}
			if _, err := r.post(t.Context(), queuedReport{}); err != errReportTarget {
				t.Fatal(err)
			}
		}
	}
}

func TestReportRetainsEverySelectedCrash(t *testing.T) {
	r := Reporter{Dir: t.TempDir()}
	for i := range 3 {
		RecordCrash(r.Dir, "desktop", "crash", 1, fmt.Sprintf("trace-%d\n", i)+strings.Repeat("abc<&>\n", 29000))
	}
	list, err := r.Pending()
	if err != nil || len(list) != 3 {
		t.Fatal(len(list), err)
	}
	p := ReportParams{Kind: "crash", Category: "crash"}
	for _, c := range list {
		p.CrashIDs = append(p.CrashIDs, c.ID)
	}
	req, err := r.assemble(t.Context(), p, true)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(req)
	if len(b) > report.AnonymousLimit || strings.Count(req.Crash.Stack, "[堆栈已截断]") != 3 {
		t.Fatal("trace size", len(b))
	}
	for i := range 3 {
		if !strings.Contains(req.Crash.Stack, fmt.Sprintf("trace-%d", i)) {
			t.Fatalf("omitted crash %d", i)
		}
	}
	p.CrashIDs = append(p.CrashIDs, "missing")
	if _, err = r.assemble(t.Context(), p, true); err == nil {
		t.Fatal("missing selection was silently dropped")
	}
}

func TestUnverifiedReportDoesNotAttachCredentialsOrAgentDetails(t *testing.T) {
	c, _ := newTestCore(t)
	if err := os.WriteFile(c.tokenPath, []byte("expired-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ProcessLog(c.stateDir, "agent").Line("INFO", "test", "agent details"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req report.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Header.Get("Authorization") != "" || req.Diagnostics != nil || req.Logs != "shell" {
			t.Error("anonymous report included unexpected data", err)
		}
		_, _ = io.WriteString(w, `{"id":"R-7K3F9Q"}`)
	}))
	defer server.Close()
	c.cfg.ServerURL, c.cfg.InsecureLocal = server.URL, true
	p := ReportParams{Kind: "manual", Category: "other", IncludeLogs: true, ShellLogs: "shell"}
	for _, state := range []string{"revoked", "cert_expired", "login_required"} {
		c.connectionState = "online"
		prev, err := c.reports.Call(t.Context(), "preview_report", p)
		if err != nil {
			t.Fatal(err)
		}
		p.PreviewID = prev.(report.Request).ClientReportID
		c.connectionState = state
		if _, err := c.reports.Call(t.Context(), "submit_report", p); err == nil {
			t.Fatal("changed identity reused a verified preview")
		}
		p.PreviewID = ""
		v, err := c.reports.Call(t.Context(), "submit_report", p)
		if err != nil || v.(ReportResult).Status != "sent" {
			t.Fatal(state, v, err)
		}
	}
}

func TestReportAuthFailurePreservesCrash(t *testing.T) {
	for _, code := range []int{401, 403} {
		c, _ := newTestCore(t)
		if err := os.WriteFile(c.tokenPath, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				t.Error("silently retried anonymously")
			}
			w.WriteHeader(code)
		}))
		defer server.Close()
		c.cfg.ServerURL, c.cfg.InsecureLocal = server.URL, true
		RecordCrash(c.stateDir, "desktop", "crash", 2, "fixture")
		list, err := PendingCrashes(c.stateDir)
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		p := ReportParams{Kind: "crash", Category: "crash", CrashIDs: []string{list[0].ID}}
		if _, err = c.reports.Call(t.Context(), "submit_report", p); err != errIdentity {
			t.Fatal(code, err)
		}
		if list, err = PendingCrashes(c.stateDir); err != nil || len(list) != 1 {
			t.Fatal("crash lost", code, err)
		}
	}
}

func TestFallbackReadsPersistedConsent(t *testing.T) {
	c, _ := newTestCore(t)
	r := Reporter{Dir: c.stateDir}
	if r.AutoSendEnabled() {
		t.Fatal("automatic reports enabled by default")
	}
	c.cfg.AutoSendCrashReports = true
	if err := c.saveConfigLocked(); err != nil || !r.AutoSendEnabled() {
		t.Fatal("missing persisted consent", err)
	}
	if err := os.WriteFile(c.tokenPath, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	saveFixture(t, c.configPath(), UIConfig{AutoSendCrashReports: true})
	if c.loadConfig() == nil || c.isEnrolledLocked() || r.AutoSendEnabled() {
		t.Fatal("unconfirmed destination allowed")
	}
}

func TestAutoReportRefusalRetainsCrashesWithoutRepeatedRequests(t *testing.T) {
	c, _ := newTestCore(t)
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer s.Close()
	c.cfg.ServerURL, c.cfg.InsecureLocal, c.cfg.AutoSendCrashReports = s.URL, true, true
	RecordCrash(c.stateDir, "desktop", "crash", 2, "fixture")
	key := c.autoReportCrashes(t.Context(), "")
	c.autoReportCrashes(t.Context(), key)
	if list, err := PendingCrashes(c.stateDir); err != nil || len(list) != 1 || calls.Load() != 1 {
		t.Fatal("refused crash lost or repeatedly submitted", err, calls.Load())
	}
	RecordCrash(c.stateDir, "desktop", "crash", 3, "new")
	c.autoReportCrashes(t.Context(), key)
	if calls.Load() != 2 {
		t.Fatal("a new batch should be eligible")
	}
}

func TestOutboxConcurrentCapacityAndIdempotence(t *testing.T) {
	dir := t.TempDir()
	r := &Reporter{Dir: dir}
	cfg, _, err := r.config()
	if err != nil {
		t.Fatal(err)
	}
	target := targetKey(cfg, true)
	sample := func(i int) queuedReport {
		return queuedReport{Target: target, Anonymous: true, Request: report.Request{ClientReportID: fmt.Sprintf("report-%d", i), Kind: "manual", Category: "other"}}
	}
	if err = r.queue(sample(0)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 24)
	for i := 1; i <= 24; i++ {
		go func() { done <- (&Reporter{Dir: dir}).queue(sample(i)) }()
	}
	full := 0
	for range 24 {
		e := <-done
		if errors.Is(e, errOutboxFull) {
			full++
		} else if e != nil {
			t.Fatal(e)
		}
	}
	if full != 5 {
		t.Fatalf("full=%d", full)
	}
	if err = r.queue(sample(0)); err != nil {
		t.Fatal(err)
	}
	box, err := r.Call(t.Context(), "get_report_outbox", ReportParams{})
	if err != nil || len(box.(ReportOutbox).Queued) != 20 {
		t.Fatal(box, err)
	}
	if _, err = r.Call(t.Context(), "delete_queued_report", ReportParams{ID: "report-0"}); err != nil {
		t.Fatal(err)
	}
	if err = r.queue(sample(30)); err != nil {
		t.Fatal(err)
	}
}
func TestReportFullDoesNotDropCrashOrBlockDirect(t *testing.T) {
	c, _ := newTestCore(t)
	var code atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := code.Load(); v != 0 {
			w.WriteHeader(int(v))
			return
		}
		io.WriteString(w, `{"id":"R-AB1234"}`)
	}))
	defer srv.Close()
	c.cfg.ServerURL, c.cfg.InsecureLocal = srv.URL, true
	r := &c.reports
	for i := range reportLimit {
		q := queuedReport{targetKey(c.cfg, true), true, report.Request{ClientReportID: fmt.Sprintf("fixture%d", i), Category: "other", Kind: "manual"}}
		if err := r.queue(q); err != nil {
			t.Fatal(err)
		}
	}
	RecordCrash(c.stateDir, "desktop", "crash", 1, "synthetic")
	list, _ := r.Pending()
	p := ReportParams{Kind: "crash", Category: "crash", CrashIDs: []string{list[0].ID}}
	v, err := r.Call(t.Context(), "preview_report", p)
	if err != nil {
		t.Fatal(err)
	}
	p.PreviewID = v.(report.Request).ClientReportID
	for status, want := range map[int32]error{503: errOutboxFull, 429: errReportRate} {
		code.Store(status)
		if _, err = r.Call(t.Context(), "submit_report", p); !errors.Is(err, want) {
			t.Fatal(status, err)
		}
		if list, err = r.Pending(); err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
	}
	code.Store(0)
	v, err = r.Call(t.Context(), "submit_report", p)
	if err != nil || v.(ReportResult).ID != "R-AB1234" {
		t.Fatal(v, err)
	}
}
func TestReportTargetReceiptsAndExpiry(t *testing.T) {
	c, _ := newTestCore(t)
	r := &c.reports
	c.cfg.ReportServerURL = "https://feedback.example.invalid"
	target := targetKey(c.cfg, true)
	q := queuedReport{target, true, report.Request{ClientReportID: "fixture", Kind: "manual", Category: "other", Description: "PRIVATE", Contact: "PRIVATE"}}
	if err := r.queue(q); err != nil {
		t.Fatal(err)
	}
	for i := range 23 {
		q.Request.ClientReportID = fmt.Sprintf("request-%d", i)
		if err := r.record(q, "sent", "R-ABCDEF", false); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(c.stateDir, "reports", "receipts.json")
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "PRIVATE") {
		t.Fatal(err)
	}
	read := func() ReportOutbox {
		v, e := r.manage("get_report_outbox", ReportParams{})
		if e != nil {
			t.Fatal(e)
		}
		return v.(ReportOutbox)
	}
	if b := read(); len(b.Queued) != 1 || len(b.Recent) != 20 || b.Recent[0].ClientReportID != "request-22" {
		t.Fatal(b)
	}
	c.cfg.ReportServerURL = "https://other.example.invalid"
	if _, e := r.post(t.Context(), q); !errors.Is(e, errIdentity) {
		t.Fatal(e)
	}
	if b := read(); b.Used != 1 || len(b.Queued)+len(b.Recent) != 0 {
		t.Fatal(b)
	}
	if _, err := r.manage("delete_queued_report", ReportParams{ID: "fixture"}); err == nil {
		t.Fatal("cross-target deletion")
	}
	c.cfg.ReportServerURL = "https://feedback.example.invalid"
	old := ReportSummary{"old", "sent", time.Now().Add(-8 * 24 * time.Hour), "R-ABCDEF"}
	saveFixture(t, path, map[string][]ReportSummary{target: {old}})
	if b := read(); len(b.Recent) != 0 {
		t.Fatal(b)
	}
}
func TestRateLimitIsNotOffline(t *testing.T) {
	c, _ := newTestCore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(429) }))
	defer srv.Close()
	c.cfg.ServerURL, c.cfg.InsecureLocal = srv.URL, true
	if _, e := c.reports.Call(t.Context(), "submit_report", ReportParams{Kind: "manual", Category: "other"}); !errors.Is(e, errReportRate) {
		t.Fatal(e)
	}
	v, e := c.reports.manage("get_report_outbox", ReportParams{})
	if e != nil || len(v.(ReportOutbox).Queued) != 0 || v.(ReportOutbox).Recent[0].Status != "rate_limited" {
		t.Fatal(v, e)
	}
}

// The client itself refuses the certificate, so nothing about the report leaves
// the computer and waiting would not help.
func TestAnonymousReportNeedsATrustedServer(t *testing.T) {
	other, _ := simCert()
	for _, ca := range []string{"", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Certificate[0]}))} {
		c, _ := newTestCore(t)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("sent to a server that is not trusted")
		}))
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.StartTLS()
		defer srv.Close()
		t.Setenv("OLIVER_ACCTS_REPORT_URL", "")
		c.cfg.ServerURL = srv.URL
		if ca != "" {
			c.cfg.CAPath = filepath.Join(c.stateDir, "ca.pem")
			writeTestFile(t, c.cfg.CAPath, ca)
		}
		if _, err := c.reports.Call(t.Context(), "submit_report", ReportParams{Kind: "manual", Category: "other"}); !errors.Is(err, errReportTLS) {
			t.Fatalf("expected TLS configuration error, got %v", err)
		}
		v, err := c.reports.manage("get_report_outbox", ReportParams{})
		if err != nil || v.(ReportOutbox).Used != 0 || len(v.(ReportOutbox).Queued) != 0 {
			t.Fatal(v, err)
		}
	}
}

func TestAnonymousReportGoesToItsOwnServer(t *testing.T) {
	c, _ := newTestCore(t)
	main := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("sent to the main server")
	}))
	defer main.Close()
	c.cfg.ServerURL = main.URL
	p := ReportParams{Kind: "manual", Category: "other"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.URL.Path != "/agent/v1/reports" {
			t.Error("unexpected report request")
		}
		io.WriteString(w, `{"id":"R-ABC123"}`)
	}))
	defer srv.Close()
	t.Setenv("OLIVER_ACCTS_REPORT_URL", srv.URL)
	c.cfg.InsecureLocal = true
	v, e := c.reports.Call(t.Context(), "submit_report", p)
	if e != nil || !v.(ReportResult).Anonymous || v.(ReportResult).ID != "R-ABC123" {
		t.Fatal(v, e)
	}
}

func TestLoginReportRequiresConfirmedDestination(t *testing.T) {
	old := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("sent to previous site")
	}))
	defer old.Close()
	var calls atomic.Int32
	selected := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(req.Body)
		if req.Header.Get("Authorization") != "" || strings.Contains(string(body), "PRIVATE") {
			t.Error("unexpected attachments")
		}
		io.WriteString(w, `{"id":"R-ABC123"}`)
	}))
	defer selected.Close()
	r := Reporter{Dir: t.TempDir()}
	ca := filepath.Join(r.Dir, "test.pem")
	writeTestFile(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: selected.Certificate().Raw})))
	saveFixture(t, filepath.Join(r.Dir, "ui-config.json"), UIConfig{ServerURL: old.URL, ReportServerURL: old.URL, CAPath: ca})
	p := ReportParams{LoginSite: &selected.URL, Category: "login", Kind: "error", Description: "test", ShellLogs: "PRIVATE"}
	if _, err := r.Call(t.Context(), "submit_report", p); !errors.Is(err, errReportTarget) {
		t.Fatal(err)
	}
	p.Confirmed = true
	p.IncludeLogs = true
	if _, err := r.Call(t.Context(), "submit_report", p); !errors.Is(err, errReportTarget) {
		t.Fatal(err)
	}
	p.IncludeLogs = false
	if _, err := r.Call(t.Context(), "submit_report", p); err != nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
}

func TestCrashRecoveryIsManualScopedAndExpires(t *testing.T) {
	c, _ := newTestCore(t)
	var code atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if status := code.Load(); status != 0 {
			w.WriteHeader(int(status))
		} else {
			io.WriteString(w, `{"id":"R-AB1234"}`)
		}
	}))
	defer server.Close()
	c.cfg.ServerURL, c.cfg.InsecureLocal, c.cfg.BindingID = server.URL, true, "a"
	r := &c.reports
	for _, expire := range []bool{false, true} {
		RecordCrash(c.stateDir, "desktop", "crash", 1, "synthetic")
		list, _ := r.Pending()
		code.Store(503)
		v, err := r.Call(t.Context(), "submit_report", ReportParams{Category: "crash", Kind: "crash", CrashIDs: []string{list[0].ID}})
		if err != nil || v.(ReportResult).Status != "queued" {
			t.Fatal(v, err)
		}
		id := v.(ReportResult).ClientReportID
		if _, err := os.Stat(filepath.Join(r.outbox(), id+".retry")); err != nil {
			t.Fatal(err)
		}
		if _, err := r.resendCrash(t.Context(), id); err == nil {
			t.Fatal("manual retry while still queued")
		}
		code.Store(400)
		r.retry(t.Context())
		read := func() ReportOutbox {
			v, err := r.manage("get_report_outbox", ReportParams{})
			if err != nil {
				t.Fatal(err)
			}
			return v.(ReportOutbox)
		}
		if b := read(); b.Used != 0 || len(b.Recoverable) != 1 || b.Recoverable[0] != id {
			t.Fatal(b)
		}
		c.cfg.BindingID = "b"
		if b := read(); len(b.Recent)+len(b.Recoverable) != 0 {
			t.Fatal("cross identity receipt")
		}
		code.Store(0)
		if _, err := r.resendCrash(t.Context(), id); err == nil {
			t.Fatal("cross identity resend")
		}
		c.cfg.BindingID = "a"
		file := filepath.Join(r.outbox(), id+".retry")
		if expire {
			old := time.Now().Add(-8 * 24 * time.Hour)
			if err := os.Chtimes(file, old, old); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.resendCrash(t.Context(), id); expire != (err != nil) {
			t.Fatal(expire, err)
		}
		if b := read(); len(b.Recoverable) != 0 || !expire && b.Recent[0].ID != "R-AB1234" {
			t.Fatal(b)
		}
		wantAbsent(t, file)
	}
}

func TestCrashBackupRemovedOnDeliveryOrDeletion(t *testing.T) {
	c, _ := newTestCore(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.WriteString(w, `{"id":"R-AB1234"}`)
	}))
	defer server.Close()
	c.cfg.ServerURL, c.cfg.InsecureLocal = server.URL, true
	r := &c.reports
	for _, id := range []string{"delivered", "deleted"} {
		req := report.Request{ClientReportID: id, Category: "crash", Kind: "crash", Payload: report.Payload{Crash: &report.Crash{Process: "desktop"}}}
		if err := r.queue(queuedReport{targetKey(c.cfg, true), true, req}); err != nil {
			t.Fatal(err)
		}
		if id == "deleted" {
			if _, err := r.manage("delete_queued_report", ReportParams{ID: id}); err != nil {
				t.Fatal(err)
			}
		} else {
			r.retry(t.Context())
		}
		wantAbsent(t, filepath.Join(r.outbox(), id+".retry"))
		wantAbsent(t, filepath.Join(r.outbox(), id+".json"))
	}
}
