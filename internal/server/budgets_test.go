package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func budgetPOST(t *testing.T, e *usageEnv, session, path string, in any, want int) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(mustJSON(t, in)))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	w := httptest.NewRecorder()
	e.Handler().ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("POST %s got %d want %d, %s", path, w.Code, want, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func budgetAccount(t *testing.T, e *usageEnv, label, plan string) string {
	t.Helper()
	id, _, _, err := e.store.UpsertAccount(store.AccountUpsertInput{Label: label, Email: label + "@example.com", ChatGPTAccountID: "cg-" + label, ChatGPTUserID: "cg-user-" + label, PlanType: plan,
		DispatchMode: store.GrantShare, MaxShared: 8, ATExpiresAt: time.Now().Add(3 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: "fake-access", RefreshToken: "fake-refresh-" + label, ChatGPTAccountID: "cg-" + label}, Actor: "platform"})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.store.SaveAccountQuota(id, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 2}); err != nil {
		t.Fatal(err)
	}
	return id
}

func budgetManaged(t *testing.T, limit int64, n int) (*usageEnv, string, []string) {
	t.Helper()
	e := newUsageEnv(t, usageEnvOpts{})
	ids := []string{budgetAccount(t, e, "internal-X", "plus")}
	if n > 1 {
		ids = append(ids, budgetAccount(t, e, "internal-Y", "pro"))
	}
	p, err := e.store.CreatePool("研发池", "", ids, "platform")
	if err != nil {
		t.Fatal(err)
	}
	other := budgetAccount(t, e, "other-pool", "plus")
	q, err := e.store.CreatePool("other", "", []string{other}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.store.UpdateTenant(e.tenant, store.TenantInput{Name: "UsageT1", MaxDevices: 5, MaxSharedGrants: 8, Pools: []store.TenantPoolInput{{PoolID: p}, {PoolID: q}}, Mode: &store.TenantModeConfig{AccessMode: store.AccessPoolManaged, SwapDailyLimit: 1}}, "platform"); err != nil {
		t.Fatal(err)
	}
	if err = e.store.SetTenantCurrentAccount(e.tenant, "", ids[0], "platform"); err != nil {
		t.Fatal(err)
	}
	in := store.BudgetInput{TenantID: e.tenant, Scope: "pool", TargetID: p, State: "enforce", BudgetPolicy: store.BudgetPolicy{Mode: "tokens", Period: "week", Tokens: limit}, Preview: true}
	const path = "/api/admin/budgets"
	budgetPOST(t, e, "admin-session", path, in, 200)
	if rules, err := e.store.Budgets(e.tenant); err != nil || len(rules) != 0 {
		t.Fatalf("preview persisted %+v %v", rules, err)
	}
	in.Preview = false
	budgetPOST(t, e, "admin-session", path, in, 200)
	budgetPOST(t, e, "admin-session", path, in, 409)
	if err = e.store.CheckBudget(e.tenant, other, store.GrantShare); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("cross pool: %v", err)
	}
	if err = e.store.UpdatePool(q, "other", "", []string{other, ids[0]}, "platform"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("overlap allowed: %v", err)
	}
	return e, p, ids
}

func liveBudgetShare(t *testing.T, e *usageEnv, d usageDevice, account string) (store.Grant, chan hub.ServerMessage) {
	t.Helper()
	id := d.dev.ID
	if err := e.store.BudgetCapability(id, true); err != nil {
		t.Fatal(err)
	}
	g, a, err := e.store.CreateShareGrantTerm(account, id, "", store.GrantTerm{FollowPoolExpiry: true}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	q := make(chan hub.ServerMessage, 32)
	conn := e.hub.Register(id, q, nil, nil)
	e.hub.EnableChanges(id, conn)
	if !e.hub.Activate(id, conn, hub.ServerMessage{Type: "activated", DeviceSeq: g.DeviceSeq, GrantID: g.ID}) {
		t.Fatal("activate")
	}
	<-q
	if err = e.store.PreparePush(id, g.ID, g.DeviceSeq, a.Generation); err != nil {
		t.Fatal(err)
	}
	return g, q
}

func TestBudgetMixedPoolSwapLateEventsAndStop(t *testing.T) {
	e, _, ids := budgetManaged(t, 300, 2)
	d1, d2 := e.primary(), e.addDevice(t, e.tenant, "second")
	g1, q1 := liveBudgetShare(t, e, d1, ids[0])
	g2, q2 := liveBudgetShare(t, e, d2, ids[0])
	cfg := usageConfig(t, e, d1)
	key := dedupKey(t, cfg)
	ts := time.Now().UnixMilli()
	ev := usageEvent(t, key, "response-1", g1.ID, ts)
	batch := usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{ev}}
	postBatch(t, e, d1, batch, 200)
	postBatch(t, e, d1, batch, 200)
	if _, err := e.store.ApplyAccountHealth(store.HealthUpdate{AccountID: ids[0], Status: store.HealthRateLimited, Code: "usage_limit_reached", ResetAt: time.Now().Unix() + 1800}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcileBudgets(t.Context()); err != nil {
		t.Fatal(err)
	}
	rules, err := e.store.Budgets(e.tenant)
	if err != nil || len(rules) != 1 || rules[0].Remaining != 150 {
		t.Fatalf("after swap: %+v %v", rules, err)
	}
	ta, _ := e.store.GetTenantAccess(e.tenant)
	if ta.CurrentAccountID != ids[1] {
		t.Fatalf("wrong target %s", ta.CurrentAccountID)
	}
	for i, d := range []usageDevice{d1, d2} {
		q := []chan hub.ServerMessage{q1, q2}[i]
		select {
		case m := <-q:
			if m.Type != "grant_changed" || m.AccountID != ids[1] {
				t.Fatalf("device %d, replacement %+v", i, m)
			}
			if err := e.store.RecordGrantPush(m.GrantID); err != nil {
				t.Fatal(err)
			}
			if !e.hub.Activate(d.dev.ID, e.hub.Current(d.dev.ID).ID, hub.ServerMessage{Type: "activated", DeviceSeq: m.DeviceSeq, GrantID: m.GrantID}) {
				t.Fatal("reactivate")
			}
		default:
			t.Fatalf("missing replacement for device %d", i)
		}
	}
	// The second device's event predates the swap but arrives on the new account.
	late := usageEvent(t, key, "response-2", g2.ID, ts)
	postBatch(t, e, d2, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{late}}, 200)
	if _, err = e.store.ApplyAccountHealth(store.HealthUpdate{AccountID: ids[1], Status: store.HealthBanned, Code: "banned"}); err != nil {
		t.Fatal(err)
	}
	if err = e.reconcileBudgets(t.Context()); err != nil {
		t.Fatal(err)
	}
	rules, _ = e.store.Budgets(e.tenant)
	if rules[0].Status != "exhausted" || rules[0].Used != 300 {
		t.Fatalf("late charge %+v", rules)
	}
	for _, d := range []usageDevice{d1, d2} {
		g, err := e.store.GetActiveGrantForDevice(d.dev.ID)
		if err != nil || g != nil {
			t.Fatalf("still active %v %v", g, err)
		}
		tasks, err := e.store.BudgetCleanups(d.dev.ID)
		if err != nil || len(tasks) != 1 {
			t.Fatalf("cleanups %+v %v", tasks, err)
		}
		c := tasks[0]
		if _, err = e.store.BudgetConfirmation(d.dev.ID, c.GrantID, c.DeviceSeq-1, true); err == nil {
			t.Fatal("stale confirmation accepted")
		}
		ack := mustJSON(t, map[string]any{"id": c.ID, "grantId": c.GrantID, "deviceSeq": c.DeviceSeq, "status": "clean"})
		for range 2 {
			code, _, body := agentDo(t, e, d.client, "POST", "/agent/v1/budget-cleanup", ack, nil)
			if code != 200 {
				t.Fatalf("ack %d %s", code, body)
			}
		}
		if tasks, _ = e.store.BudgetCleanups(d.dev.ID); len(tasks) != 0 {
			t.Fatal("pending after ack")
		}
	}
	if err = e.store.CheckBudget(e.tenant, ids[1], store.GrantShare); !errors.Is(err, store.ErrPoolBudget) {
		t.Fatal("quota bypass", err)
	}
	if wait, _ := e.store.BudgetWaiting(e.tenant); wait {
		t.Fatal("personal exhaustion entered a waiting loop")
	}
}

func TestBudgetWaitRestoreAndScope(t *testing.T) {
	e, p, ids := budgetManaged(t, 1000, 1)
	d := e.primary()
	g, q := liveBudgetShare(t, e, d, ids[0])
	if _, err := e.store.ApplyAccountHealth(store.HealthUpdate{AccountID: ids[0], Status: store.HealthBanned, Code: "banned"}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcileBudgets(t.Context()); err != nil {
		t.Fatal(err)
	}
	list, err := e.visibleBudgets(e.tenant, false)
	if err != nil || len(list) != 1 || list[0].Status != "waiting" || list[0].Remaining != 1000 {
		t.Fatalf("wait %+v %v", list, err)
	}
	var wipe hub.ServerMessage
	for len(q) > 0 {
		if m := <-q; m.Type == "wipe" {
			wipe = m
		}
	}
	if wipe.Reason != "budget_wait" || wipe.GrantID != g.ID || wipe.ReqID != list[0].ID {
		t.Fatalf("missing wait instruction %+v", wipe)
	}
	standby := budgetAccount(t, e, "new-plus", "plus")
	if err = e.store.UpdatePool(p, "研发池", "", append(ids, standby), "platform"); err != nil {
		t.Fatal(err)
	}
	if err = e.reconcileBudgets(t.Context()); err != nil {
		t.Fatal(err)
	}
	ta, _ := e.store.GetTenantAccess(e.tenant)
	if ta.CurrentAccountID != standby {
		t.Fatalf("no refill recovery %+v", ta)
	}
	if !e.store.CanResumeBudget(e.tenant, d.dev.ID, list[0].ID) || e.store.CanResumeBudget("other", d.dev.ID, list[0].ID) || e.store.CanResumeBudget(e.tenant, "other", list[0].ID) {
		t.Fatal("unsafe resume scope")
	}
	if out := startBudgetV2(t, e, list[0].ID); out["accountId"] != standby {
		t.Fatal("wrong resumed account")
	}
	if e.store.CanResumeBudget(e.tenant, d.dev.ID, list[0].ID) {
		t.Fatal("resume authorization was reusable")
	}
	sess := e.tenantSession(t, e.tenant)
	data := e.web(t, sess, "GET", "/api/budgets", 200)
	if b := string(mustJSON(t, data)); strings.Contains(b, ids[0]) || strings.Contains(b, p) || strings.Contains(b, "internal-X") {
		t.Fatal("private data leaked")
	}
	e.web(t, sess, "GET", "/api/budgets?tenantId=other", 403)
	budgetPOST(t, e, sess, "/api/admin/budgets", map[string]any{}, 403)
	budgetPOST(t, e, sess, "/api/admin/budgets/calibrate", map[string]any{}, 403)
	body := map[string]any{"accountIds": []string{standby}}
	result := budgetPOST(t, e, "admin-session", "/api/admin/budgets/calibrate", body, 200)
	if result["calibration"].(map[string]any)["ready"] != false {
		t.Fatal("empty account ready")
	}
	body["publish"] = true
	budgetPOST(t, e, "admin-session", "/api/admin/budgets/calibrate", body, 409)
}

func startBudgetV2(t *testing.T, e *usageEnv, resume string) map[string]any {
	t.Helper()
	c := dialV2(t, e.gatewayFixture)
	return activateBudgetV2(t, c, resume)
}
func activateBudgetV2(t *testing.T, c *lifecycleClient, resume string) map[string]any {
	t.Helper()
	m := hub.AgentMessage{Type: "verify", Intent: "interactive", BudgetCapable: true, AcceptChanges: true, BudgetResumeID: resume}
	r := c.request(m, "verify_result")
	if r["decision"] == "none" {
		m.Type = "allocate"
		r = c.request(m, "verify_result")
	}
	if r["decision"] != "active" {
		t.Fatalf("could not activate: %v", r)
	}
	c.request(activation(r), "activated")
	if push := c.read("token_push"); push["grantId"] != r["grantId"] {
		t.Fatal("unexpected grant")
	}
	return r
}
func TestBudgetV2UsageWakeupAndStop(t *testing.T) {
	e, _, _ := budgetManaged(t, 150, 1)
	d := e.primary()
	cfg := usageConfig(t, e, d)
	c := dialV2(t, e.gatewayFixture)
	r := activateBudgetV2(t, c, "")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.RunBudgets(ctx) }()
	defer func() { cancel(); <-done }()
	ev := usageEvent(t, dedupKey(t, cfg), "ws-event", r["grantId"].(string), time.Now().UnixMilli())
	postBatch(t, e, d, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{ev}}, 200)
	m := c.read("wipe")
	if m["grantId"] != r["grantId"] || m["reason"] != "budget_exhausted" {
		t.Fatal("expected budget wipe", m)
	}
	if _, err := e.coord.RequestSwap(t.Context(), e.tenant, d.dev.ID, "web", ""); !errors.Is(err, store.ErrPoolBudget) {
		t.Fatal("manual swap did not stop before probing", err)
	}
	code, _, data := agentDo(t, e, d.client, "GET", "/agent/v1/state", nil, nil)
	var state struct {
		Budgets []store.Budget        `json:"budgets"`
		Cleanup []store.BudgetCleanup `json:"budgetCleanup"`
	}
	if code != 200 || json.Unmarshal(data, &state) != nil || len(state.Budgets) != 1 || state.Budgets[0].Status != "exhausted" || len(state.Cleanup) != 1 {
		t.Fatalf("state %d %+v", code, state)
	}
}

func TestBudgetCancelResume(t *testing.T) {
	for _, reason := range []string{"stop", "exhausted_then_topped_up", "conflict", "new_period"} {
		t.Run(reason, func(t *testing.T) {
			e, p, ids := budgetManaged(t, 150, 1)
			d := e.primary()
			cfg := usageConfig(t, e, d)
			g, _ := liveBudgetShare(t, e, d, ids[0])
			ev := usageEvent(t, dedupKey(t, cfg), "late-event", g.ID, time.Now().UnixMilli())
			// Coverage is [from_ms, to_ms). SQLite truncates the closing
			// instant to milliseconds. Keep this pre-stop event inside the
			// interval even if revocation finishes in the same millisecond.
			if reason == "exhausted_then_topped_up" {
				time.Sleep(time.Until(time.UnixMilli(ev.LoggedMs + 2)))
			}
			if _, err := e.store.ApplyAccountHealth(store.HealthUpdate{AccountID: ids[0], Status: store.HealthBanned, Code: "banned"}); err != nil {
				t.Fatal(err)
			}
			if err := e.reconcileBudgets(t.Context()); err != nil {
				t.Fatal(err)
			}
			list, err := e.store.Budgets(e.tenant)
			if err != nil || len(list) != 1 {
				t.Fatal(err)
			}
			if out, err := e.coord.RequestSwap(t.Context(), e.tenant, d.dev.ID, "web", ""); err != nil || out.Status != "waiting" {
				t.Fatal(out, err)
			}
			switch reason {
			case "stop":
				if err := e.store.StopDispatch(d.dev.ID); err != nil {
					t.Fatal(err)
				}
			case "conflict":
				tasks, err := e.store.BudgetCleanups(d.dev.ID)
				if err != nil || len(tasks) != 1 {
					t.Fatal(err)
				}
				if err := e.store.AckBudgetCleanup(d.dev.ID, tasks[0], "conflict"); err != nil {
					t.Fatal(err)
				}
			case "exhausted_then_topped_up":
				postBatch(t, e, d, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{ev}}, 200)
				if err := e.reconcileBudgets(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !errors.Is(e.store.CheckBudget(e.tenant, ids[0], store.GrantShare), store.ErrPoolBudget) {
					t.Fatal("late charge missing")
				}
				in := list[0].BudgetInput
				in.Tokens = 300
				budgetPOST(t, e, "admin-session", "/api/admin/budgets", in, 200)
			}
			if reason == "new_period" {
				// The week ends while the computer waits. Its user agreed to go on in
				// the old one only.
				ids = append(ids, budgetAccount(t, e, "in-time", "plus"))
				if err := errors.Join(e.store.UpdatePool(p, "研发池", "", ids, "platform"), e.reconcileBudgets(t.Context())); err != nil {
					t.Fatal(err)
				}
				if !e.store.CanResumeBudget(e.tenant, d.dev.ID, list[0].ID) {
					t.Fatal("nothing to cancel")
				}
				next := time.Unix(list[0].ResetAt, 0).Add(time.Second)
				e.store.SetClock(func() time.Time { return next })
				// Even before the server has begun the new period.
				if e.store.CanResumeBudget(e.tenant, d.dev.ID, list[0].ID) {
					t.Fatal("resumed after the end of the period")
				}
				if err := e.reconcileBudgets(t.Context()); err != nil {
					t.Fatal(err)
				}
				if now, err := e.store.Budgets(e.tenant); err != nil || len(now) != 1 || now[0].ResetAt <= list[0].ResetAt {
					t.Fatal("no new period", now, err)
				}
			}
			x := budgetAccount(t, e, "refill", "plus")
			if err = e.store.UpdatePool(p, "研发池", "", append(ids, x), "platform"); err != nil {
				t.Fatal(err)
			}
			if err = e.reconcileBudgets(t.Context()); err != nil {
				t.Fatal(err)
			}
			ta, _ := e.store.GetTenantAccess(e.tenant)
			if ta.CurrentAccountID == "" {
				if err = e.store.SetTenantCurrentAccount(e.tenant, "", x, "platform"); err != nil {
					t.Fatal(err)
				}
			}
			if err = e.store.CheckBudget(e.tenant, x, store.GrantShare); err != nil {
				t.Fatal("rule should allow a fresh login", err)
			}
			if e.store.CanResumeBudget(e.tenant, d.dev.ID, list[0].ID) {
				t.Fatal("cancelled intent came back")
			}
			// Neither does the state offer it, nor the stream accept it.
			var state map[string]any
			if code, _, data := agentDo(t, e, d.client, "GET", "/agent/v1/state", nil, nil); code != 200 || json.Unmarshal(data, &state) != nil || state["budgetResumeId"] != nil {
				t.Fatal("the state still offers to resume", code, state["budgetResumeId"])
			}
		})
	}
}

func TestBudgetV2OnlineSwap(t *testing.T) {
	e, _, ids := budgetManaged(t, 500, 2)
	c := dialV2(t, e.gatewayFixture)
	r := activateBudgetV2(t, c, "")
	if _, err := e.store.ApplyAccountHealth(store.HealthUpdate{AccountID: ids[0], Status: store.HealthRateLimited, Code: "usage_limit_reached", ResetAt: time.Now().Unix() + 900}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcileBudgets(t.Context()); err != nil {
		t.Fatal(err)
	}
	change := c.read("grant_changed")
	if change["previousGrantId"] != r["grantId"] || change["accountId"] != ids[1] {
		t.Fatal("incorrect replacement", change)
	}
	q := hub.AgentMessage{Type: "verify", Intent: "replace", AcceptChanges: true, BudgetCapable: true,
		PreviousGrantID: r["grantId"].(string), GrantID: change["grantId"].(string), AccountID: ids[1], DeviceSeq: int64(change["deviceSeq"].(float64)), Mode: store.GrantShare}
	v := c.request(q, "verify_result")
	if v["decision"] != "active" || v["accountId"] != ids[1] {
		t.Fatal("replacement refused", v)
	}
	c.request(activation(v), "activated")
	if m := c.read("token_push"); m["grantId"] != change["grantId"] || m["accountId"] != ids[1] {
		t.Fatal("wrong login delivered")
	}
}

func TestAdminRetryFailedBudgetStartup(t *testing.T) {
	e, _, ids := budgetManaged(t, 500, 1)
	device := e.primary()
	now := time.Now()
	e.store.SetClock(func() time.Time { return now })
	_, _ = liveBudgetShare(t, e, device, ids[0])
	tenant := e.tenantSession(t, e.tenant)
	const path = "/api/admin/budgets/retry-start"
	body := map[string]any{"deviceId": device.dev.ID, "firstAt": now.Unix()}
	budgetPOST(t, e, tenant, path, body, 403)
	budgetPOST(t, e, "admin-session", path, body, 409)
	now = now.Add(181 * time.Second)
	if err := e.reconcileBudgets(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Even a delayed, otherwise valid report cannot resurrect an already
	// revoked session, suppress its retry, or count toward the next start.
	if err := e.store.BudgetDeviceReport(device.dev.ID, "active"); err != nil {
		t.Fatal(err)
	}
	if failed, err := e.store.FailedBudgetStarts(e.tenant); err != nil || len(failed) != 1 {
		t.Fatal(failed, err)
	}
	now = now.Add(421 * time.Second)
	if _, err := e.syncBudgets(); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.web(t, tenant, "GET", "/api/budgets", 200)["failedStarts"]; ok {
		t.Fatal("leaked device diagnostics")
	}
	failed := e.web(t, "admin-session", "GET", "/api/budgets", 200)["failedStarts"]
	if list, ok := failed.([]any); !ok || len(list) != 1 || list[0].(map[string]any)["deviceId"] != device.dev.ID {
		t.Fatal(failed)
	}
	if err := e.store.BudgetCapability(device.dev.ID, true); err != nil {
		t.Fatal(err)
	}
	g, _, err := e.store.CreateShareGrantTerm(ids[0], device.dev.ID, "", store.GrantTerm{FollowPoolExpiry: true}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordGrantPush(g.ID); !errors.Is(err, store.ErrBudgetDevice) {
		t.Fatal("unapproved retry", err)
	}
	budgetPOST(t, e, "admin-session", path, body, 200)
	budgetPOST(t, e, "admin-session", path, body, 409)
	if err := e.store.RecordGrantPush(g.ID); err != nil {
		t.Fatal(err)
	}
	rules, err := e.store.Budgets(e.tenant)
	if err != nil || len(rules) != 1 || rules[0].Remaining != 500 {
		t.Fatal(rules, err)
	}
}

func TestBudgetRestoredLedgerIsolatedAndReapproved(t *testing.T) {
	for _, restored := range []bool{false, true} {
		e := newUsageEnv(t, usageEnvOpts{})
		id := budgetAccount(t, e, "restored", "plus")
		other := budgetAccount(t, e, "unaffected", "plus")
		in := store.BudgetInput{TenantID: e.tenant, Scope: "account", TargetID: id, State: "enforce", BudgetPolicy: store.BudgetPolicy{Mode: "tokens", Period: "once", Tokens: 500}}
		if _, err := e.store.ChangeBudget(in, "platform"); err != nil {
			t.Fatal(err)
		}
		list, err := e.store.BudgetWindows()
		if err != nil {
			t.Fatal(err)
		}
		gen := e.us.BudgetGeneration()
		if restored {
			gen = "other-ledger"
		}
		if err = e.store.ApplyBudgetTotals(list, []budget.Total{{Used: 350, Revision: 12}}, gen, e.store.Now().Unix(), nil); err != nil {
			t.Fatal(err)
		}
		second := in
		second.TargetID = other
		if _, err = e.store.ChangeBudget(second, "platform"); err != nil {
			t.Fatal(err)
		}
		if _, err = e.syncBudgets(); err != nil {
			t.Fatal(err)
		}
		rules, err := e.store.Budgets(e.tenant)
		if err != nil || len(rules) != 2 {
			t.Fatal(rules, err)
		}
		for _, b := range rules {
			if b.TargetID == id {
				if !b.Frozen || b.Used != 350 || b.Status != "frozen" {
					t.Fatal(b)
				}
				in.Version = b.Version
			} else if b.Status != "ok" || b.CheckedAt == 0 {
				t.Fatal("healthy rule stopped", b)
			}
		}
		budgetPOST(t, e, "admin-session", "/api/admin/budgets", in, 409)
		in.Tokens, in.Reason = 150, "确认原余额"
		budgetPOST(t, e, "admin-session", "/api/admin/budgets", in, 200)
		if err = e.store.CheckBudget(e.tenant, id, store.GrantShare); err != nil {
			t.Fatal(err)
		}
	}
}

// The device must know which part of a deadline a renewal can move.
func TestConfirmationTellsTheUsageDeadline(t *testing.T) {
	for _, limited := range []bool{true, false} {
		t.Run(fmt.Sprintf("limited=%v", limited), func(t *testing.T) {
			var e *usageEnv
			var account string
			if limited {
				var ids []string
				e, _, ids = budgetManaged(t, 1000, 1)
				account = ids[0]
			} else {
				e = newUsageEnv(t, usageEnvOpts{})
				account = budgetAccount(t, e, "unlimited", "plus")
			}
			d := e.primary()
			if err := e.store.BudgetCapability(d.dev.ID, true); err != nil {
				t.Fatal(err)
			}
			g, a, err := e.store.CreateShareGrant(account, d.dev.ID, "", 60, "platform")
			if err != nil {
				t.Fatal(err)
			}
			c := dialV2(t, e.gatewayFixture)
			check := func(m map[string]any) {
				t.Helper()
				by, sent := m["verifyBy"].(string)
				if !sent || m["decision"] != "active" {
					t.Fatalf("%v", m)
				}
				if !limited {
					if by != "" || m["endsAt"] != store.FormatTime(g.EndsAt) {
						t.Fatalf("unlimited grant ends %v, verify by %q", m["endsAt"], by)
					}
					return
				}
				end, err := time.Parse(time.RFC3339, by)
				if err != nil || m["endsAt"] != by || end.Unix() >= g.EndsAt {
					t.Fatalf("ends %v, verify by %q, term %v", m["endsAt"], by, store.FormatTime(g.EndsAt))
				}
			}
			msg := hub.AgentMessage{Type: "verify", Intent: "interactive", GrantID: g.ID, Mode: "share", DeviceSeq: g.DeviceSeq, BudgetCapable: true}
			check(c.request(msg, "verify_result"))
			msg = hub.AgentMessage{Type: "activate", GrantID: g.ID, AccountID: account, Mode: "share", DeviceSeq: g.DeviceSeq, Generation: a.Generation}
			check(c.request(msg, "activated"))
			if !limited {
				return
			}
			// The check right before sending may find an earlier deadline than
			// the decision had, also if the grant itself ends before both.
			now := e.store.Now()
			at := func(d time.Duration) string { return store.FormatTime(now.Add(d).Unix()) }
			due := at(time.Hour)
			e.hub.SendTo(d.dev.ID, e.hub.Current(d.dev.ID).ID, hub.ServerMessage{Type: "heartbeat_ack", ReqID: "r", Decision: "active",
				GrantID: g.ID, AccountID: account, Mode: "share", DeviceSeq: g.DeviceSeq, ServerTime: at(0), EndsAt: at(time.Second), VerifyBy: &due})
			m := map[string]any{}
			for m["type"] != "heartbeat_ack" { // the login itself may come first
				m = nil
				if err := wsjson.Read(c.ctx, c.conn, &m); err != nil {
					t.Fatal(err)
				}
			}
			by, err := time.Parse(time.RFC3339, m["verifyBy"].(string))
			if err != nil || !by.Before(now.Add(10*time.Minute)) || m["endsAt"] != at(time.Second) {
				t.Fatalf("ends %v, verify by %v", m["endsAt"], m["verifyBy"])
			}
		})
	}
}

func TestReviewDetailsAreAdminOnly(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	id := budgetAccount(t, e, "reference", "plus")
	session := e.tenantSession(t, e.tenant)
	const path = "/api/admin/budgets/calibrate"
	args := map[string]any{"accountIds": []string{id}}
	budgetPOST(t, e, session, path, args, 403)
	res := budgetPOST(t, e, "admin-session", path, args, 200)
	parts := rowsOf(t, res, "contributions")
	if len(parts) != 1 || parts[0]["accountId"] != id || num(parts[0]["samples"]) != 0 || parts[0]["reason"] == "" {
		t.Fatal(parts)
	}
	cal := budget.Calibration{Version: "fixture", Ready: true, Capacity: 100000, Weights: []budget.Weight{{Model: "other", ServiceTier: "standard", Input: 1}}}
	if err := e.store.PublishBudget(cal, []string{id}, "platform"); err != nil {
		t.Fatal(err)
	}
	pool, err := e.store.CreatePool("review", "", []string{id}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.UpdateTenant(e.tenant, store.TenantInput{Name: "UsageT1", MaxDevices: 5, Pools: []store.TenantPoolInput{{PoolID: pool}}}, "platform"); err != nil {
		t.Fatal(err)
	}
	in := store.BudgetInput{TenantID: e.tenant, Scope: "pool", TargetID: pool, State: "enforce", BudgetPolicy: store.BudgetPolicy{Mode: "plan", Period: "week", Plan: "plus", BasisPoints: 2500}}
	budgetPOST(t, e, "admin-session", "/api/admin/budgets", in, 200)
	d := e.primary()
	cfg := usageConfig(t, e, d)
	g, _ := liveBudgetShare(t, e, d, id)
	ev := usageEvent(t, dedupKey(t, cfg), "unpriced", g.ID, time.Now().UnixMilli())
	ev.ServiceTier = "priority"
	postBatch(t, e, d, usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{ev}}, 200)
	if err := e.reconcileBudgets(t.Context()); err != nil {
		t.Fatal(err)
	}
	rules, err := e.store.Budgets(e.tenant)
	if err != nil || len(rules) != 1 {
		t.Fatal(rules, err)
	}
	url := "/api/budgets?tenantId=" + e.tenant + "&reviewId=" + rules[0].ID
	rows := rowsOf(t, e.web(t, "admin-session", "GET", url, 200), "budgets")
	items := rowsOf(t, rows[0], "unmetered")
	if len(items) != 1 || items[0]["model"] != "gpt-5" || items[0]["serviceTier"] != "priority" || num(items[0]["tokens"]) != 150 {
		t.Fatal(items)
	}
	for _, who := range []string{session, "admin-session"} {
		view := url
		if who == "admin-session" {
			view += "&view=customer"
		}
		out := string(mustJSON(t, e.web(t, who, "GET", view, 200)))
		if strings.Contains(out, "unmetered") || strings.Contains(out, "contributions") || strings.Contains(out, "gpt-5") {
			t.Fatal(out)
		}
	}
}
