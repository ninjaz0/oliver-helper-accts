package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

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
