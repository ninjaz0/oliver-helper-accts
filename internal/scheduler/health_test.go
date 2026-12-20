package scheduler

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

type healthFixture struct {
	t        *testing.T
	st       *store.Store
	coord    *Coordinator
	h        *hub.Hub
	mu       sync.Mutex
	now      time.Time
	usage    http.HandlerFunc
	resp     http.HandlerFunc
	token    http.HandlerFunc
	refresh  atomic.Int32
	l3Calls  atomic.Int32
	rotation atomic.Int32
}

func (f *healthFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *healthFixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *healthFixture) set(usage, resp, token http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if usage != nil {
		f.usage = usage
	}
	if resp != nil {
		f.resp = resp
	}
	if token != nil {
		f.token = token
	}
}

func jsonStatus(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

func usageOK(plan string, used float64) http.HandlerFunc {
	return jsonStatus(200, fmt.Sprintf(`{"plan_type":%q,"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":%g}}}`, plan, used))
}

func sseOK(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"1\"}\n\n")
}

func newHealthFixture(t *testing.T) *healthFixture {
	t.Helper()
	f := &healthFixture{t: t, now: time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)}
	f.usage = usageOK("plus", 10)
	f.resp = sseOK
	f.token = func(w http.ResponseWriter, r *http.Request) {
		n := f.rotation.Add(1)
		exp := f.clock().Add(6 * time.Hour).Unix()
		fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-rot-%d","id_token":%q,"expires_in":21600}`, makeJWT(exp), n, makeJWT(exp))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		usage, resp, token := f.usage, f.resp, f.token
		f.mu.Unlock()
		switch r.URL.Path {
		case "/oauth/token":
			f.refresh.Add(1)
			token(w, r)
		case "/backend-api/wham/usage":
			usage(w, r)
		case "/backend-api/codex/responses":
			f.l3Calls.Add(1)
			resp(w, r)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	key := make([]byte, 32)
	rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "health.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.SetClock(f.clock)
	oa := oauth.NewClient()
	oa.AuthBaseURL, oa.ChatGPTBaseURL = srv.URL, srv.URL
	oa.Now = f.clock
	t.Cleanup(oa.CloseIdleConnections)
	f.st, f.h = st, hub.New()
	f.coord = New(st, oa, f.h, Config{RefreshLead: 30 * time.Minute})
	return f
}

var accountSeq atomic.Int32

func (f *healthFixture) account(label, cgID, dispatch, plan string) string {
	f.t.Helper()
	n := accountSeq.Add(1)
	id, _, _, err := f.st.UpsertAccount(store.AccountUpsertInput{
		Label: label, Email: label + "@example.com", ChatGPTAccountID: cgID, ChatGPTUserID: fmt.Sprintf("user-%d", n), PlanType: plan,
		DispatchMode: dispatch, ATExpiresAt: f.clock().Add(6 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: "at-" + label, RefreshToken: fmt.Sprintf("rt-%s-%d", label, n), ChatGPTAccountID: cgID},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *healthFixture) health(id string) store.AccountHealth {
	f.t.Helper()
	h, err := f.st.GetAccountHealth(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *healthFixture) probe(id string, deep bool) ProbeResult {
	f.t.Helper()
	r, err := f.coord.ProbeAccount(context.Background(), id, deep, false)
	if err != nil {
		f.t.Fatalf("probe %s: %v", id, err)
	}
	return r
}

func TestHealthDeactivatedWorkspaceLinksTeamAccounts(t *testing.T) {
	f := newHealthFixture(t)
	a := f.account("team-a", "cg-team", store.GrantShare, "team")
	b := f.account("team-b", "cg-team", store.GrantShare, "team")
	other := f.account("solo", "cg-solo", store.GrantShare, "plus")
	f.set(jsonStatus(402, `{"detail":{"code":"deactivated_workspace"}}`), nil, nil)
	r := f.probe(a, false)
	if r.Status != store.HealthBanned || r.Code != "deactivated_workspace" || r.Level != oauth.ProbeL2Usage {
		t.Fatalf("402 deactivated_workspace: %+v", r)
	}
	if h := f.health(b); h.Status != store.HealthBanned || h.Code != "deactivated_workspace" {
		t.Fatalf("team-linked account not banned: %+v", h)
	}
	if h := f.health(other); h.Status != store.HealthHealthy {
		t.Fatalf("other workspace touched: %+v", h)
	}
	if f.refresh.Load() != 0 {
		t.Fatal("a ban must not trigger refresh")
	}
}

func TestHealthTokenInvalidatedVersusPlain401RefreshVerify(t *testing.T) {
	f := newHealthFixture(t)
	acc := f.account("acc", "cg-1", store.GrantShare, "plus")

	f.set(jsonStatus(401, `{"error":{"code":"token_invalidated"}}`), nil, nil)
	if r := f.probe(acc, false); r.Status != store.HealthAuthInvalid || r.Code != "token_invalidated" {
		t.Fatalf("token_invalidated: %+v", r)
	}
	if f.refresh.Load() != 0 {
		t.Fatal("fatal 401 must not refresh")
	}

	// Plain 401 on the stale AT, success after one refresh: healthy, never banned.
	f.set(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer at-acc" {
			jsonStatus(401, `{"error":{"message":"expired"}}`)(w, r)
			return
		}
		usageOK("plus", 5)(w, r)
	}, nil, nil)
	if r := f.probe(acc, false); r.Status != store.HealthHealthy {
		t.Fatalf("plain 401 recovered by refresh should be healthy: %+v", r)
	}
	if f.refresh.Load() != 1 {
		t.Fatalf("expected exactly one verify refresh, got %d", f.refresh.Load())
	}

	// Still 401 after a successful refresh: credentials are invalid.
	f.set(jsonStatus(401, `{}`), nil, nil)
	if r := f.probe(acc, false); r.Status != store.HealthAuthInvalid || r.Code != "http_401_after_refresh" {
		t.Fatalf("401 after refresh: %+v", r)
	}

	// Refresh itself fails fatally.
	acc2 := f.account("acc2", "cg-2", store.GrantShare, "plus")
	f.set(nil, nil, jsonStatus(400, `{"error":"invalid_grant"}`))
	if r := f.probe(acc2, false); r.Status != store.HealthAuthInvalid || r.Level != oauth.ProbeL1Refresh {
		t.Fatalf("fatal refresh: %+v", r)
	}
	if a, _ := f.st.GetAccount(acc2); a.Mode != store.ModeNeedsRelogin {
		t.Fatalf("terminal refresh should quarantine: %s", a.Mode)
	}
}

func TestHealthLeasedAccountNeverRefreshedOn401(t *testing.T) {
	f := newHealthFixture(t)
	acc := f.account("lease", "cg-l", store.GrantLease, "plus")
	tenant, _ := f.st.CreateTenant(store.TenantInput{Name: "T", Username: store.NewID("u"), Password: "password-123"}, "platform")
	code, _, _ := f.st.CreateEnrollmentCode(tenant, "", "platform")
	dev, _, _ := f.st.RegisterDevice(code, "d", "", "", "", store.AppInfo{}, "fp-lease")
	if _, _, err := f.st.CreateLeaseGrant(acc, dev.ID, "", 60, 1, vault.TokenBundle{AccessToken: "at-lease", RefreshToken: "rt-device"}, 0, "platform"); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"error":{"message":"expired"}}`, `{"detail":"Unauthorized"}`, `{"error":{"code":"token_invalidated"}}`} {
		f.set(jsonStatus(401, body), nil, nil)
		r := f.probe(acc, false)
		if r.Status != store.HealthProbeError {
			t.Fatalf("leased 401 %s must only be recorded: %+v", body, r)
		}
	}
	if f.refresh.Load() != 0 {
		t.Fatal("CRITICAL: server refreshed a device-owned RT during a B lease")
	}
	if a, _ := f.st.GetAccount(acc); a.Mode != store.ModeLeased {
		t.Fatalf("lease disturbed: %s", a.Mode)
	}
}

func TestHealth403FilteringAndThreeStrikeWindow(t *testing.T) {
	f := newHealthFixture(t)
	acc := f.account("acc", "cg-1", store.GrantShare, "plus")
	for _, h := range []http.HandlerFunc{
		jsonStatus(403, `{"cloudflare_error":true,"code":1010}`),
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(403)
			fmt.Fprint(w, "<html>blocked</html>")
		},
	} {
		f.set(h, nil, nil)
		for range 5 {
			if r := f.probe(acc, false); r.Status != store.HealthProbeError {
				t.Fatalf("WAF 403 misclassified: %+v", r)
			}
		}
		if hh := f.health(acc); hh.Consec403 != 0 {
			t.Fatalf("WAF 403 must not count: %+v", hh)
		}
	}
	f.set(jsonStatus(403, `{"error":{"code":"forbidden"}}`), nil, nil)
	for i, want := range []string{"http_403_strike_1/3", "http_403_strike_2/3"} {
		if r := f.probe(acc, false); r.Status != store.HealthProbeError || r.Code != want {
			t.Fatalf("strike %d: %+v", i+1, r)
		}
	}
	if r := f.probe(acc, false); r.Status != store.HealthBanned || r.Code != "consecutive_403" {
		t.Fatalf("third strike must ban: %+v", r)
	}

	// The window slides: strikes older than 3h start over, and success clears them.
	acc2 := f.account("acc2", "cg-2", store.GrantShare, "plus")
	f.probe(acc2, false)
	f.probe(acc2, false)
	f.advance(3*time.Hour + time.Minute)
	if r := f.probe(acc2, false); r.Code != "http_403_strike_1/3" {
		t.Fatalf("window should reset: %+v", r)
	}
	f.set(usageOK("plus", 1), nil, nil)
	if r := f.probe(acc2, false); r.Status != store.HealthHealthy || f.health(acc2).Consec403 != 0 {
		t.Fatalf("success must clear: %+v", f.health(acc2))
	}
}

func TestHealthDowngradeRateLimitAndRecovery(t *testing.T) {
	f := newHealthFixture(t)
	acc := f.account("plus", "cg-1", store.GrantShare, "plus")
	f.probe(acc, false) // remembers the paid plan
	if f.health(acc).ExpectedPlanType != "plus" {
		t.Fatalf("expected plan not recorded: %+v", f.health(acc))
	}
	f.set(usageOK("free", 0), nil, nil)
	if r := f.probe(acc, false); r.Status != store.HealthDowngraded || r.Code != "downgraded_free" {
		t.Fatalf("downgrade: %+v", r)
	}

	acc2 := f.account("limited", "cg-2", store.GrantShare, "plus")
	f.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-codex-primary-reset-after-seconds", "120")
		jsonStatus(429, `{"error":{"code":"usage_limit_reached"}}`)(w, r)
	}, nil, nil)
	r := f.probe(acc2, false)
	if r.Status != store.HealthRateLimited || f.health(acc2).RateLimitResetAt != f.clock().Unix()+120 {
		t.Fatalf("429: %+v %+v", r, f.health(acc2))
	}
	// A diagnostic error must not clear the limit early.
	f.set(jsonStatus(502, `bad gateway`), nil, nil)
	if r := f.probe(acc2, false); r.Status != store.HealthRateLimited {
		t.Fatalf("5xx overrode rate limit: %+v", r)
	}
	f.advance(3 * time.Minute)
	if n, err := f.st.RecoverExpiredRateLimits(); err != nil || n != 1 || f.health(acc2).Status != store.HealthHealthy {
		t.Fatalf("auto recovery: n=%d err=%v %+v", n, err, f.health(acc2))
	}
	// /wham/usage limit_reached also marks rate limited.
	f.set(jsonStatus(200, `{"plan_type":"plus","rate_limit":{"allowed":true,"limit_reached":true}}`), nil, nil)
	if r := f.probe(acc2, false); r.Status != store.HealthRateLimited {
		t.Fatalf("limit_reached: %+v", r)
	}
}

func TestHealthL3DeepProbeCooldownAnd409(t *testing.T) {
	f := newHealthFixture(t)
	acc := f.account("deep", "cg-1", store.GrantShare, "plus")
	if r := f.probe(acc, true); r.Status != store.HealthHealthy || r.Level != oauth.ProbeL3Responses || r.Cached {
		t.Fatalf("deep healthy: %+v", r)
	}
	if r := f.probe(acc, true); !r.Cached || f.l3Calls.Load() != 1 {
		t.Fatalf("cooldown must reuse the last L3 result: %+v calls=%d", r, f.l3Calls.Load())
	}
	f.advance(61 * time.Second)
	f.set(nil, jsonStatus(409, `{"detail":"sa_server_user_does_not_belong_to_workspace"}`), nil)
	if r := f.probe(acc, true); r.Status != store.HealthBanned || r.Code != "workspace_mismatch_409" || r.Level != oauth.ProbeL3Responses {
		t.Fatalf("L3 409: %+v", r)
	}
	if f.l3Calls.Load() != 2 {
		t.Fatalf("expected a second L3 call, got %d", f.l3Calls.Load())
	}
	// L2 failure short-circuits L3.
	acc2 := f.account("deep2", "cg-2", store.GrantShare, "plus")
	f.set(jsonStatus(402, `{"error":{"code":"deactivated_workspace"}}`), nil, nil)
	if r := f.probe(acc2, true); r.Level != oauth.ProbeL2Usage || f.l3Calls.Load() != 2 {
		t.Fatalf("L3 must not run after an unhealthy L2: %+v", r)
	}
	f.coord.SetL3Cooldown(0)
	acc3 := f.account("deep3", "cg-3", store.GrantShare, "plus")
	f.set(usageOK("plus", 1), sseOK, nil)
	f.probe(acc3, true)
	f.probe(acc3, true)
	if f.l3Calls.Load() != 4 {
		t.Fatalf("cooldown override ignored: %d", f.l3Calls.Load())
	}
}

func TestHealthL1RefreshClassification(t *testing.T) {
	f := newHealthFixture(t)
	a := f.account("l1", "cg-l1", store.GrantShare, "team")
	b := f.account("l1b", "cg-l1", store.GrantShare, "team")
	f.set(nil, nil, jsonStatus(402, `{"detail":{"code":"deactivated_workspace"}}`))
	if _, _, err := f.coord.RefreshAccount(context.Background(), a, "test"); err == nil {
		t.Fatal("expected refresh failure")
	}
	if h := f.health(a); h.Status != store.HealthBanned || h.ProbeLevel != oauth.ProbeL1Refresh {
		t.Fatalf("L1 ban: %+v", h)
	}
	if h := f.health(b); h.Status != store.HealthBanned {
		t.Fatalf("L1 team link: %+v", h)
	}
	c := f.account("l1c", "cg-c", store.GrantShare, "plus")
	f.set(nil, nil, jsonStatus(503, `upstream`))
	_, _, _ = f.coord.RefreshAccount(context.Background(), c, "test")
	if h := f.health(c); h.Status != store.HealthProbeError || !strings.HasPrefix(h.Code, "http_5") {
		t.Fatalf("L1 transient: %+v", h)
	}
	// OAuth /oauth/token 429 must be classified as probe_error (not account rate_limited).
	d := f.account("l1d", "cg-d", store.GrantShare, "plus")
	f.set(nil, nil, jsonStatus(429, `{"error":"rate_limit_exceeded"}`))
	_, _, _ = f.coord.RefreshAccount(context.Background(), d, "test")
	if h := f.health(d); h.Status != store.HealthProbeError || h.Code != "oauth_rate_limited" {
		t.Fatalf("L1 429 should be probe_error: %+v", h)
	}
}

func TestL2DoesNotWipeL3VerdictOrStrikesAndReauthClearsCache(t *testing.T) {
	f := newHealthFixture(t)
	acc := f.account("l3keep", "cg-l3keep", store.GrantShare, "plus")
	f.coord.SetL3Cooldown(60 * time.Second)
	f.set(usageOK("plus", 5), jsonStatus(403, `{"error":{"code":"forbidden"}}`), nil)

	// Interleave L2 healthy probes with 3 deep probes returning L3 403 -> must escalate to banned.
	for i := 1; i <= 3; i++ {
		r := f.probe(acc, true)
		if i < 3 {
			if r.Status != store.HealthProbeError || f.health(acc).Consec403 != i {
				t.Fatalf("strike %d: %+v %+v", i, r, f.health(acc))
			}
			// Routine L2 healthy probe must NOT wipe L3 403 strikes.
			if l2 := f.probe(acc, false); f.health(acc).Consec403 != i || l2.Status != store.HealthProbeError {
				t.Fatalf("L2 cleared L3 strike %d: %+v %+v", i, l2, f.health(acc))
			}
			f.advance(61 * time.Second)
		} else if r.Status != store.HealthBanned || r.Code != "consecutive_403" {
			t.Fatalf("strike 3 did not ban: %+v", r)
		}
	}
	// Routine L2 healthy probe must NOT clear an active L3 ban.
	if l2 := f.probe(acc, false); l2.Status != store.HealthBanned || f.health(acc).Status != store.HealthBanned {
		t.Fatalf("L2 cleared L3 ban: %+v %+v", l2, f.health(acc))
	}

	// Admin re-login must invalidate the L3 cooldown cache so an immediate deep probe runs fresh L3.
	f.set(usageOK("plus", 5), sseOK, nil)
	beforeCalls := f.l3Calls.Load()
	origAcc, err := f.st.GetAccount(acc)
	if err != nil {
		t.Fatal(err)
	}
	exp := f.clock().Add(6 * time.Hour).Unix()
	if _, _, _, err := f.coord.UpsertReauthAccount(store.AccountUpsertInput{
		ReauthAccountID:  acc,
		Label:            origAcc.Label,
		Email:            origAcc.Email,
		ChatGPTAccountID: origAcc.ChatGPTAccountID,
		ChatGPTUserID:    origAcc.ChatGPTUserID,
		PlanType:         "plus",
		ATExpiresAt:      exp,
		Bundle:           vault.TokenBundle{AccessToken: makeJWT(exp), RefreshToken: "rt-reauth-fresh", ChatGPTAccountID: origAcc.ChatGPTAccountID},
	}); err != nil {
		t.Fatal(err)
	}
	r := f.probe(acc, true)
	if r.Status != store.HealthHealthy || r.Cached || f.l3Calls.Load() != beforeCalls+1 {
		t.Fatalf("reauth must invalidate L3 cache and recover: %+v calls=%d", r, f.l3Calls.Load())
	}
}
