package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestQuotaForecastState(t *testing.T) {
	e := newUsageEnv(t, usageEnvOpts{}) // any upstream request fails this test
	makeExclusiveOwner(t, e.gatewayFixture)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().Unix()
	setTime := func(sec int64) {
		clock := func() time.Time { return time.Unix(sec, 0) }
		e.store.SetClock(clock)
		e.us.SetNow(clock)
	}
	setTime(now - 7200)
	id, err := e.store.CreateExclusive(store.ExclusiveInput{Line: fakeProfile, ValidDays: 1}, "platform")
	check(err)
	check(e.store.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: "example@example.test", PlanType: "plus", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: now + 7200, Bundle: vault.TokenBundle{AccessToken: "fake", RefreshToken: "fake", ChatGPTAccountID: id}, SourceKind: "login", Actor: "test"}))
	save := func(used float64) {
		t.Helper()
		a, err := e.store.Exclusive(id)
		check(err)
		ok, err := e.store.SaveExclusiveQuota(a, "plus", store.QuotaSnapshot{
			HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryResetAt: store.FormatTime(now + 9000), PrimaryUsedPercent: used,
			HasSecondaryWindow: true, SecondaryWindowSeconds: 604800, SecondaryUsedPercent: 36, SecondaryResetAt: store.FormatTime(now + 5*86400),
		}, "", false)
		check(err)
		if !ok {
			t.Fatal("reading not committed")
		}
	}
	save(40)
	check(e.store.AssignExclusive(id, e.tenant, "platform"))
	var last store.QuotaReading
	e.store.SetOnQuotaRead(func(r store.QuotaReading) { last = r })
	for i := 8; i >= 0; i-- {
		setTime(now - int64(i)*600)
		save(82 - float64(i*3))
		r := usagestore.QuotaReading{AccountID: last.CardID, TenantID: last.TenantID, At: last.At}
		for _, w := range last.Windows {
			reset, err := time.Parse(time.RFC3339, w.ResetAt)
			check(err)
			r.Windows = append(r.Windows, usagestore.QuotaWindow{Seconds: w.Seconds, Remaining: w.Remaining, ResetAt: reset.Unix()})
		}
		check(e.us.RecordQuotaReading(r))
	}
	owner := e.tenantSession(t, e.tenant)
	web := func(session string) map[string]any { return e.web(t, session, http.MethodGet, "/api/state", 200) }
	agent := func() map[string]any { return e.call(t, "/agent/v1/state", nil, 200) }
	verify := func(state map[string]any, want bool) {
		t.Helper()
		cards := state["exclusiveAccounts"].([]any)
		p, present := cards[0].(map[string]any)["quotaForecast"]
		if present != want {
			t.Fatalf("forecast %v, want present=%t", p, want)
		}
		if !want {
			return
		}
		m := p.(map[string]any)
		if len(m) != 3 || m["seconds"] != float64(18000) || m["emptyAt"] != store.FormatTime(now+3600) || m["validUntil"] != store.FormatTime(now+900) {
			t.Fatalf("unexpected forecast %v", m)
		}
	}
	verify(web(owner), true)
	verify(web("admin-session"), true)
	verify(agent(), true)
	setTime(now + 900)
	verify(web(owner), false)
	verify(agent(), false)
	setTime(now + 300)
	save(84) // the ledger writer hasn't picked up this new reading
	verify(web("admin-session"), false)
	verify(agent(), false)
}
