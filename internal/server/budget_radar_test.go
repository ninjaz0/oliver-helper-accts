package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
)

type publicTransport func(*http.Request) (*http.Response, error)

func (f publicTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRadarRefreshAndPersonalAllowance(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	d := e.primary()
	id := budgetAccount(t, e, "test-plus", "plus")
	pool, err := e.store.CreatePool("radar", "", []string{id}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.store.UpdateTenant(e.tenant, store.TenantInput{Name: "UsageT1", MaxDevices: 5, Pools: []store.TenantPoolInput{{PoolID: pool}}}, "platform"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	hits := 0
	conflict := true
	e.radarClient.Transport = publicTransport(func(r *http.Request) (*http.Response, error) {
		hits++
		if r.Method != "GET" || r.Body != nil || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Fatal("forwarded private data")
		}
		var reply string
		switch r.URL.String() {
		case budget.RadarURL:
			reply = fmt.Sprintf(`{"contract":"deng-quota-estimates/1","reportingSpecVersion":7,"asOf":%q,"dataStatus":"available","accountDeduplicated":true,"enabled":true,"unit":"api_equivalent_micro_usd","method":"confidence_coverage_weighted_median_p10_low_p90_high","groups":[{"vendor":"openai","plan":"prolite","window":{"kind":"sevenDay","minutes":10080},"updatedAt":%q,"sampleBasis":"account_window","dataStatus":"available","sampleCount":39,"capMicroUsd":1053000000,"priceVersion":19,"freshForSeconds":43200}]}`, now, now)
		case budget.PriceURL:
			reply = `{"schema":2,"version":19,"currency":"USD","unit":"perMillionTokens","models":[{"id":"gpt-6.3-astra","provider":"openai","prices":{"input":8,"cachedInput":0.4,"output":40}}]}`
		default:
			t.Fatal("unexpected URL", r.URL)
		}
		if conflict && r.URL.String() == budget.PriceURL {
			reply = strings.Replace(reply, `"version":19`, `"version":20`, 1)
		}
		return &http.Response{Header: http.Header{}, StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	const path = "/api/admin/budgets/refresh-radar"
	session := e.tenantSession(t, e.tenant)
	budgetPOST(t, e, session, path, map[string]any{}, 403)
	failure := budgetPOST(t, e, "admin-session", path, map[string]any{}, 502)
	details, ok := failure["details"].(map[string]any)
	if !ok || failure["code"] != "price_version_conflict" || num(details["required"]) != 19 || num(details["public"]) != 20 {
		t.Fatal(failure)
	}
	e.radarAttempt, hits, conflict = time.Time{}, 0, false
	budgetPOST(t, e, "admin-session", path, map[string]any{}, 200)
	budgetPOST(t, e, "admin-session", path, map[string]any{}, 429)
	if hits != 2 {
		t.Fatal(hits)
	}
	e.radarAttempt = time.Time{}
	if err := e.refreshRadar(t.Context()); err != nil || hits != 3 {
		t.Fatal("did not reuse cached prices", err, hits)
	}
	e.radarAttempt = time.Time{}
	e.radarClient.Transport = publicTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") })
	budgetPOST(t, e, "admin-session", path, map[string]any{}, 502)
	data := e.web(t, "admin-session", "GET", "/api/budgets", 200)
	sources := data["planSources"].([]any)
	if len(sources) != 4 || sources[1].(map[string]any)["source"] != "codexradar" {
		t.Fatal(sources)
	}
	in := store.BudgetInput{TenantID: e.tenant, Scope: "pool", TargetID: pool, State: "enforce", BudgetPolicy: store.BudgetPolicy{Mode: "plan", Period: "week", Plan: "pro100", BasisPoints: 2500}}
	budgetPOST(t, e, "admin-session", "/api/admin/budgets", in, 200)
	cfg := usageConfig(t, e, d)
	g, _ := liveBudgetShare(t, e, d, id)
	ev := usageEvent(t, dedupKey(t, cfg), "api-one", g.ID, time.Now().UnixMilli())
	ev.Model = "gpt-6.3-astra"
	ev.Tokens.CacheWriteInput = 70
	batch := usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{ev}}
	for range 2 {
		postBatch(t, e, d, batch, 200)
	}
	if err := e.reconcileBudgets(t.Context()); err != nil {
		t.Fatal(err)
	}
	rules, err := e.store.Budgets(e.tenant)
	if err != nil || len(rules) != 1 || rules[0].Limit != 263250000 || rules[0].Status != "ok" || rules[0].Used != 2724 || rules[0].Source != "codexradar" {
		t.Fatal(rules, err)
	}
	if active, err := e.store.GetActiveGrantForDevice(d.dev.ID); err != nil || active == nil {
		t.Fatal("grant lost", err)
	}
	admin := e.web(t, "admin-session", "GET", "/api/budgets", 200)
	if admin["budgets"].([]any)[0].(map[string]any)["estimated"] != true {
		t.Fatal(admin)
	}
	personal := e.web(t, session, "GET", "/api/budgets", 200)
	if _, ok := personal["budgets"].([]any)[0].(map[string]any)["estimated"]; ok {
		t.Fatal("leaked rate diagnostics")
	}
	if _, ok := personal["planSources"]; ok {
		t.Fatal("leaked admin comparison")
	}
	in.Version = rules[0].Version
	in.BasisPoints = 1
	budgetPOST(t, e, "admin-session", "/api/admin/budgets", in, 200)
	ev = usageEvent(t, dedupKey(t, cfg), "api-two", g.ID, time.Now().UnixMilli())
	ev.Model, ev.ServiceTier = "gpt-6.3-astra", "default"
	ev.Tokens = usage.TokenCounts{Output: 3000, ReportedTotal: 3000}
	batch.Events = []usage.WireUsageEvent{ev}
	postBatch(t, e, d, batch, 200)
	if err = e.reconcileBudgets(t.Context()); err != nil {
		t.Fatal(err)
	}
	rules, _ = e.store.Budgets(e.tenant)
	if rules[0].Used != 122724 || rules[0].Status != "exhausted" {
		t.Fatal(rules)
	}
	if grant, err := e.store.GetActiveGrantForDevice(d.dev.ID); err != nil || grant != nil {
		t.Fatal("access after exhaustion", err)
	}
}
