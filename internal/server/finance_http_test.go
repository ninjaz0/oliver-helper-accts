package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFinanceAdminOnly(t *testing.T) {
	f := newGatewayFixture(t, nil)
	tenant := f.device.TenantID
	const path = "/api/admin/finance"
	day := f.store.Now().UTC().Add(8 * time.Hour).Format(time.DateOnly)
	read := path + "?from=" + day + "&to=" + day
	const mark = "private-finance-example"
	body := map[string]any{"items": []any{map[string]any{"kind": "expense", "day": day, "amount": 987654321, "name": "=sum(1)", "category": mark}}}
	f.asTenant(t, tenant, "GET", read, nil, 403)
	for _, suffix := range []string{"&view=accounts", "&view=csv"} {
		controlRequest(t, f, "tenant-"+tenant, "GET", read+suffix, nil, 403)
	}
	controlRequest(t, f, "tenant-"+tenant, "POST", path, body, 403)
	f.call(t, path, body, 200)
	f.call(t, path, map[string]any{"items": []any{map[string]any{"kind": "cost", "account": "unknown", "amount": 1}}}, 400)
	report := f.call(t, read, nil, 200)
	if report["total"].(map[string]any)["profit"] != -987654321.0 {
		t.Fatal(report)
	}
	// Exercise actual cost, direct-sale and recovery records as well as a
	// free-text expense. The extra sale and loss both net to zero.
	db := rawDB(t, f.dbPath)
	now := f.store.Now().Unix()
	if _, err := db.Exec(`INSERT INTO exclusive_accounts(id,email,enc_profile,created_at,ends_at) VALUES
 ('exc_direct','direct@example.invalid',X'00',?1,?1+86400),
 ('exc_stock','stock@example.invalid',X'00',?1,?1+86400)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO audit_logs(id,actor,action,target_id,at) VALUES('example-log','platform','exclusive.assign','exc_direct',?)`, now); err != nil {
		t.Fatal(err)
	}
	f.call(t, path, map[string]any{"items": []any{
		map[string]any{"kind": "cost", "account": "exc_direct", "amount": 12345678},
		map[string]any{"kind": "sale", "account": "exc_direct", "amount": 12345678},
		map[string]any{"kind": "cost", "account": "exc_stock", "amount": 6543210},
		map[string]any{"kind": "loss", "account": "exc_stock", "day": day, "name": "sample loss"},
	}}, 200)
	f.call(t, path, map[string]any{"items": []any{
		map[string]any{"kind": "recovery", "account": "exc_stock", "day": day, "amount": 6543210},
	}}, 200)
	totals := f.call(t, read, nil, 200)["total"].(map[string]any)
	if totals["profit"] != -987654321.0 || totals["recovered"] != 6543210.0 || totals["income"] != 12345678.0 {
		t.Fatal(totals)
	}
	for _, v := range []any{
		controlRequest(t, f, "tenant-"+tenant, "GET", "/api/state", nil, 200),
		controlRequest(t, f, "tenant-"+tenant, "GET", "/api/shop", nil, 200),
		f.call(t, "/agent/v1/state", nil, 200), f.call(t, "/api/state", nil, 200),
	} {
		raw, _ := json.Marshal(v)
		for _, k := range []string{mark, "987654321", "12345678", "6543210", "sample loss", `"profit":`, `"recovered":`, `"finance":`, `"cost":`, `"sale":`} {
			if bytes.Contains(raw, []byte(k)) {
				t.Fatalf("financial data in snapshot: %s", k)
			}
		}
	}
	for _, url := range []string{"/", "/admin/", read + "&view=csv"} {
		req := httptest.NewRequest("GET", url, nil)
		w := httptest.NewRecorder()
		f.Handler().ServeHTTP(w, req)
		if strings.Contains(w.Body.String(), mark) || strings.Contains(w.Body.String(), "987654321") {
			t.Fatal("public response")
		}
		if strings.HasPrefix(url, path) {
			if w.Code != 401 {
				t.Fatal(w.Code)
			}
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-session"})
			w = httptest.NewRecorder()
			f.Handler().ServeHTTP(w, req)
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "'=sum(1)") || !strings.Contains(w.Body.String(), "-9876543.21") {
				t.Fatal(w.Code, w.Header(), w.Body)
			}
		}
	}
}
