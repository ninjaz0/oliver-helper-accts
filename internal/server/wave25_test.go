package server

import (
	"database/sql"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestGrantDeliveryStatusAndExpectedStatusGuard(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	accID := addShareAccount(t, e.store, "wave25-share")
	poolID, err := e.store.CreatePool("P25", "", []string{accID}, "platform_key")
	if err != nil {
		t.Fatalf("CreatePool: %v", err)
	}
	if err := e.store.UpdateTenant(e.tenant, store.TenantInput{
		Name: "UsageT1", MaxDevices: 5, MaxSharedGrants: 5, PoolIDs: []string{poolID},
	}, "platform_key"); err != nil {
		t.Fatalf("UpdateTenant: %v", err)
	}

	created := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/grants", map[string]any{
		"accountId": accID, "deviceId": e.device.ID, "kind": "share", "minutes": 60,
	}, http.StatusOK)
	grantID, _ := created["id"].(string)
	if grantID == "" || created["deliveryState"] != "offline" || created["pushed"] != false {
		t.Fatalf("unexpected grant delivery: %+v", created)
	}

	// Release with mismatched expectedStatus returns 409 grant_status_changed.
	conflictResp := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/grants/"+grantID+"/release", map[string]any{
		"expectedStatus": "standby",
	}, http.StatusConflict)
	if conflictResp["code"] != "grant_status_changed" {
		t.Fatalf("expected code=grant_status_changed, got %+v", conflictResp)
	}

	// Release with matching expectedStatus succeeds and reports deliveryState=offline, delivered=false.
	relResp := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/grants/"+grantID+"/release", map[string]any{
		"expectedStatus": "active",
	}, http.StatusOK)
	if relResp["delivered"] != false || relResp["deliveryState"] != "offline" {
		t.Fatalf("unexpected release delivery: %+v", relResp)
	}

	// Budget eligibility endpoint returns evaluated map for visible accounts.
	eligResp := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodGet, "/api/budgets/eligibility?tenantId="+e.tenant, nil, http.StatusOK)
	eligMap, _ := eligResp["eligibility"].(map[string]any)
	entry, _ := eligMap[accID].(map[string]any)
	if entry == nil || entry["canGrant"] != true {
		t.Fatalf("unexpected eligibility: %+v", eligResp)
	}
}

func TestImportReceiptsHTTPEndpointAndIdempotency(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})

	first := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/accounts/import", map[string]any{
		"clientBatchId": "batch-http-1",
		"label":         "Imp-1",
		"payload":       `{"access_token":"at-x","refresh_token":"rt-x"}`,
	}, http.StatusOK)
	if first["clientBatchId"] != "batch-http-1" || first["ok"] != true {
		t.Fatalf("unexpected first import: %+v", first)
	}
	replayed := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/accounts/import", map[string]any{
		"clientBatchId": "batch-http-1",
		"label":         "Imp-1",
		"payload":       `{"access_token":"at-x","refresh_token":"rt-x"}`,
	}, http.StatusOK)
	if replayed["reconciled"] != true {
		t.Fatalf("expected idempotent reconciliation on same clientBatchId, got %+v", replayed)
	}

	receipt := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodGet, "/api/accounts/import-receipts/batch-http-1", nil, http.StatusOK)
	items, _ := receipt["items"].([]any)
	if receipt["clientBatchId"] != "batch-http-1" || len(items) != 1 {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	item0, _ := items[0].(map[string]any)
	if item0["status"] != store.ImportReceiptCommitted || item0["accountId"] == "" {
		t.Fatalf("unexpected receipt item: %+v", item0)
	}
}

// Only a malformed callback leaves the link usable. The console relies on the
// code to decide whether the same form may be submitted again.
func TestPKCECompleteReportsWhetherTheLinkSurvives(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	call := func(path string, body any, want int) map[string]any {
		return controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/accounts/login/pkce/"+path, body, want)
	}
	start := call("start", map[string]any{"dispatchMode": "share"}, http.StatusOK)
	complete := func(callback, code string) {
		t.Helper()
		got := call("complete", map[string]any{"flowId": start["flowId"], "callbackUrl": callback}, http.StatusBadRequest)
		if got["code"] != code || got["error"] == "" {
			t.Fatalf("%s: got %v, want %s", callback, got, code)
		}
	}
	complete("https://example.test/", "pkce_callback_invalid")
	complete("http://localhost:1455/auth/callback?code=a&state=other", "pkce_state_mismatch")
	complete("http://localhost:1455/auth/callback?code=a&state=other", "pkce_flow_ended")
}

func TestAccountLabelLimitKeepsExistingLabelsEditable(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	long := strings.Repeat("长", 65)
	call := func(method, path string, body map[string]any, want int) map[string]any {
		return controlRequest(t, e.gatewayFixture, "admin-session", method, path, body, want)
	}
	payload := `{"access_token":"at-label","refresh_token":"rt-label","label":"` + long + `"}`
	call(http.MethodPost, "/api/accounts/import", map[string]any{"label": long, "payload": payload}, http.StatusBadRequest)
	call(http.MethodPost, "/api/accounts/login/pkce/start", map[string]any{"label": long}, http.StatusBadRequest)

	// Accounts saved before the limit keep their label until it is edited.
	id := addShareAccount(t, e.store, long)
	edit := map[string]any{"label": long, "dispatchMode": "lease"}
	call(http.MethodPatch, "/api/accounts/"+id, edit, http.StatusOK)
	edit["label"] = long + "x"
	call(http.MethodPatch, "/api/accounts/"+id, edit, http.StatusBadRequest)
}

func TestExclusiveChallengeSeparatesNetworkFailure(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		drop       bool
	}{{"refused by upstream", "设备码登录", false}, {"connection dropped", "检查服务器网络", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGatewayFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.drop {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(http.StatusForbidden)
				io.WriteString(w, "{}")
			})
			const root = "/api/admin/exclusive"
			id := exclusiveRequest(t, f, "POST", root, "admin-session", map[string]any{"line": fakeProfile, "validDays": 3}, 201)["id"].(string)
			got := exclusiveRequest(t, f, "POST", root+"/"+id+"/authorize", "admin-session", nil, 502)
			if msg, _ := got["error"].(string); !strings.Contains(msg, tc.want) {
				t.Fatalf("got %v, want %q", got, tc.want)
			}
		})
	}
}

func TestCancelUnknownDeviceFlowIsNotConfirmed(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/accounts/login/device/gone/cancel", map[string]any{}, http.StatusNotFound)
}

// The console sends a batch again after a lost reply. The second request must
// return the first result instead of importing the entries twice.
func TestImportRepeatedAfterLostReply(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	body := map[string]any{"clientBatchId": "lost", "payload": `{"Accounts":[{"access_token":"at-1","refresh_token":"rt-1"},{}]}`}
	first := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/accounts/import", body, http.StatusOK)
	if len(rowsOf(t, first, "imported")) != 1 || len(rowsOf(t, first, "failed")) != 1 {
		t.Fatal(first)
	}
	again := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/accounts/import", body, http.StatusOK)
	if again["reconciled"] != true || len(rowsOf(t, again, "items")) != 2 {
		t.Fatal(again)
	}
	var imports int
	snap, err := e.store.BuildSnapshot("platform", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range snap.Accounts {
		if a.Generation > 1 {
			t.Fatal("the repeated request changed the account", a)
		}
		imports++
	}
	if imports != 1 {
		t.Fatal("accounts", imports)
	}
}

// Once a result cannot be saved, a restart can no longer tell which entries
// were started. Nothing more may be imported, and the lost one needs review.
func TestImportStopsWhenAReceiptIsLost(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	db, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER lost BEFORE UPDATE ON import_receipts WHEN NEW.status='committed' AND NEW.item_index=1
		BEGIN SELECT RAISE(ABORT,'disk'); END`); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"clientBatchId": "b", "payload": `[{"access_token":"at-1","refresh_token":"rt-1"},{"access_token":"at-2","refresh_token":"rt-2"},{"access_token":"at-3","refresh_token":"rt-3"}]`}
	got := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodPost, "/api/accounts/import", body, http.StatusOK)
	if len(rowsOf(t, got, "imported")) != 2 || len(rowsOf(t, got, "failed")) != 1 {
		t.Fatal(got)
	}
	receipt := controlRequest(t, e.gatewayFixture, "admin-session", http.MethodGet, "/api/accounts/import-receipts/b", nil, http.StatusOK)
	for i, want := range []string{"committed", "interrupted", "failed"} {
		if status := rowsOf(t, receipt, "items")[i]["status"]; status != want {
			t.Fatalf("item %d: %v, want %s", i, status, want)
		}
	}
	snap, err := e.store.BuildSnapshot("platform", "", "", nil)
	if err != nil || len(snap.Accounts) != 2 {
		t.Fatal("imported after the receipt was lost", len(snap.Accounts), err)
	}
}
