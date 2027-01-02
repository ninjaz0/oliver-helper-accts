package server

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

func TestUsageOriginReplay(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	old := e.primary()
	grant := e.shareGrant(t, addShareAccount(t, e.store, "sample"), old.dev.ID)
	cfg := usageConfig(t, e, old)
	if cfg.ServerTimeMs <= 0 || cfg.OriginReceipt == "" {
		t.Fatal("no time or binding")
	}
	event := usageEvent(t, dedupKey(t, cfg), "reply", grant.ID, cfg.ServerTimeMs)
	req := usage.UsageBatchRequest{OriginReceipt: cfg.OriginReceipt, KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{event}}
	if err := e.store.LogoutDevice(old.dev.ID); err != nil {
		t.Fatal(err)
	}
	other, err := e.store.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "second", MaxDevices: 2, MaxSharedGrants: 1, MaxLeases: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	postBatch(t, e, e.addDevice(t, other, "other"), req, http.StatusForbidden)
	current := e.addDevice(t, e.tenant, "next")
	corrupt := req
	corrupt.OriginReceipt += "x"
	postBatch(t, e, current, corrupt, http.StatusForbidden)
	if r := postBatch(t, e, current, req, 200); len(r.Accepted) != 1 {
		t.Fatal(r)
	}
	if r := postBatch(t, e, current, req, 200); len(r.Duplicate) != 1 {
		t.Fatal(r)
	}
	for id, want := range map[string]int{old.dev.ID: 1, current.dev.ID: 0} {
		sum := e.web(t, "admin-session", "GET", "/api/usage/summary?deviceId="+id, 200)
		if got := int(num(totals(t, sum, "formal")["eventCount"])); got != want {
			t.Fatal(got, want)
		}
	}
	late := usageEvent(t, dedupKey(t, cfg), "late", grant.ID, time.Now().Add(time.Hour).UnixMilli())
	good := usageEvent(t, dedupKey(t, cfg), "valid", grant.ID, cfg.ServerTimeMs)
	req.Events = []usage.WireUsageEvent{late, good}
	if r := postBatch(t, e, current, req, 200); len(r.Accepted) != 1 || r.Accepted[0] != good.EID || len(r.Rejected) != 1 || r.Rejected[0].EID != late.EID {
		t.Fatal(r)
	}
}

func TestUsageGapAdmin(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	path := "/api/admin/usage/gaps"
	d := e.primary()
	e.web(t, e.tenantSession(t, e.tenant), "GET", path, 403)
	start := e.us.Now().Add(-time.Hour).UnixMilli()
	for _, n := range []int{1, 2, 2, 1} {
		body := fmt.Sprintf(`{"state":"active","days":[{"start_ms":%d,"matched":1,"matched_tokens":12,"other":%d,"other_tokens":%d}]}`, start, n, 12*n)
		if code, _, _ := agentDo(t, e, d.client, "POST", "/agent/v1/usage/status", []byte(body), nil); code != 200 {
			t.Fatal(code)
		}
	}
	rows := rowsOf(t, e.web(t, "admin-session", "GET", path, 200), "days")
	if len(rows) != 1 || num(rows[0]["other"]) != 2 || num(rows[0]["other_tokens"]) != 24 || num(rows[0]["matched_tokens"]) != 12 {
		t.Fatal(rows)
	}
}
