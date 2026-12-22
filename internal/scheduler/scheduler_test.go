package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func makeJWT(exp int64) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	b, _ := json.Marshal(map[string]any{"exp": exp, "email": "ops@example.com"})
	return h + "." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func TestModeARefreshBroadcastAndModeBLeasePreRotation(t *testing.T) {
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := refreshCalls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  makeJWT(now.Add(6 * time.Hour).Unix()),
			"refresh_token": "rt-gen-" + string(rune('0'+n)),
			"id_token":      makeJWT(now.Add(6 * time.Hour).Unix()),
			"expires_in":    21600,
		})
	}))
	defer srv.Close()

	key := make([]byte, 32)
	rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "sched.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetClock(func() time.Time { return now })

	oa := oauth.NewClient()
	oa.AuthBaseURL = srv.URL
	oa.ChatGPTBaseURL = srv.URL
	oa.Now = func() time.Time { return now }

	h := hub.New()
	coord := New(st, oa, h, Config{
		RefreshLead:         60 * time.Minute,
		LeaseOfflineTimeout: 2 * time.Hour,
	})

	tenID, _ := st.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "T1", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 2}, "platform")
	code, _, _ := st.CreateEnrollmentCode(tenID, "", "platform")
	dev, _, _ := st.RegisterDevice(code, "Dev1", "darwin", "arm64", "mbp", store.AppInfo{}, "fp-dev1")

	accID, _, _, _ := st.UpsertAccount(store.AccountUpsertInput{
		Label: "A1", Email: "ops@example.com", ChatGPTAccountID: "cg-1", PlanType: "plus",
		ATExpiresAt: now.Add(20 * time.Minute).Unix(), // within 60m refresh lead
		Bundle:      vault.TokenBundle{AccessToken: "at-init", RefreshToken: "rt-init", IDToken: "id-init", ChatGPTAccountID: "cg-1"},
		Actor:       "platform",
	})

	// Connect device to hub
	devCh := make(chan hub.ServerMessage, 8)
	h.Register(dev.ID, devCh, func() {})

	// Issue Mode A share -> device must receive placeholder RT (NEVER real RT).
	gA, _, pushed, err := coord.IssueGrant(context.Background(), accID, dev.ID, store.GrantShare, "", 120, "platform")
	if err != nil || !pushed {
		t.Fatalf("IssueGrant share failed: pushed=%v err=%v", pushed, err)
	}
	msg1 := <-devCh
	if msg1.Type != "token_push" || msg1.RefreshToken != vault.PlaceholderRefreshToken || msg1.AccessToken != "at-init" {
		t.Fatalf("Mode A push leaked RT or wrong payload: %+v", msg1)
	}

	// Scheduler tick detects AT expires in 20m < 60m lead -> refreshes & broadcasts new AT with placeholder RT!
	coord.RunTick(context.Background())
	msg2 := <-devCh
	if msg2.Type != "token_push" || msg2.Generation != 2 || msg2.RefreshToken != vault.PlaceholderRefreshToken {
		t.Fatalf("expected Mode A broadcast gen=2 with placeholder RT, got %+v", msg2)
	}

	// Release Mode A -> account returns to IDLE.
	if _, _, err := st.ReleaseGrant(gA.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}
	// Mode B requires the account to be switched to dispatch_mode=lease first.
	if err := st.UpdateAccountMetaWithMode(accID, "A1", "", store.GrantLease, 1, nil, "platform"); err != nil {
		t.Fatal(err)
	}

	// Issue Mode B lease -> server MUST pre-rotate RT once and deliver REAL RT to dev!
	_, accLeased, pushed, err := coord.IssueGrant(context.Background(), accID, dev.ID, store.GrantLease, "", 120, "platform")
	if err != nil || !pushed {
		t.Fatalf("IssueGrant lease failed: pushed=%v err=%v", pushed, err)
	}
	msg3 := <-devCh
	if msg3.Type != "token_push" || msg3.Mode != store.GrantLease || msg3.RefreshToken == vault.PlaceholderRefreshToken || msg3.RefreshToken == "" {
		t.Fatalf("expected Mode B push with real rotated RT, got %+v", msg3)
	}
	if accLeased.RefreshOwner != store.DeviceOwner(dev.ID) || accLeased.Generation != 3 {
		t.Fatalf("unexpected leased account state: %+v", accLeased)
	}

	// Advance clock past AT expiry: scheduler tick MUST NOT refresh a leased account!
	beforeCalls := refreshCalls.Load()
	now = now.Add(10 * time.Hour)
	coord.RunTick(context.Background())
	if refreshCalls.Load() != beforeCalls {
		t.Fatalf("scheduler refreshed a leased account! calls before=%d after=%d", beforeCalls, refreshCalls.Load())
	}
}

func newTestCoordinator(t *testing.T, handler http.HandlerFunc) (*Coordinator, string, store.Device) {
	t.Helper()
	return newTestCoordinatorWithMode(t, handler, store.GrantShare)
}

// newTestLeaseCoordinator returns a coordinator whose account is configured for Mode B leases.
func newTestLeaseCoordinator(t *testing.T, handler http.HandlerFunc) (*Coordinator, string, store.Device) {
	t.Helper()
	return newTestCoordinatorWithMode(t, handler, store.GrantLease)
}

func newTestCoordinatorWithMode(t *testing.T, handler http.HandlerFunc, dispatchMode string) (*Coordinator, string, store.Device) {
	t.Helper()
	v, _ := vault.New(make([]byte, 32))
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	oa := oauth.NewClient()
	oa.AuthBaseURL, oa.ChatGPTBaseURL = srv.URL, srv.URL
	t.Cleanup(oa.CloseIdleConnections)
	c := New(st, oa, hub.New(), DefaultConfig())
	tenant, err := st.CreateTenant(store.TenantInput{Username: store.NewID("u"), Password: "password-123456", Name: "Test", MaxSharedGrants: 4, MaxLeases: 2}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := st.CreateEnrollmentCode(tenant, "", "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev, _, err := st.RegisterDevice(code, "device", "", "", "", store.AppInfo{}, "fp")
	if err != nil {
		t.Fatal(err)
	}
	id, _, _, err := st.UpsertAccount(store.AccountUpsertInput{DispatchMode: dispatchMode, Bundle: vault.TokenBundle{AccessToken: "access", RefreshToken: "initial", ChatGPTAccountID: "upstream"}, ATExpiresAt: st.Now().Add(time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return c, id, dev
}

func TestPreRotationSucceededGrantCommitFailedPreservesRT(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	c, id, dev := newTestLeaseCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Write([]byte(`{"access_token":"new-at","refresh_token":"new-rt","expires_in":3600}`))
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, _, err := c.IssueGrant(ctx, id, dev.ID, store.GrantLease, "", 60, "platform")
		done <- err
	}()
	<-started
	cancel()
	_, err := c.store.RevokeDevice(dev.ID, "", "test", "platform")
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("handoff error: %v", err)
	}
	acc, b, err := c.store.GetAccountTokens(id)
	if err != nil || acc.Generation != 2 || acc.Mode != store.ModeIdle || acc.RefreshOwner != store.RefreshOwnerServer || b.RefreshToken != "new-rt" {
		t.Fatalf("rotation lost: %v %s %s gen=%d", err, acc.Mode, acc.RefreshOwner, acc.Generation)
	}
}

func TestLeaseRejectedWhenUpstreamDidNotRotateRT(t *testing.T) {
	for _, rt := range []string{"", "initial"} {
		c, id, dev := newTestLeaseCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]string{"access_token": "new-at", "refresh_token": rt})
		})
		if _, _, _, err := c.IssueGrant(t.Context(), id, dev.ID, store.GrantLease, "", 60, "platform"); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("lease without rotation: %v", err)
		}
		if g, err := c.store.GetActiveGrantForDevice(dev.ID); err != nil || g != nil {
			t.Fatalf("unexpected grant: %v %v", g, err)
		}
	}
}

func TestInvalidGrantKindRejectedWithoutOAuthCall(t *testing.T) {
	var calls atomic.Int32
	c, id, dev := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) })
	for _, kind := range []string{"", "LEASE", "other"} {
		if _, _, _, err := c.IssueGrant(t.Context(), id, dev.ID, kind, "", 60, "platform"); !errors.Is(err, store.ErrInvalid) {
			t.Fatalf("kind %q: %v", kind, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid grant consumed RT")
	}
}

func TestModeBReconnectSendsGrantStateNotTokenPush(t *testing.T) {
	c, id, dev := newTestLeaseCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"access_token":"new-at","refresh_token":"new-rt"}`))
	})
	g, acc, _, err := c.IssueGrant(t.Context(), id, dev.ID, store.GrantLease, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
	queue := make(chan hub.ServerMessage, 4)
	c.hub.Register(dev.ID, queue, func() {})
	if !c.PushCurrentStateToDevice(dev.ID) {
		t.Fatal("no initial push")
	}
	if first := <-queue; first.Type != "token_push" || first.RefreshToken != "new-rt" {
		t.Fatal("initial delivery failed")
	}
	if err := c.store.RecordGrantAck(g.ID, dev.ID, acc.Generation); err != nil {
		t.Fatal(err)
	}
	if !c.PushCurrentStateToDevice(dev.ID) {
		t.Fatal("no reconnect message")
	}
	if state := <-queue; state.Type != "grant_state" || state.AccessToken != "" || state.RefreshToken != "" || state.Generation != acc.Generation || state.RequestUpload {
		t.Fatal("reconnect replayed credentials")
	}
	if _, _, err := c.store.ReleaseGrant(g.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}
	if !c.PushCurrentStateToDevice(dev.ID) {
		t.Fatal("no return message")
	}
	if msg := <-queue; msg.Type != "lease_return" || msg.ChatGPTAccountID != "upstream" || msg.Generation != acc.Generation || msg.GrantID != g.ID {
		t.Fatal("incomplete lease return request")
	}
}

func TestPullMergesBackoffAndSuspensionBlocksDelivery(t *testing.T) {
	var calls atomic.Int32
	c, id, dev := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.Write([]byte(`{"access_token":"new","refresh_token":"rotated","expires_in":1200}`))
	})
	now := time.Now()
	c.store.SetClock(func() time.Time { return now })
	g, _, _, err := c.IssueGrant(t.Context(), id, dev.ID, store.GrantShare, "", 60, "platform")
	if err != nil {
		t.Fatal(err)
	}
	pull := func() {
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() { _ = c.PullRefreshModeA(t.Context(), dev.ID) })
		}
		wg.Wait()
		if len(c.accLocks) != 0 {
			t.Fatal("idle account lock leaked")
		}
	}
	pull()
	if calls.Load() != 1 {
		t.Fatal("pull bypassed backoff")
	}
	now = now.Add(31 * time.Second)
	pull()
	if calls.Load() != 2 {
		t.Fatalf("pull storm: %d", calls.Load())
	}
	queue := make(chan hub.ServerMessage, 8)
	c.hub.Register(dev.ID, queue, func() {})
	if err := c.store.UpdateTenant(dev.TenantID, store.TenantInput{Name: "Test", Status: "suspended", MaxDevices: 1}, "platform"); err != nil {
		t.Fatal(err)
	}
	acc, b, err := c.store.GetAccountTokens(id)
	if err != nil {
		t.Fatal(err)
	}
	if c.PushCurrentStateToDevice(dev.ID) || c.broadcastModeATokens(acc, b) > 0 {
		t.Fatal("suspended tenant received tokens")
	}
	if err := c.ExpireGrants(); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-queue:
		if msg.Type != "wipe" || msg.GrantID != g.ID {
			t.Fatal("wrong wipe")
		}
	default:
		t.Fatal("no suspension wipe")
	}
}

func TestRefreshLeadAndUnknownExpiryCooldown(t *testing.T) {
	var calls atomic.Int32
	c, id, _ := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`{"access_token":"opaque"}`))
	})
	now := c.store.Now()
	c.store.SetClock(func() time.Time { return now })
	_, _, _, err := c.UpsertReauthAccount(store.AccountUpsertInput{ReauthAccountID: id, Bundle: vault.TokenBundle{RefreshToken: "rt", ChatGPTAccountID: "upstream"}, ATExpiresAt: now.Add(12 * time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(8 * time.Hour)
	c.RunTick(t.Context())
	c.RunTick(t.Context())
	if calls.Load() != 1 {
		t.Fatalf("TTL/3 or cooldown: %d", calls.Load())
	}
	now = now.Add(10 * time.Minute)
	c.RunTick(t.Context())
	if calls.Load() != 2 {
		t.Fatal("unknown expiry was never refreshed")
	}
}

func TestRunWaitsForRefreshWithoutBlockingExpiry(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	c, id, dev := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Write([]byte(`{"access_token":"at","refresh_token":"rotated","expires_in":36000}`))
	})
	c.cfg.RefreshInterval = 5 * time.Millisecond
	c.cfg.ExpiryInterval = 10 * time.Millisecond
	c.cfg.QuotaInterval = time.Hour
	if _, _, _, err := c.IssueGrant(t.Context(), id, dev.ID, store.GrantShare, "", 60, "platform"); err != nil {
		t.Fatal(err)
	}
	queue := make(chan hub.ServerMessage, 8)
	c.hub.Register(dev.ID, queue, func() {})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	<-started
	if err := c.store.UpdateTenant(dev.TenantID, store.TenantInput{Name: "Test", Status: "suspended", MaxDevices: 1}, "platform"); err != nil {
		close(release)
		t.Fatal(err)
	}
	select {
	case msg := <-queue:
		if msg.Type != "wipe" {
			close(release)
			t.Fatal("no wipe")
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("expiry blocked by refresh")
	}
	cancel()
	select {
	case <-done:
		close(release)
		t.Fatal("Run returned before refresh commit")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	<-done
	if _, b, err := c.store.GetAccountTokens(id); err != nil || b.RefreshToken != "rotated" {
		t.Fatalf("shutdown lost rotation: %v", err)
	}
}

func TestReauthWaitsForInFlightRotation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	c, id, _ := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Write([]byte(`{"access_token":"updated","refresh_token":"rotated","expires_in":7200}`))
	})
	refreshDone := make(chan error, 1)
	go func() {
		_, _, err := c.RefreshAccount(t.Context(), id, "test")
		refreshDone <- err
	}()
	<-started
	reauthDone := make(chan error, 1)
	go func() {
		_, prev, _, err := c.UpsertReauthAccount(store.AccountUpsertInput{
			ReauthAccountID: id,
			Bundle:          vault.TokenBundle{AccessToken: "new-login", RefreshToken: "new-login-rt", ChatGPTAccountID: "upstream"},
		})
		if err == nil && prev != "rotated" {
			err = errors.New("re-login missed in-flight rotation")
		}
		reauthDone <- err
	}()
	select {
	case err := <-reauthDone:
		close(release)
		t.Fatalf("re-login bypassed rotation lock: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-refreshDone; err != nil {
		t.Fatal(err)
	}
	if err := <-reauthDone; err != nil {
		t.Fatal(err)
	}
	a, b, err := c.store.GetAccountTokens(id)
	if err != nil || a.Generation != 3 || b.RefreshToken != "new-login-rt" || !c.canAttempt(id) || len(c.accLocks) != 0 {
		t.Fatalf("incorrect login state, generation=%d error=%v", a.Generation, err)
	}
}

func TestFollowPoolLeaseFailsFastAndFollowsPool(t *testing.T) {
	var calls atomic.Int32
	c, id, dev := newTestLeaseCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		json.NewEncoder(w).Encode(map[string]string{"access_token": "new-at", "refresh_token": "new-rt"})
	})
	follow := store.GrantTerm{FollowPoolExpiry: true}
	// Outside every tenant pool: a tenant may not assign it and a platform
	// cross-pool lease cannot follow a pool; both fail before consuming the RT.
	if _, _, _, err := c.IssueGrantTerm(t.Context(), id, dev.ID, store.GrantLease, dev.TenantID, follow, "tenant"); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("tenant lease outside pools: %v", err)
	}
	if _, _, _, err := c.IssueGrantTerm(t.Context(), id, dev.ID, store.GrantLease, "", follow, "platform"); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("cross-pool follow lease: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("rejected lease consumed RT")
	}
	pool, err := c.store.CreatePool("LeasePool", "", []string{id}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	until := c.store.Now().Add(72 * time.Hour).Unix()
	if err := c.store.UpdateTenant(dev.TenantID, store.TenantInput{Name: "Test", Status: "active", MaxDevices: 10, MaxSharedGrants: 4, MaxLeases: 2,
		Pools: []store.TenantPoolInput{{PoolID: pool, ExpiresAt: until}}}, "platform"); err != nil {
		t.Fatal(err)
	}
	g, _, _, err := c.IssueGrantTerm(t.Context(), id, dev.ID, store.GrantLease, dev.TenantID, follow, "tenant")
	if err != nil || g.EndsAt != until || !g.FollowPoolExpiry || !g.ViaPool || calls.Load() != 1 {
		t.Fatalf("follow lease: %+v err=%v calls=%d", g, err, calls.Load())
	}
}

func TestBlockedHealthNeverContactsUpstream(t *testing.T) {
	for _, kind := range []string{store.GrantShare, store.GrantLease} {
		for _, status := range []string{store.HealthBanned, store.HealthAuthInvalid} {
			t.Run(kind+"/"+status, func(t *testing.T) {
				c, id, dev := newTestCoordinatorWithMode(t, func(w http.ResponseWriter, r *http.Request) {
					t.Error("blocked account contacted upstream")
					w.WriteHeader(500)
				}, kind)
				if _, err := c.store.ApplyAccountHealth(store.HealthUpdate{AccountID: id, Status: status, Code: status}); err != nil {
					t.Fatal(err)
				}
				_, _, _, err := c.IssueGrant(t.Context(), id, dev.ID, kind, "", 60, "platform_key")
				if store.DenialCode(err) != status {
					t.Fatalf("wanted %s, got %v", status, err)
				}
			})
		}
	}
}

func TestQuotaBatchEmptyScopeAndQueryFailure(t *testing.T) {
	c, _, _ := newTestCoordinator(t, func(w http.ResponseWriter, r *http.Request) { t.Error("empty scope contacted upstream") })
	if checked, failed, skipped, err := c.RefreshUsageBatchResult(t.Context(), []string{}, 0); err != nil || checked+failed+skipped != 0 {
		t.Fatal(checked, failed, skipped, err)
	}
	c.store.Close()
	if _, _, _, err := c.RefreshUsageBatchResult(t.Context(), nil, 0); err == nil {
		t.Fatal("candidate failure reported success")
	}
}
