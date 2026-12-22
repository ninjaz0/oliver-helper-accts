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
	const secret = "/agent/v1/exclusive/secret"
	const refresh = "/agent/v1/exclusive/refresh"
	var reply []byte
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
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable reply", path)
		}
		reply = data
	}
	state := f.call(t, "/agent/v1/state", nil, 200)
	for _, field := range []string{"userKind", "exclusiveCurrentId", "exclusiveAccounts", "exclusiveAutoSwitch", "exclusiveAllExhausted"} {
		if _, ok := state[field]; ok {
			t.Fatal(field)
		}
	}
	request(current, `{"id":"other"}`, 409)
	request(auto, `{"enabled":true}`, 409)
	request(secret, `{"id":"other","field":"password"}`, 409)
	request(refresh, `{"id":"other"}`, 409)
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
	profile := strings.Split(fakeProfile, "----")
	request(secret, `{"id":"`+id+`","field":"password"}`, 200)
	var got struct {
		Value       string
		ExpiresInMs int64
	}
	check(json.Unmarshal(reply, &got))
	if got.Value != profile[1] {
		t.Fatal("wrong password")
	}
	request(secret, `{"id":"`+id+`","field":"code"}`, 200)
	check(json.Unmarshal(reply, &got))
	if len(got.Value) != 6 || got.ExpiresInMs <= 0 || got.ExpiresInMs > 30000 || strings.Contains(string(reply), profile[2]) {
		t.Fatal("wrong code reply")
	}
	request(secret, `{"id":"`+id+`","field":"totpSecret"}`, 400)
	request(secret, `{"id":"`+id+`"}`, 400)
	request(secret, `{"id":"x","field":"code"}`, 404)
	// The quota was read just now, so this answers without an upstream read.
	request(refresh, `{"id":"`+id+`"}`, 200)
	request(refresh, `{"id":"x"}`, 404)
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
	for _, private := range []string{"private-", "JBSWY", "test-only-", "sampleId", "password", "totpSecret"} {
		if strings.Contains(string(data), private) {
			t.Fatal("leak", private)
		}
	}
	// A device cannot read, and fill the audit log with, passwords endlessly.
	audits := func() int {
		snap, err := f.store.BuildSnapshot("platform", f.device.TenantID, "", nil)
		check(err)
		n := 0
		for _, row := range snap.AuditLogs {
			if row.Action == "exclusive.password_view" {
				n++
			}
		}
		return n
	}
	now := time.Now()
	setLimitClock := func(at time.Time) {
		f.usageLimits.mu.Lock()
		defer f.usageLimits.mu.Unlock()
		f.usageLimits.now = func() time.Time { return at }
	}
	setLimitClock(now.Add(time.Hour))
	before := audits()
	for range 10 {
		request(secret, `{"id":"`+id+`","field":"password"}`, 200)
	}
	request(secret, `{"id":"`+id+`","field":"password"}`, 429)
	if n := audits() - before; n != 10 {
		t.Fatal("audited reads", n)
	}
	request(secret, `{"id":"`+id+`","field":"code"}`, 200)
	setLimitClock(now.Add(2 * time.Hour))
	_, err = f.store.SaveExclusiveQuota(a, "pro", store.QuotaSnapshot{}, "授权失效", true)
	check(err)
	request(current, `{"id":"`+id+`"}`, 409)
	request(secret, `{"id":"`+id+`","field":"password"}`, 409)
	request(refresh, `{"id":"`+id+`"}`, 409)
	_, err = f.store.RevokeDevice(f.device.ID, "", "test", "platform")
	check(err)
	request(auto, `{"enabled":false}`, 403)
	request(current, `{"id":"x"}`, 403)
	request(secret, `{"id":"`+id+`","field":"code"}`, 403)
}
