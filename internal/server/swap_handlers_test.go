package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func (f *gatewayFixture) asTenant(t *testing.T, tenantID, method, path string, in any, status int) map[string]any {
	t.Helper()
	sess := "tenant-" + tenantID
	if err := f.store.CreateSession(f.sessionHash(sess), "tenant", tenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(in)
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sess})
	w := httptest.NewRecorder()
	f.Handler().ServeHTTP(w, req)
	var out map[string]any
	_ = json.NewDecoder(w.Result().Body).Decode(&out)
	if w.Code != status {
		t.Fatalf("%s %s: want %d got %d (%v)", method, path, status, w.Code, out["error"])
	}
	return out
}

func swapUpstream(usageStatus *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			if code := usageStatus.Load(); code != 200 {
				w.WriteHeader(int(code))
				fmt.Fprint(w, `{"detail":{"code":"deactivated_workspace"}}`)
				return
			}
			fmt.Fprint(w, `{"plan_type":"plus","rate_limit":{"allowed":true,"primary_window":{"used_percent":3}}}`)
		case "/backend-api/codex/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"1\"}\n\n")
		default:
			w.WriteHeader(404)
		}
	}
}

func addShareAccount(t *testing.T, st *store.Store, label string) string {
	t.Helper()
	id, _, _, err := st.UpsertAccount(store.AccountUpsertInput{
		Label: label, ChatGPTAccountID: "cg-" + label, ChatGPTUserID: "u-" + label, PlanType: "plus",
		ATExpiresAt: time.Now().Add(6 * time.Hour).Unix(),
		Bundle:      vault.TokenBundle{AccessToken: makeTestJWT(label+"@x.test", time.Now().Add(6*time.Hour).Unix()), RefreshToken: "rt-" + label, ChatGPTAccountID: "cg-" + label},
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestManagedSwapEndpointsAgentPortalAndAdmin(t *testing.T) {
	var usage atomic.Int32
	usage.Store(200)
	f := newGatewayFixture(t, swapUpstream(&usage))
	a := addShareAccount(t, f.store, "a")
	b := addShareAccount(t, f.store, "b")
	pool := f.call(t, "/api/pools", map[string]any{"name": "managed", "accountIds": []string{a, b}, "showActiveUsers": false}, 200)["id"].(string)
	tenantID := f.device.TenantID
	req := httptest.NewRequest(http.MethodPatch, "/api/tenants/"+tenantID, strings.NewReader(fmt.Sprintf(
		`{"name":"Gateway","status":"active","maxDevices":3,"pools":[{"poolId":%q}],"accessMode":"pool_managed","swapPolicy":"manual"}`, pool)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-session"})
	w := httptest.NewRecorder()
	f.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("tenant update: %d %s", w.Code, w.Body.String())
	}
	if _, err := f.coord.EnsureTenantDeviceAutoGrant(t.Context(), f.device.ID); err != nil {
		t.Fatal(err)
	}

	st := f.call(t, "/agent/v1/state", nil, 200)
	if st["tenantAccessMode"] != "pool_managed" || st["canRequestSwap"] != true || st["pendingSwap"] != false {
		t.Fatalf("agent state swap fields: %v", st)
	}
	if st["grant"] == nil {
		t.Fatal("managed device should hold the current account")
	}

	// Tenants of a managed pool cannot hand out grants themselves.
	f.asTenant(t, tenantID, http.MethodPost, "/api/grants", map[string]any{"accountId": b, "deviceId": f.device.ID, "minutes": 10}, 403)

	// Client request on a healthy account (manual policy) -> pending.
	out := f.call(t, "/agent/v1/swap-request", map[string]any{"reason": "很慢"}, 200)
	if out["status"] != "pending" || out["autoSwapped"] != false || out["probe"] != nil {
		t.Fatalf("client swap request: %v", out)
	}
	if st := f.call(t, "/agent/v1/state", nil, 200); st["pendingSwap"] != true {
		t.Fatalf("pending flag: %v", st)
	}
	// Portal sees the pending request and gets the duplicate on resubmit.
	if dup := f.asTenant(t, tenantID, http.MethodPost, "/api/swap-requests", map[string]any{"reason": "again"}, 200); dup["duplicate"] != true {
		t.Fatalf("portal duplicate: %v", dup)
	}
	snap := f.asTenant(t, tenantID, http.MethodGet, "/api/state", nil, 200)
	if accounts := snap["accounts"].([]any); len(accounts) != 1 {
		t.Fatalf("managed tenant should see one account, got %d", len(accounts))
	} else if acc := accounts[0].(map[string]any); acc["showActiveUsers"] != false || acc["activeUsers"].(float64) != 0 {
		t.Fatalf("hidden active users leaked: %v", acc)
	}
	reqID := out["requestId"].(string)

	// The target list is for administrators and agrees with the approval.
	f.asTenant(t, tenantID, http.MethodGet, "/api/swap-requests/"+reqID+"/targets", nil, 403)
	targets := rowsOf(t, f.call(t, "/api/swap-requests/"+reqID+"/targets", nil, 200), "targets")
	if len(targets) != 1 || targets[0]["eligible"] != true {
		t.Fatalf("targets: %v", targets)
	}

	// Admin approves without a target: picks the other pool account.
	note := strings.Repeat("核", 199) + "验"
	f.call(t, "/api/swap-requests/"+reqID+"/approve", map[string]any{"note": note + "长"}, 400)
	ap := f.call(t, "/api/swap-requests/"+reqID+"/approve", map[string]any{"note": note}, 200)
	ta, _ := f.store.GetTenantAccess(tenantID)
	if ap["status"] != "approved" || ap["newAccountId"] != ta.CurrentAccountID || ap["newAccountId"] != targets[0]["accountId"] {
		t.Fatalf("approve: %v %+v", ap, ta)
	}
	if g, _, _ := f.store.CheckActiveGrantValid(f.device.ID); g == nil || g.AccountID != ta.CurrentAccountID {
		t.Fatalf("device not moved: %+v", g)
	}
	f.call(t, "/api/swap-requests/"+reqID+"/reject", map[string]any{"note": "x"}, 409)

	// Portal request on a banned account -> pending (manual), then rejected.
	usage.Store(402)
	out = f.asTenant(t, tenantID, http.MethodPost, "/api/swap-requests", map[string]any{"reason": "坏了"}, 200)
	if out["status"] != "pending" || out["healthStatus"] != "banned" {
		t.Fatalf("portal swap: %v", out)
	}
	f.call(t, "/api/swap-requests/"+out["requestId"].(string)+"/reject", map[string]any{"note": note + "长"}, 400)
	f.call(t, "/api/swap-requests/"+out["requestId"].(string)+"/reject", map[string]any{"note": note}, 200)
	logs, total, err := f.store.AuditLogsPage(store.HistoryFilter{TenantID: tenantID, TargetType: "swap_request", Query: note})
	if err != nil || total != 2 || logs[0].Detail != note || logs[1].Detail != note {
		t.Fatal(logs, total, err)
	}
	admin := f.call(t, "/api/state", nil, 200)
	if admin["summary"].(map[string]any)["pendingSwapRequests"].(float64) != 0 || len(admin["swapRequests"].([]any)) != 2 {
		t.Fatalf("admin swap list: %v", admin["swapRequests"])
	}

	// Admin deep probe endpoint.
	usage.Store(200)
	res := f.call(t, "/api/accounts/"+a+"/probe", map[string]any{"deep": true}, 200)["result"].(map[string]any)
	if res["status"] != "healthy" || res["level"] != "l3_responses" {
		t.Fatalf("deep probe: %v", res)
	}
}

func TestSingleModeLoginAutoGrantAndPoolFreeUnchanged(t *testing.T) {
	f := newGatewayFixture(t, nil)
	acc := addShareAccount(t, f.store, "single")
	tenantID, err := f.store.CreateTenant(store.TenantInput{Name: "Single", Username: "single-user", Password: "password-12345", MaxDevices: 3,
		Mode: &store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: acc}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CreateTenant(store.TenantInput{Name: "Free", Username: "free-user", Password: "password-12345", MaxDevices: 3}, "platform"); err != nil {
		t.Fatal(err)
	}
	mainTS := httptest.NewServer(f.Handler())
	defer mainTS.Close()
	login := func(user string) string {
		res, err := http.Post(mainTS.URL+"/agent/v1/login", "application/json", strings.NewReader(fmt.Sprintf(`{"username":%q,"password":"password-12345","name":"Mac"}`, user)))
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("login %s: %v %v", user, err, res)
		}
		defer res.Body.Close()
		var out struct {
			DeviceID string `json:"deviceId"`
		}
		_ = json.NewDecoder(res.Body).Decode(&out)
		return out.DeviceID
	}
	dev := login("single-user")
	if g, valid, _ := f.store.CheckActiveGrantValid(dev); g == nil || !valid || g.AccountID != acc || g.Kind != store.GrantShare {
		t.Fatalf("single login should auto grant: %+v", g)
	}
	free := login("free-user")
	if g, _, _ := f.store.CheckActiveGrantValid(free); g != nil {
		t.Fatalf("pool_free must not auto grant: %+v", g)
	}
	snap := f.asTenant(t, tenantID, http.MethodGet, "/api/state", nil, 200)
	tenants := snap["tenants"].([]any)
	if tenants[0].(map[string]any)["accessMode"] != "single" || len(snap["accounts"].([]any)) != 1 {
		t.Fatalf("single tenant snapshot: %v", tenants)
	}
	f.asTenant(t, tenantID, http.MethodPost, "/api/swap-requests", map[string]any{}, 403)
}

func TestReviewRegressionsReleaseGuardsAndExpiredManagedSwapState(t *testing.T) {
	var usage atomic.Int32
	usage.Store(200)
	f := newGatewayFixture(t, swapUpstream(&usage))
	a := addShareAccount(t, f.store, "rg-a")
	b := addShareAccount(t, f.store, "rg-b")
	pool := f.call(t, "/api/pools", map[string]any{"name": "rg-pool", "accountIds": []string{a, b}}, 200)["id"].(string)
	tenantID := f.device.TenantID

	// 1. pool_free tenant must NEVER be allowed to force-revoke a grant.
	patchTenant := func(body string) {
		req := httptest.NewRequest(http.MethodPatch, "/api/tenants/"+tenantID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "admin-session"})
		w := httptest.NewRecorder()
		f.Handler().ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("patch tenant: %d %s", w.Code, w.Body.String())
		}
	}
	patchTenant(fmt.Sprintf(`{"name":"Gateway","status":"active","maxDevices":3,"pools":[{"poolId":%q}],"accessMode":"pool_free"}`, pool))
	gr := f.asTenant(t, tenantID, http.MethodPost, "/api/grants", map[string]any{"accountId": a, "deviceId": f.device.ID, "minutes": 30}, 200)
	gid := gr["id"].(string)
	f.asTenant(t, tenantID, http.MethodPost, "/api/grants/"+gid+"/release", map[string]any{"force": true}, 403)

	// 2. pool_managed tenant cannot release grants manually and cannot switch to a different account.
	patchTenant(fmt.Sprintf(`{"name":"Gateway","status":"active","maxDevices":3,"pools":[{"poolId":%q}],"accessMode":"pool_managed","swapPolicy":"manual"}`, pool))
	if _, err := f.coord.EnsureTenantDeviceAutoGrant(t.Context(), f.device.ID); err != nil {
		t.Fatal(err)
	}
	activeG, _, _ := f.store.CheckActiveGrantValid(f.device.ID)
	f.asTenant(t, tenantID, http.MethodPost, "/api/grants/"+activeG.ID+"/release", map[string]any{"force": false}, 403)
	// Pausing cloud via empty grantId stays allowed for local personal switching.
	f.call(t, "/agent/v1/grants/switch", map[string]any{"grantId": ""}, 200)
	// Re-activating the assigned managed grant stays allowed.
	f.call(t, "/agent/v1/grants/switch", map[string]any{"grantId": activeG.ID}, 200)

	// 3. When the covering pool expires, GET /agent/v1/state reports canRequestSwap: false.
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	patchTenant(fmt.Sprintf(`{"name":"Gateway","status":"active","maxDevices":3,"pools":[{"poolId":%q,"expiresAt":%q}],"accessMode":"pool_managed","swapPolicy":"manual"}`, pool, past))
	st := f.call(t, "/agent/v1/state", nil, 200)
	if st["canRequestSwap"] != false {
		t.Fatalf("expired pool must disable canRequestSwap: %v", st)
	}
}
