package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func controlRequest(t *testing.T, f *gatewayFixture, session, method, path string, body any, want int) map[string]any {
	t.Helper()
	var data []byte
	if body != nil {
		data = mustJSON(t, body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	w := httptest.NewRecorder()
	f.Handler().ServeHTTP(w, req)
	var out map[string]any
	if w.Code != want || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, want, w.Body)
	}
	return out
}

func TestPoolDeleteConfirmationAndVersion(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	account := addShareAccount(t, e.store, "pool-visible")
	p, err := e.store.CreatePool("preview", "", []string{account}, "platform_key")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.store.UpdateTenant(e.tenant, store.TenantInput{Name: "UsageT1", MaxDevices: 5, MaxSharedGrants: 5, Pools: []store.TenantPoolInput{{PoolID: p}}}, "platform_key"); err != nil {
		t.Fatal(err)
	}
	e.shareGrant(t, account, e.device.ID)
	path := "/api/pools/" + p
	preview := e.call(t, path+"/delete-preview", nil, 200)
	if len(rowsOf(t, preview, "active")) != 1 {
		t.Fatal(preview)
	}
	if out := e.call(t, path+"/membership-preview", map[string]any{"accountIds": []string{}}, 200); len(rowsOf(t, out, "active")) != 1 {
		t.Fatal(out)
	}
	unbind := e.call(t, "/api/tenants/"+e.tenant+"/pools/"+p+"/unbind-preview", nil, 200)
	if len(rowsOf(t, unbind, "active")) != 1 {
		t.Fatal(unbind)
	}
	// Unbinding is refused as a whole if the reviewed impact has changed.
	edit := map[string]any{"name": "Renamed", "maxDevices": 5, "maxSharedGrants": 5, "pools": []any{}, "unbindDigests": map[string]any{p: "stale"}}
	refused := controlRequest(t, e.gatewayFixture, "admin-session", "PATCH", "/api/tenants/"+e.tenant, edit, 409)
	if refused["code"] != "pool_impact_conflict" || refused["impact"] == nil {
		t.Fatal(refused)
	}
	if again := e.call(t, "/api/tenants/"+e.tenant+"/pools/"+p+"/unbind-preview", nil, 200); again["impactDigest"] != unbind["impactDigest"] {
		t.Fatal("a refused update changed the binding")
	}
	tenant := e.tenantSession(t, e.tenant)
	e.web(t, tenant, "GET", path+"/delete-preview", 403)
	for _, body := range []map[string]any{{"name": "preview"}, {"name": "preview", "expectedVersion": 1}, {"name": "preview", "expectedDigest": preview["impactDigest"]}} {
		controlRequest(t, e.gatewayFixture, "admin-session", "PATCH", path, body, 400)
	}
	controlRequest(t, e.gatewayFixture, "admin-session", "PATCH", path, map[string]any{"name": "preview", "expectedDigest": preview["impactDigest"], "expectedVersion": num(preview["version"]) + 1}, 409)
	for _, query := range []string{"", "?expectedDigest=stale"} {
		out := controlRequest(t, e.gatewayFixture, "admin-session", "DELETE", path+query, nil, 409)
		if out["code"] != "pool_impact_confirm_required" || out["impact"] == nil {
			t.Fatal(out)
		}
	}
	out := controlRequest(t, e.gatewayFixture, "admin-session", "DELETE", path+"?expectedDigest="+preview["impactDigest"].(string), nil, 200)
	if out["ok"] != true || out["impact"] == nil {
		t.Fatal(out)
	}
	e.call(t, path+"/delete-preview", nil, 404)
}

func TestTenantUnbindWithReviewedImpact(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	p, err := e.store.CreatePool("unbind", "", []string{addShareAccount(t, e.store, "unbind")}, "platform_key")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.store.UpdateTenant(e.tenant, store.TenantInput{Name: "UsageT1", MaxDevices: 5, Pools: []store.TenantPoolInput{{PoolID: p}}}, "platform_key"); err != nil {
		t.Fatal(err)
	}
	preview := "/api/tenants/" + e.tenant + "/pools/" + p + "/unbind-preview"
	digest := e.call(t, preview, nil, 200)["impactDigest"]
	controlRequest(t, e.gatewayFixture, "admin-session", "PATCH", "/api/tenants/"+e.tenant, map[string]any{"name": "UsageT1", "maxDevices": 5, "pools": []any{}}, 409)
	edit := map[string]any{"name": "UsageT1", "maxDevices": 5, "pools": []any{}, "unbindDigests": map[string]any{p: digest}}
	controlRequest(t, e.gatewayFixture, "admin-session", "PATCH", "/api/tenants/"+e.tenant, edit, 200)
	e.call(t, preview, nil, 404)
}

func TestEnforcedPoolCannotBeDeleted(t *testing.T) {
	e, p, _ := budgetManaged(t, 900, 1)
	path := "/api/pools/" + p
	preview := e.call(t, path+"/delete-preview", nil, 200)
	out := controlRequest(t, e.gatewayFixture, "admin-session", "DELETE", path+"?expectedDigest="+preview["impactDigest"].(string), nil, 409)
	if out["code"] != "pool_enforced" || out["impact"] == nil {
		t.Fatal(out)
	}
	e.call(t, path+"/delete-preview", nil, 200)
}

func TestPortalCheckIsolationAndDBErrors(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	addShareAccount(t, e.store, "outside-scope")
	session := e.tenantSession(t, e.tenant)
	const path = "/api/portal/check-usage"
	force := map[string]any{"force": true}
	budgetPOST(t, e, "admin-session", path, force, 400)
	budgetPOST(t, e, session, path+"?tenantId=other", force, 403)
	for token, q := range map[string]string{"admin-session": "?tenantId=" + e.tenant, session: ""} {
		out := budgetPOST(t, e, token, path+q, force, 200)
		if out["ok"] != true || out["scope"] != "tenant" || out["checked"] != float64(0) || out["failed"] != float64(0) || out["skipped"] != float64(0) {
			t.Fatal(out)
		}
	}
	e.web(t, session, "GET", "/api/swap-requests?tenantId=other", 403)
	e.web(t, session, "GET", "/api/audit-logs", 403)
	e.web(t, session, "GET", "/api/swap-requests?limit=1&offset=100", 200)
	e.web(t, "admin-session", "GET", "/api/audit-logs?limit=-1", 400)
	db := rawDB(t, e.dbPath)
	if _, err := db.Exec("ALTER TABLE accounts RENAME TO unavailable_accounts"); err != nil {
		t.Fatal(err)
	}
	out := e.call(t, "/api/accounts/check-usage", force, 503)
	if out["ok"] != false || out["candidateError"] == "" || strings.Contains(out["error"].(string), "accounts") {
		t.Fatal(out)
	}
	if _, err := db.Exec("ALTER TABLE sessions RENAME TO unavailable_sessions"); err != nil {
		t.Fatal(err)
	}
	e.web(t, session, "GET", "/api/auth/me", 503)
	if _, err := db.Exec("ALTER TABLE unavailable_sessions RENAME TO sessions"); err != nil {
		t.Fatal(err)
	}
	e.web(t, session, "GET", "/api/auth/me", 200)
}

func TestHealthAndEnrollmentBoundaries(t *testing.T) {
	f := newGatewayFixture(t, nil)
	if out := f.call(t, "/api/auth/me", nil, 200); out["actor"] != "platform_key" || out["selfTenantId"] != "" {
		t.Fatal(out)
	}
	for _, ep := range []string{"", "https://localhost:8788", "https://0.0.0.0:8788", "https://[::1]:8788", "https://127.0.0.1:8788"} {
		f.agentEndpoint = ep
		out := f.call(t, "/api/codes", map[string]string{"tenantId": f.device.TenantID}, 200)
		if out["agentCommand"] != "" || out["agentCommandReason"] == "" {
			t.Fatal("unexpected command for", ep)
		}
	}
	if out := f.call(t, "/healthz", nil, 200); out["ok"] != true || out["usageHealthy"] != false || out["usageError"] == "" {
		t.Fatal(out)
	}
	res, err := f.agent.Client().Post(f.agent.URL+"/agent/v1/reports", "application/json", strings.NewReader("{}"))
	if res != nil {
		res.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("dedicated mTLS did not reject missing certificate: %v", err)
	}
}

func TestRevokedUsageDevice(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	if code, _, _ := agentDo(t, e, e.client, "POST", "/agent/v1/usage/status", []byte(`{"state":"active"}`), nil); code != 200 {
		t.Fatal(code)
	}
	if _, err := e.store.RevokeDevice(e.device.ID, "", "test", "platform_key"); err != nil {
		t.Fatal(err)
	}
	rows := rowsOf(t, e.call(t, "/api/usage/devices", nil, 200), "devices")
	if len(rows) != 1 || rows[0]["collectionState"] != "revoked" || rows[0]["statusReportedAt"] == "" {
		t.Fatal(rows)
	}
}

func TestAPIErrorsAreJSON(t *testing.T) {
	f := newGatewayFixture(t, nil)
	controlRequest(t, f, "", "GET", "/api/unknown", nil, 404)
	controlRequest(t, f, "", "POST", "/api/auth/login", map[string]string{"username": strings.Repeat("x", 9000)}, 413)
	w := httptest.NewRecorder()
	f.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/auth/login", nil))
	if w.Code != 405 || w.Header().Get("Allow") != "POST" || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("method mismatch: %d %v", w.Code, w.Header())
	}
}

func TestWebBudgetVisibilityAndBaseline(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	account := addShareAccount(t, e.store, "budget-visible")
	in := store.BudgetInput{TenantID: e.tenant, Scope: "account", TargetID: account, State: "enforce", BudgetPolicy: store.BudgetPolicy{Mode: "plan", Period: "week", Plan: "plus", BasisPoints: 5000}}
	const path = "/api/admin/budgets"
	if out := budgetPOST(t, e, "admin-session", path, in, 409); out["code"] != "missing_baseline" {
		t.Fatal(out)
	}
	in.State = "observe"
	budgetPOST(t, e, "admin-session", path, in, 200)
	tenant := e.tenantSession(t, e.tenant)
	if b := rowsOf(t, e.web(t, tenant, "GET", "/api/budgets", 200), "budgets")[0]; b["visibleAccountId"] != nil || b["targetId"] != "" || b["unknownReason"] != "missing_baseline" {
		t.Fatal(b)
	}
	p, err := e.store.CreatePool("visible", "", []string{account}, "platform_key")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.store.UpdateTenant(e.tenant, store.TenantInput{Name: "UsageT1", MaxDevices: 5, MaxSharedGrants: 5, Pools: []store.TenantPoolInput{{PoolID: p}}}, "platform_key"); err != nil {
		t.Fatal(err)
	}
	for token, q := range map[string]string{"admin-session": "?view=customer&tenantId=" + e.tenant, tenant: ""} {
		b := rowsOf(t, e.web(t, token, "GET", "/api/budgets"+q, 200), "budgets")[0]
		if b["visibleAccountId"] != account || b["targetId"] != "" || b["exhaustionSeq"] == nil || num(b["startMs"]) == 0 {
			t.Fatal(b)
		}
	}
	device := map[string]any{}
	if err = e.addAgentBudgets(device, e.device); err != nil {
		t.Fatal(err)
	}
	if data := string(mustJSON(t, device)); strings.Contains(data, account) || strings.Contains(data, "visibleAccountId") {
		t.Fatal("device disclosed account reference")
	}
}

func TestCustomerHistoryPagination(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	for range 3 {
		if _, err := e.store.CreateSwapRequest(store.SwapRequest{TenantID: e.tenant, TriggerSource: store.SwapSourcePortal, Status: store.SwapRejected, ReviewedBy: "admin:reviewer", ProbeDetail: "internal-only"}); err != nil {
			t.Fatal(err)
		}
	}
	session := e.tenantSession(t, e.tenant)
	e.web(t, session, "GET", "/api/token-events", 403)
	e.web(t, session, "GET", "/api/swap-requests?tenantId=other", 403)
	page := e.web(t, "admin-session", "GET", "/api/swap-requests?tenantId="+e.tenant, 200)
	row := rowsOf(t, page, "items")[0]
	if row["reviewedBy"] != "admin:reviewer" || row["probeDetail"] != "internal-only" {
		t.Fatal(row)
	}
	result := e.web(t, session, "GET", "/api/swap-requests?status=rejected&limit=1&offset=1", 200)
	if num(result["total"]) != 3 || len(rowsOf(t, result, "items")) != 1 || strings.Contains(string(mustJSON(t, result)), "internal-only") || strings.Contains(string(mustJSON(t, result)), "admin:reviewer") {
		t.Fatal(result)
	}
	result = e.web(t, session, "GET", "/api/swap-requests?status=rejected&offset=3", 200)
	if num(result["total"]) != 3 || len(rowsOf(t, result, "items")) != 0 {
		t.Fatal(result)
	}
}
