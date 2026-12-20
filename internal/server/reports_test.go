package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
	call("POST", path, strings.Repeat("x", 256<<10+1), "", 413)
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
	item := "/api/client-reports/" + rows[0].ID
	call("PATCH", item, `{"status":"resolved","adminNote":"password=SECRET"}`, admin, 200)
	if data := call("GET", item+"/download", "", admin, 200); strings.Contains(data, "SECRET") || !strings.Contains(data, `"status":"resolved"`) {
		t.Fatal(data)
	}
	if data := call("GET", "/api/client-reports?status=resolved", "", admin, 200); strings.Contains(data, `"payload":`) {
		t.Fatal(data)
	}
	call("DELETE", item, "", admin, 200)
	call("GET", item, "", admin, 404)
	if verified != 1 {
		t.Fatal(verified)
	}
	if err = f.store.CreateSession(f.sessionHash("limited"), "tenant", f.device.TenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	call("GET", "/api/client-reports", "", "limited", 403)
	call("GET", "/api/error-logs/summary", "", "limited", 403)
	call("POST", "/api/server-errors/abc/resolve", "", "limited", 403)
}

func TestErrorMiddleware(t *testing.T) {
	f := newGatewayFixture(t, nil)
	for _, status := range []int{400, 503, 500} {
		w := httptest.NewRecorder()
		f.trackRequests(func(w http.ResponseWriter, r *http.Request) {
			if status == 500 {
				panic("token=SECRET")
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
