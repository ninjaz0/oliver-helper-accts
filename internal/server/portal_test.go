package server

import (
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestPortalRotateRechecksAfterDeviceSwitch(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	ids := []string{budgetAccount(t, e, "first", "plus"), budgetAccount(t, e, "second", "plus"), budgetAccount(t, e, "third", "plus")}
	p, err := e.store.CreatePool("Portal", "", ids, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.store.UpdateTenant(e.tenant, store.TenantInput{Name: "UsageT1", MaxDevices: 5, MaxSharedGrants: 5, Pools: []store.TenantPoolInput{{PoolID: p}}}, "platform"); err != nil {
		t.Fatal(err)
	}
	issue := func(id string) store.Grant {
		g, _, err := e.store.CreateShareGrant(id, e.device.ID, e.tenant, 60, "platform")
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	first, second := issue(ids[0]), issue(ids[1])
	if second.Status != "standby" {
		t.Fatal(second)
	}
	if _, _, err = e.store.SwitchActiveGrant(e.device.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	before, err := e.store.ListOpenGrantsForDevice(e.device.ID)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/grants/" + second.ID + "/rotate"
	body := map[string]any{"expectedStatus": second.Status, "targetAccountId": ids[2]}
	other, err := e.store.CreateTenant(store.TenantInput{Name: "Other", Username: "another", Password: "test-password123", MaxDevices: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if denied := e.asTenant(t, other, http.MethodPost, path, body, 403); denied["currentStatus"] != nil {
		t.Fatal(denied)
	}
	resp := e.asTenant(t, e.tenant, http.MethodPost, path, body, 409)
	if resp["currentStatus"] != "active" || resp["code"] != "grant_status_changed" {
		t.Fatal(resp)
	}
	after, err := e.store.ListOpenGrantsForDevice(e.device.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal(before, after, err)
	}
	body["expectedStatus"] = "active"
	if r := budgetPOST(t, e, "admin-session", path, body, 200); r["status"] != "active" {
		t.Fatal(r)
	}
	if r := budgetPOST(t, e, "admin-session", "/api/grants/"+first.ID+"/rotate", map[string]any{"targetAccountId": ids[1]}, 200); r["status"] != "standby" {
		t.Fatal(r)
	}
}

func TestPortalLoginInstance(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	instance := func(session string) string {
		response := controlRequest(t, e.gatewayFixture, session, http.MethodGet, "/api/state", nil, 200)
		marker, _ := response["loginInstance"].(string)
		if len(marker) != 32 || marker != store.HashSHA256("portal-budget-warnings:v1:" + e.sessionHash(session))[:32] {
			t.Fatal("unexpected login marker")
		}
		return marker
	}
	for _, token := range []string{"old", "new"} {
		if err := e.store.CreateSession(e.sessionHash(token), "tenant", e.tenant, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	old := instance("old")
	if old != instance("old") || old == instance("new") {
		t.Fatal("login marker not scoped to a single session")
	}
	controlRequest(t, e.gatewayFixture, old, http.MethodGet, "/api/state", nil, 401)
}

func TestPortalEligibilityAndBudgetReasons(t *testing.T) {
	e, _, ids := budgetManaged(t, 100, 2)
	check := func(tenant, expected string) {
		t.Helper()
		resp := e.asTenant(t, tenant, http.MethodGet, "/api/budgets/eligibility", nil, 200)
		m, ok := resp["eligibility"].(map[string]any)
		if !ok || expected == "" && len(m) != 0 || expected != "" && (len(m) != 1 || m[expected] == nil) {
			t.Fatal(resp)
		}
	}
	check(e.tenant, ids[0])
	for _, id := range []string{"", ids[1]} {
		in := store.TenantInput{Name: "Visible" + id, Username: "user" + id, Password: "test-password123", MaxDevices: 1}
		if id != "" {
			in.Mode = &store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: id}
		}
		tenant, err := e.store.CreateTenant(in, "platform")
		if err != nil {
			t.Fatal(err)
		}
		check(tenant, id)
		e.asTenant(t, tenant, http.MethodGet, "/api/budgets/eligibility?tenantId="+e.tenant, nil, 403)
	}
	rows, err := e.store.BudgetWindows()
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	b := rows[0]
	for i, reason := range []string{budget.ReasonMissingPrice, budget.ReasonMissingWeight, budget.ReasonIncompleteWindow, budget.ReasonOverflow, budget.ReasonErased, "untrusted text", ""} {
		total := budget.Total{Unknown: reason != "", UnknownReason: reason, Revision: b.Revision + int64(i) + 1}
		if err = e.store.ApplyBudgetTotals(rows, []budget.Total{total}, b.Generation, e.store.Now().Unix(), nil); err != nil {
			t.Fatal(err)
		}
		resp := e.asTenant(t, e.tenant, http.MethodGet, "/api/budgets", nil, 200)
		got := resp["budgets"].([]any)[0].(map[string]any)["unknownReason"]
		if reason == "untrusted text" {
			reason = "unknown"
		}
		if got != reason {
			t.Fatalf("got %v, want %s", got, reason)
		}
	}
}
