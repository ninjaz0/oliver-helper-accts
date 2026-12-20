package scheduler

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func (f *healthFixture) tenant(mode *store.TenantModeConfig, pools ...string) string {
	f.t.Helper()
	id, err := f.st.CreateTenant(store.TenantInput{
		Name: store.NewID("t"), Username: store.NewID("u"), Password: "password-123", MaxDevices: 10, PoolIDs: pools, Mode: mode,
	}, "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *healthFixture) device(tenantID string) (string, chan hub.ServerMessage) {
	f.t.Helper()
	code, _, err := f.st.CreateEnrollmentCode(tenantID, "", "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	dev, _, err := f.st.RegisterDevice(code, "d", "", "", "", store.AppInfo{}, store.NewID("fp"))
	if err != nil {
		f.t.Fatal(err)
	}
	ch := make(chan hub.ServerMessage, 32)
	f.h.Register(dev.ID, ch, func() {})
	return dev.ID, ch
}

func (f *healthFixture) pool(ids ...string) string {
	f.t.Helper()
	id, err := f.st.CreatePool(store.NewID("p"), "", ids, "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func waitPush(t *testing.T, ch chan hub.ServerMessage, accountID string) hub.ServerMessage {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case m := <-ch:
			if m.Type == "token_push" && m.AccountID == accountID {
				return m
			}
		case <-deadline:
			t.Fatalf("no token_push for %s", accountID)
		}
	}
}

func drain(ch chan hub.ServerMessage) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func activeAccount(t *testing.T, st *store.Store, deviceID string) string {
	t.Helper()
	g, _, err := st.CheckActiveGrantValid(deviceID)
	if err != nil {
		t.Fatal(err)
	}
	if g == nil {
		return ""
	}
	return g.AccountID
}

func TestSingleModeAutoDispatchAndAccountChange(t *testing.T) {
	f := newHealthFixture(t)
	ctx := context.Background()
	a := f.account("single-a", "cg-a", store.GrantShare, "plus")
	b := f.account("single-b", "cg-b", store.GrantShare, "plus")
	// The single account does not need to be in any pool.
	tenant := f.tenant(&store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: a})
	d1, ch1 := f.device(tenant)
	d2, ch2 := f.device(tenant)
	for _, d := range []struct {
		id string
		ch chan hub.ServerMessage
	}{{d1, ch1}, {d2, ch2}} {
		pushed, err := f.coord.EnsureTenantDeviceAutoGrant(ctx, d.id)
		if err != nil || !pushed {
			t.Fatalf("single auto grant: pushed=%v err=%v", pushed, err)
		}
		if m := waitPush(t, d.ch, a); m.RefreshToken != vault.PlaceholderRefreshToken {
			t.Fatal("Mode A auto grant leaked the RT")
		}
		g, _, _ := f.st.CheckActiveGrantValid(d.id)
		if left := g.EndsAt - f.clock().Unix(); left < 29*86400 {
			t.Fatalf("long-lived tenant should get a 30 day grant, got %ds", left)
		}
	}
	// Idempotent on reconnect.
	if pushed, _ := f.coord.EnsureTenantDeviceAutoGrant(ctx, d1); pushed {
		t.Fatal("second ensure should be a no-op")
	}
	// Near expiry the grant is renewed.
	f.advance(24 * 24 * time.Hour)
	f.coord.RenewAutoGrants(ctx)
	if g, _, _ := f.st.CheckActiveGrantValid(d1); g == nil || g.EndsAt-f.clock().Unix() < 29*86400 {
		t.Fatalf("auto grant not renewed: %+v", g)
	}

	// Changing the single account moves every device over.
	if err := f.st.UpdateTenant(tenant, store.TenantInput{Name: "renamed", MaxDevices: 10, Status: "active",
		Mode: &store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: b}}, "platform"); err != nil {
		t.Fatal(err)
	}
	drain(ch1)
	drain(ch2)
	f.coord.SyncTenantDevices(ctx, tenant)
	waitPush(t, ch1, b)
	waitPush(t, ch2, b)
	if activeAccount(t, f.st, d1) != b || activeAccount(t, f.st, d2) != b {
		t.Fatal("devices still on the old single account")
	}
	if acc, _ := f.st.GetAccount(a); acc.Mode != store.ModeIdle {
		t.Fatalf("old account should be idle: %s", acc.Mode)
	}
}

func TestSingleModeLeaseIsNeverStolen(t *testing.T) {
	f := newHealthFixture(t)
	ctx := context.Background()
	acc := f.account("single-b", "cg-b", store.GrantLease, "pro")
	tenant := f.tenant(&store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: acc})
	d1, ch1 := f.device(tenant)
	d2, _ := f.device(tenant)
	if pushed, err := f.coord.EnsureTenantDeviceAutoGrant(ctx, d1); err != nil || !pushed {
		t.Fatalf("lease auto grant: %v %v", pushed, err)
	}
	if m := waitPush(t, ch1, acc); m.Mode != store.GrantLease || m.RefreshToken == vault.PlaceholderRefreshToken {
		t.Fatalf("expected a real lease push: %+v", m)
	}
	if pushed, err := f.coord.EnsureTenantDeviceAutoGrant(ctx, d2); err != nil || pushed || activeAccount(t, f.st, d2) != "" {
		t.Fatalf("second device must not take the lease: %v %v", pushed, err)
	}
}

func managedConfig(policy string, limit int, silent bool, triggers ...string) *store.TenantModeConfig {
	if triggers == nil {
		triggers = strings.Split(store.DefaultSwapTriggers, ",")
	}
	return &store.TenantModeConfig{AccessMode: store.AccessPoolManaged, SwapPolicy: policy, SwapDailyLimit: limit, SwapSilentAuto: silent, SwapAutoTriggers: triggers}
}

func TestManagedModeAutoAssignAutoSwapAndDailyLimit(t *testing.T) {
	f := newHealthFixture(t)
	ctx := context.Background()
	a := f.account("m-a", "cg-a", store.GrantShare, "plus")
	b := f.account("m-b", "cg-b", store.GrantShare, "plus")
	c := f.account("m-c", "cg-c", store.GrantShare, "plus")
	pool := f.pool(a, b, c)
	tenant := f.tenant(managedConfig(store.SwapPolicyAuto, 1, false), pool)
	dev, ch := f.device(tenant)

	if pushed, err := f.coord.EnsureTenantDeviceAutoGrant(ctx, dev); err != nil || !pushed {
		t.Fatalf("managed auto assign: %v %v", pushed, err)
	}
	ta, _ := f.st.GetTenantAccess(tenant)
	first := ta.CurrentAccountID
	if first == "" || activeAccount(t, f.st, dev) != first {
		t.Fatalf("current account not dispatched: %+v", ta)
	}
	waitPush(t, ch, first)

	// Healthy account: an auto policy still files a request for the admin.
	out, err := f.coord.RequestSwap(ctx, tenant, dev, store.SwapSourceClient, "慢")
	if err != nil || out.Status != store.SwapPending || out.AutoSwapped {
		t.Fatalf("healthy account should go to review: %+v %v", out, err)
	}
	if dup, _ := f.coord.RequestSwap(ctx, tenant, dev, store.SwapSourcePortal, ""); !dup.Duplicate || dup.Status != store.SwapPending {
		t.Fatalf("duplicate request should return the pending one: %+v", dup)
	}
	if err := f.coord.RejectSwap(out.RequestID, "账号正常", "platform"); err != nil {
		t.Fatal(err)
	}

	// Banned current account: swapped automatically and pushed.
	f.set(jsonStatus(402, `{"detail":{"code":"deactivated_workspace"}}`), nil, nil)
	out, err = f.coord.RequestSwap(ctx, tenant, dev, store.SwapSourceClient, "无法使用")
	if err != nil || out.Status != store.SwapAutoApproved || !out.AutoSwapped || out.NewAccountID == first {
		t.Fatalf("auto swap: %+v %v", out, err)
	}
	waitPush(t, ch, out.NewAccountID)
	if activeAccount(t, f.st, dev) != out.NewAccountID {
		t.Fatal("device not moved to the new account")
	}
	second := out.NewAccountID

	// Daily limit reached: falls back to admin review.
	f.set(func(w http.ResponseWriter, r *http.Request) {
		jsonStatus(401, `{"error":{"code":"token_invalidated"}}`)(w, r)
	}, nil, nil)
	out, err = f.coord.RequestSwap(ctx, tenant, dev, store.SwapSourcePortal, "")
	if err != nil || out.Status != store.SwapPending {
		t.Fatalf("over the daily limit should be pending: %+v %v", out, err)
	}
	req, _ := f.st.GetSwapRequest(out.RequestID)
	if !strings.Contains(req.ProbeDetail, "已达每日自动换号上限") || req.ProbeHealthStatus != store.HealthAuthInvalid || req.ProbeLevel == "" {
		t.Fatalf("pending request lacks probe detail: %+v", req)
	}

	// Admin approves with an explicit target.
	var target string
	for _, id := range []string{a, b, c} {
		if id != first && id != second {
			target = id
		}
	}
	f.set(usageOK("plus", 1), nil, nil)
	ap, err := f.coord.ApproveSwap(ctx, out.RequestID, target, "ok", "platform")
	if err != nil || ap.NewAccountID != target {
		t.Fatalf("approve: %+v %v", ap, err)
	}
	waitPush(t, ch, target)
	if r, _ := f.st.GetSwapRequest(out.RequestID); r.Status != store.SwapApproved || r.NewAccountID != target || r.ReviewedBy != "platform" {
		t.Fatalf("approved record: %+v", r)
	}
	if _, err := f.coord.ApproveSwap(ctx, out.RequestID, "", "", "platform"); err == nil {
		t.Fatal("a resolved request cannot be approved twice")
	}
}

func TestManagedSwapWithoutCandidateStaysPending(t *testing.T) {
	f := newHealthFixture(t)
	ctx := context.Background()
	a := f.account("solo", "cg-a", store.GrantShare, "plus")
	tenant := f.tenant(managedConfig(store.SwapPolicyAuto, 0, false), f.pool(a))
	dev, _ := f.device(tenant)
	f.coord.EnsureTenantDeviceAutoGrant(ctx, dev)
	f.set(jsonStatus(402, `{"detail":{"code":"deactivated_workspace"}}`), nil, nil)
	out, err := f.coord.RequestSwap(ctx, tenant, dev, store.SwapSourcePortal, "")
	if err != nil || out.Status != store.SwapPending {
		t.Fatalf("no candidate: %+v %v", out, err)
	}
	if r, _ := f.st.GetSwapRequest(out.RequestID); !strings.Contains(r.ProbeDetail, "池内暂无可用备选账号") {
		t.Fatalf("detail: %+v", r)
	}
	if _, err := f.coord.RequestSwap(ctx, f.tenant(nil), "", store.SwapSourcePortal, ""); err == nil {
		t.Fatal("pool_free tenants cannot request swaps")
	}
}

func TestManagedSilentSwapAndLimitFallback(t *testing.T) {
	f := newHealthFixture(t)
	ctx := context.Background()
	a := f.account("s-a", "cg-a", store.GrantShare, "plus")
	b := f.account("s-b", "cg-b", store.GrantShare, "plus")
	pool := f.pool(a, b)
	tenant := f.tenant(managedConfig(store.SwapPolicyManual, 1, true), pool)
	dev, ch := f.device(tenant)
	f.coord.EnsureTenantDeviceAutoGrant(ctx, dev)
	ta, _ := f.st.GetTenantAccess(tenant)
	first := ta.CurrentAccountID

	// A background usage check finds the current account invalid.
	f.set(jsonStatus(401, `{"error":{"code":"token_invalidated"}}`), nil, nil)
	if _, err := f.coord.CheckAccountUsage(ctx, first); err == nil {
		t.Fatal("expected usage failure")
	}
	ta, _ = f.st.GetTenantAccess(tenant)
	if ta.CurrentAccountID == first || ta.CurrentAccountID == "" {
		t.Fatalf("silent swap did not run: %+v", ta)
	}
	waitPush(t, ch, ta.CurrentAccountID)
	snap, _ := f.st.BuildSnapshot("platform", "", "", nil)
	if len(snap.SwapRequests) != 1 || snap.SwapRequests[0].TriggerSource != store.SwapSourceSilent || snap.SwapRequests[0].Status != store.SwapAutoApproved {
		t.Fatalf("silent swap record: %+v", snap.SwapRequests)
	}

	// The second failure exceeds the daily limit: one pending request, no spam.
	second := ta.CurrentAccountID
	if _, err := f.st.ApplyAccountHealth(store.HealthUpdate{AccountID: second, Status: store.HealthBanned, Code: "account_banned"}); err != nil {
		t.Fatal(err)
	}
	f.coord.RunSilentSwapPass(ctx)
	f.coord.RunSilentSwapPass(ctx)
	snap, _ = f.st.BuildSnapshot("platform", "", "", nil)
	if snap.Summary.PendingSwapRequests != 1 || snap.SwapRequests[0].Status != store.SwapPending || !strings.Contains(snap.SwapRequests[0].ProbeDetail, "上限") {
		t.Fatalf("limit fallback: %+v", snap.SwapRequests)
	}
	if ta, _ = f.st.GetTenantAccess(tenant); ta.CurrentAccountID != second {
		t.Fatal("over the limit the account must not change")
	}
	// Tenants only see sanitized outcomes.
	tsnap, _ := f.st.BuildSnapshot("tenant", tenant, "", nil)
	for _, r := range tsnap.SwapRequests {
		if r.ProbeHealthCode != "" || r.ProbeDetail != "" || r.ProbeLevel != "" {
			t.Fatalf("tenant view leaked diagnostics: %+v", r)
		}
	}
	if len(tsnap.Accounts) != 1 || tsnap.Accounts[0].ID != second || len(tsnap.Pools) != 0 {
		t.Fatalf("managed tenant must only see its current account: %+v", tsnap.Accounts)
	}
}
