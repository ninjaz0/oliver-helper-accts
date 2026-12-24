package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestReportEndpoints(t *testing.T) {
	f := newGatewayFixture(t, nil)
	h := f.Handler()
	call := func(method, path, body, cookie string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
		}
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	const path = "/agent/v1/reports"
	broken := httptest.NewRequest("POST", path, iotest.ErrReader(io.ErrUnexpectedEOF))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, broken)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("interrupted body returned %d", w.Code)
	}
	call("POST", path, strings.Repeat("x", 64<<10+1), "", 413)
	call("POST", path, `{"clientReportId":"bad","kind":"bogus","category":"other"}`, "", 400)
	for i := range 6 {
		status := 200
		if i == 5 {
			status = 429
		}
		call("POST", path, fmt.Sprintf(`{"clientReportId":"r%d","kind":"error","category":"login","title":"password=SECRET","logs":"eyJfoo.SECRET.bar rt_SECRET","diagnostics":{"refresh_token":"SECRET"}}`, i), "", status)
	}
	body := map[string]any{"clientReportId": "r0", "kind": "manual", "category": "other"}
	f.call(t, path, body, 200)
	if d := f.call(t, path, body, 200); d["duplicate"] != true {
		t.Fatal(d)
	}
	rows, err := f.store.Reports(store.ReportFilter{})
	if err != nil || len(rows) != 6 {
		t.Fatal(rows, err)
	}
	verified := 0
	for _, r := range rows {
		if r.Verified {
			verified++
		}
		out := call("GET", "/api/client-reports/"+r.ID, "", "admin-session", 200)
		if strings.Contains(out, "SECRET") {
			t.Fatal(out)
		}
	}
	const admin = "admin-session"
	page := f.call(t, "/api/reports?limit=1&offset=1&openFirst=1", nil, 200)
	order, ok := page["order"].([]any)
	if !ok || len(order) != 6 || order[1] != rows[1].ID {
		t.Fatal(page)
	}
	if num(page["total"]) != 6 || len(rowsOf(t, page, "items")) != 1 {
		t.Fatal(page)
	}
	edit := fmt.Sprintf(`{"expectedVersion":%d,"status":"triaged"}`, rows[0].Version)
	item := "/api/client-reports/" + rows[0].ID
	call("PATCH", item, `{"status":"resolved"}`, admin, 400)
	call("PATCH", item, edit, admin, 200)
	call("PATCH", item, edit, admin, 409)
	call("PATCH", item, fmt.Sprintf(`{"expectedVersion":%d,"status":"resolved","adminNote":"password=SECRET"}`, rows[0].Version+1), admin, 200)
	call("DELETE", item, "", admin, 400)
	if data := call("GET", item+"/download", "", admin, 200); strings.Contains(data, "SECRET") || !strings.Contains(data, `"status":"resolved"`) {
		t.Fatal(data)
	}
	if data := call("GET", "/api/client-reports?status=resolved", "", admin, 200); strings.Contains(data, `"payload":`) {
		t.Fatal(data)
	}
	call("DELETE", item+"?expectedVersion=x", "", admin, 400)
	call("DELETE", fmt.Sprintf("%s?expectedVersion=%d", item, rows[0].Version), "", admin, 409)
	call("DELETE", fmt.Sprintf("%s?expectedVersion=%d", item, rows[0].Version+2), "", admin, 200)
	call("GET", item, "", admin, 404)
	if verified != 1 {
		t.Fatal(verified)
	}
	if err = f.store.CreateSession(f.sessionHash("limited"), "tenant", f.device.TenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	call("GET", "/api/client-reports", "", "limited", 403)
	call("GET", "/api/error-logs/summary", "", "limited", 403)
	call("POST", "/api/error-logs/seen", "{}", "limited", 403)
	call("POST", "/api/error-logs/seen", "{}", admin, 400)
	call("POST", "/api/server-errors/abc/reopen", "{}", "limited", 403)
	call("POST", "/api/server-errors/abc/resolve", "", "limited", 403)
}

func TestErrorMiddleware(t *testing.T) {
	f := newGatewayFixture(t, nil)
	for _, status := range []int{400, 503, 500} {
		w := httptest.NewRecorder()
		f.trackRequests(func(w http.ResponseWriter, r *http.Request) {
			if status == 500 {
				panic("token=SECRET SECRET@example.test /Users/SECRET/log")
			}
			writeErr(w, status, "错误")
		}).ServeHTTP(w, httptest.NewRequest("GET", "/test?token=SECRET", nil))
		if w.Code != status {
			t.Fatal(w.Code)
		}
	}
	f.errors.Close()
	rows, err := f.store.ServerErrors(store.ReportFilter{})
	if err != nil || len(rows) != 2 || strings.Contains(fmt.Sprint(rows), "SECRET") {
		t.Fatal(rows, err)
	}
}

func TestFingerprintKeepsApplicationFrames(t *testing.T) {
	stack := func(fn string) string {
		return "goroutine 7 [running]:\nruntime/debug.Stack()\n\t/go/src/runtime/debug/stack.go:26 +0x5e\n" +
			"github.com/x/internal/server.(*Server).serveRecorded.func1()\n\t/src/errlog.go:160 +0x1\n" +
			"panic({0x1, 0x2})\n\t/go/src/runtime/panic.go:787 +0x1\n" +
			"github.com/x/internal/server.(*Server)." + fn + "(0xc000123, 0xc000456)\n\t/src/a.go:10 +0x1\n"
	}
	const msg = "runtime error: invalid memory address or nil pointer dereference"
	a, b := fingerprint("http|panic", msg, stack("handleA")), fingerprint("http|panic", msg, stack("handleB"))
	if a == b {
		t.Fatal("different panicking handlers share a fingerprint")
	}
	if again := fingerprint("http|panic", msg, strings.ReplaceAll(stack("handleA"), "0xc000123", "0xc999999")); again != a {
		t.Fatal("argument values changed the fingerprint")
	}
}

func TestPanicAfterPartialWriteAbortsConnection(t *testing.T) {
	f := newGatewayFixture(t, nil)
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Fatalf("recovered %v, want http.ErrAbortHandler", v)
		}
	}()
	f.trackRequests(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("partial"))
		panic("boom")
	}).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/test", nil))
}

func TestClientIPHonorsTrustedProxy(t *testing.T) {
	r := httptest.NewRequest("POST", "/agent/v1/reports", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9")
	if ip := (&Server{}).clientIP(r); ip != "127.0.0.1" {
		t.Fatal("untrusted proxy header used:", ip)
	}
	if ip := (&Server{trustProxy: true}).clientIP(r); ip != "203.0.113.9" {
		t.Fatal("trusted proxy address not used:", ip)
	}
}

func TestErrorInboxSeen(t *testing.T) {
	f := newGatewayFixture(t, nil)
	r := store.ClientReport{Kind: "manual", Payload: []byte("{}")}
	id, _, err := f.store.CreateReport("inbox", r)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.store.CreateReport("other", r); err != nil {
		t.Fatal(err)
	}
	e := store.ServerError{Fingerprint: "fp", Level: "error", FirstSeen: 1, LastSeen: 1}
	push := func() {
		t.Helper()
		if err := f.store.UpsertServerErrors([]store.ServerError{e}); err != nil {
			t.Fatal(err)
		}
	}
	push()
	const summary = "/api/error-logs/summary"
	const seen = "/api/error-logs/seen"
	const item = "/api/server-errors/fp"
	check := func(n, open, ns, os int) {
		t.Helper()
		m := f.call(t, summary, nil, 200)
		for key, want := range map[string]int{"newReports": n, "openReports": open, "newServerErrors": ns, "openServerErrors": os} {
			if m[key] == nil || num(m[key]) != int64(want) {
				t.Fatalf("want %s=%d, got %v", key, want, m)
			}
		}
	}
	check(2, 2, 1, 1)
	version := func() string { return f.call(t, item, nil, 200)["version"].(string) }
	v := version()
	batch := map[string]any{"reports": []any{map[string]any{"id": id, "version": 1}}, "errors": []any{map[string]any{"fingerprint": "fp", "version": v}}}
	f.call(t, seen, batch, 200)
	f.call(t, seen, batch, 200)
	check(1, 2, 0, 1)
	if got := f.call(t, "/api/client-reports/"+id, nil, 200); got["status"] != "triaged" || num(got["version"]) != 2 {
		t.Fatal(got)
	}
	push() // Same second, same fingerprint. A delayed acknowledgement must miss it.
	f.call(t, seen, batch, 200)
	check(1, 2, 1, 1)
	f.call(t, item+"/resolve?expectedVersion="+v, map[string]any{}, 409)
	f.call(t, item+"/resolve?expectedVersion="+version(), map[string]any{}, 200)
	check(1, 2, 0, 0)
	v = version()
	f.call(t, item+"/reopen?expectedVersion="+v, map[string]any{}, 200)
	check(1, 2, 0, 1)
	f.call(t, item+"/resolve?expectedVersion="+version(), map[string]any{}, 200)
	f.call(t, item+"/reopen?expectedVersion="+v, map[string]any{}, 409)
	push()
	check(1, 2, 1, 1)
}

func TestServerErrorWritesRequireVersion(t *testing.T) {
	for _, tc := range []struct{ method, path string }{
		{"POST", "/resolve"}, {"POST", "/reopen"}, {"DELETE", ""},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			f := newGatewayFixture(t, nil)
			e := store.ServerError{Fingerprint: "fp", Level: "error", FirstSeen: 1, LastSeen: 1}
			if err := f.store.UpsertServerErrors([]store.ServerError{e}); err != nil {
				t.Fatal(err)
			}
			item := "/api/server-errors/fp"
			version := f.call(t, item, nil, 200)["version"].(string)
			f.call(t, item+"/resolve?expectedVersion="+version, map[string]any{}, 200)
			if tc.path != "/reopen" {
				if err := f.store.UpsertServerErrors([]store.ServerError{e}); err != nil {
					t.Fatal(err)
				}
			}
			before := f.call(t, item, nil, 200)["version"]
			for _, suffix := range []string{"", "?expectedVersion=" + version} {
				req := httptest.NewRequest(tc.method, item+tc.path+suffix, nil)
				req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-session"})
				w := httptest.NewRecorder()
				f.Handler().ServeHTTP(w, req)
				if w.Code != 409 || !strings.Contains(w.Body.String(), "刷新") {
					t.Fatalf("got %d %s", w.Code, w.Body.String())
				}
			}
			if got := f.call(t, item, nil, 200)["version"]; got != before {
				t.Fatalf("version changed: %v to %v", before, got)
			}
		})
	}
}
