package agent

import (
	"encoding/json"
	"fmt"
	"io"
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
