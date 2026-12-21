package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usage"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestExclusiveAgentEndpoints(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{})
	f := e.gatewayFixture
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const current = "/agent/v1/exclusive/current"
	const auto = "/agent/v1/exclusive/auto-switch"
	request := func(path, body string, want int) {
		t.Helper()
		verb := "POST"
		if path == auto {
			verb = "PUT"
		}
		r, err := http.NewRequest(verb, f.agent.URL+path, strings.NewReader(body))
		check(err)
		r.Header.Set("Content-Type", "application/json")
		resp, err := f.client.Do(r)
		check(err)
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s want %d got %d %s", path, want, resp.StatusCode, data)
		}
	}
	state := f.call(t, "/agent/v1/state", nil, 200)
	for _, field := range []string{"userKind", "exclusiveCurrentId", "exclusiveAccounts", "exclusiveAutoSwitch", "exclusiveAllExhausted"} {
		if _, ok := state[field]; ok {
			t.Fatal(field)
		}
	}
	request(current, `{"id":"other"}`, 409)
	request(auto, `{"enabled":true}`, 409)
	makeExclusiveOwner(t, f)
	request(current, `{"tenantId":"fake","id":"x"}`, 400)
	request(current, `{"id":"  "}`, 400)
	request(current, `{"id":"x"}`, 404)
	request(auto, `{"enabled":null}`, 400)
	request(auto, `{"enabled":true,"x":1}`, 400)
	request(auto, `{"enabled":true}{}`, 400)
	request(current, `{"id":"`+strings.Repeat("x", 33000)+`"}`, 400)
	id, err := f.store.CreateExclusive(store.ExclusiveInput{Line: fakeProfile, ValidDays: 1}, "platform")
	check(err)
	check(f.store.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: "example@example.test", PlanType: "pro", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: time.Now().Add(time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: "private-at", RefreshToken: "private-rt", ChatGPTAccountID: id}, SourceKind: "login", Actor: "test"}))
	a, err := f.store.Exclusive(id)
	check(err)
	_, err = f.store.SaveExclusiveQuota(a, "pro", store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 604800}, "", false)
	check(err)
	a, err = f.store.Exclusive(id)
	check(err)
	check(f.store.AssignExclusive(id, f.device.TenantID, a.SampleID, "platform"))
	request(current, `{"id":"`+id+`"}`, 200)
	request(auto, `{"enabled":true}`, 200)
	state = f.call(t, "/agent/v1/state", nil, 200)
	g := state["grant"].(map[string]any)
	card := state["exclusiveAccounts"].([]any)[0].(map[string]any)
	if state["userKind"] != "exclusive" || state["exclusiveAutoSwitch"] != true || state["exclusiveCurrentId"] != id || state["exclusiveAllExhausted"] != false || card["isCurrent"] != true || g["email"] != a.Email || g["planType"] != "pro" {
		t.Fatal("wrong state")
	}
	cfg := usageConfig(t, e, e.primary())
	ev := usageEvent(t, dedupKey(t, cfg), "resp-exclusive", g["id"].(string), time.Now().UnixMilli())
	batch := postBatch(t, e, e.primary(), usage.UsageBatchRequest{KeyVersion: cfg.KeyVersion, Events: []usage.WireUsageEvent{ev}}, 200)
	if len(batch.Accepted) != 1 || batch.Accepted[0] != ev.EID {
		t.Fatal("exclusive usage rejected", batch)
	}
	data, _ := json.Marshal(state)
	for _, secret := range []string{"private-", "JBSWY", "test-only-", "sampleId", "password", "totpSecret"} {
		if strings.Contains(string(data), secret) {
			t.Fatal("leak", secret)
		}
	}
	_, err = f.store.SaveExclusiveQuota(a, "pro", store.QuotaSnapshot{}, "授权失效", true)
	check(err)
	request(current, `{"id":"`+id+`"}`, 409)
	_, err = f.store.RevokeDevice(f.device.ID, "", "test", "platform")
	check(err)
	request(auto, `{"enabled":false}`, 403)
	request(current, `{"id":"x"}`, 403)
}
