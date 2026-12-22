package server

import (
	"net/http"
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
