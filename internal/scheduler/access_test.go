package scheduler

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func (f *healthFixture) tenant(mode *store.TenantModeConfig, pools ...string) string {
	f.t.Helper()
	var bindings []store.TenantPoolInput
	for _, id := range pools {
		bindings = append(bindings, store.TenantPoolInput{PoolID: id})
	}
	id, err := f.st.CreateTenant(store.TenantInput{
		Name: store.NewID("t"), Username: store.NewID("u"), Password: "password-123", MaxDevices: 10, Pools: bindings, Mode: mode,
	}, "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *healthFixture) device(tenantID string) (string, chan hub.ServerMessage) {
	f.t.Helper()
	dev, _, _, err := f.st.BindDevice(tenantID, "d", "", "", "", store.AppInfo{})
	if err != nil {
		f.t.Fatal(err)
	}
	raw, ch := make(chan hub.ServerMessage, 32), make(chan hub.ServerMessage, 256)
	conn := f.h.Register(dev.ID, raw, nil, func() {})
	var done sync.WaitGroup
	done.Go(func() {
		for {
			select {
			case <-f.t.Context().Done():
				return
			case m := <-raw:
				// A computer that is hosting follows its account by itself.
				if m.Type == "grant_changed" || m.Type == "grants_updated" {
					f.resume(dev.ID, conn)
				}
				ch <- m
			}
		}
	})
	f.t.Cleanup(done.Wait)
	return dev.ID, ch
}

// resume takes the grant that the device has, as its client does after a
// change, and reports whether its tokens were sent.
func (f *healthFixture) resume(id string, conn uint64) bool {
	g, valid, err := f.st.CheckActiveGrantValid(id)
	s := f.h.Current(id)
	if err != nil || g == nil || !valid || s.Activated && s.GrantID == g.ID && s.Seq == g.DeviceSeq {
		return false
	}
	f.h.EnableChanges(id, conn)
	return f.h.Activate(id, conn, hub.ServerMessage{Type: "activated", GrantID: g.ID, DeviceSeq: g.DeviceSeq}) && f.coord.PushCurrentStateToDevice(id)
}

// settle waits until the device hosts the grant that it has.
func (f *healthFixture) settle(ids ...string) {
	f.t.Helper()
	for _, id := range ids {
		for end := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
			g, _, err := f.st.CheckActiveGrantValid(id)
			if s := f.h.Current(id); err == nil && g != nil && s.Activated && s.GrantID == g.ID && s.Seq == g.DeviceSeq {
				break
			}
			if time.Now().After(end) {
				f.t.Fatal("the device did not follow", err)
			}
		}
	}
}

// host is what a click on the start button does, unless the device is hosting
// already. Then its account is only checked again.
func (f *healthFixture) host(id string) (bool, error) {
	f.t.Helper()
	s := f.h.Current(id)
	if s.Activated {
		return f.coord.EnsureTenantDeviceAutoGrant(f.t.Context(), id)
	}
	d, err := f.st.DispatchState(id)
	if err != nil {
		return false, err
	}
	if err := f.coord.Allocate(f.t.Context(), id, s.ID, d.Seq, ""); err != nil {
		return false, err
	}
	// It may have heard of the grant already.
	return f.resume(id, s.ID) || f.h.IsOnline(id), nil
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
		pushed, err := f.host(d.id)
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
	if pushed, _ := f.host(d1); pushed {
		t.Fatal("second ensure should be a no-op")
	}
	// Near expiry the grant is renewed.
	f.advance(24 * 24 * time.Hour)
	f.coord.RenewAutoGrants(ctx)
	if g, _, _ := f.st.CheckActiveGrantValid(d1); g == nil || g.EndsAt-f.clock().Unix() < 29*86400 {
		t.Fatalf("auto grant not renewed: %+v", g)
	}

	f.coord.RunTick(ctx) // b has a current token
	f.settle(d1, d2)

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

func TestSingleModeRentalIsNeverStolen(t *testing.T) {
	f := newHealthFixture(t)
	ctx := context.Background()
	acc := f.account("single-b", "cg-b", store.GrantLease, "pro")
	tenant := f.tenant(&store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: acc})
	d1, ch1 := f.device(tenant)
	d2, _ := f.device(tenant)
	if pushed, err := f.host(d1); err != nil || !pushed {
		t.Fatalf("rental auto grant: %v %v", pushed, err)
	}
	if m := waitPush(t, ch1, acc); m.Mode != store.GrantShare || m.RefreshToken != vault.PlaceholderRefreshToken {
		t.Fatalf("expected the AT with a placeholder RT: %+v", m)
	}
	if pushed, err := f.host(d2); err != nil || pushed || activeAccount(t, f.st, d2) != "" {
		t.Fatalf("second device must not take the account: %v %v", pushed, err)
	}
	// It moves on once the first computer stops, and the first one does not
	// take it back by itself.
	if err := f.st.StopDispatch(d1); err != nil {
		t.Fatal(err)
	}
	if pushed, err := f.host(d2); err != nil || !pushed || activeAccount(t, f.st, d2) != acc {
		t.Fatalf("freed account was not given to the next device: %v %v", pushed, err)
	}
	if pushed, err := f.coord.EnsureTenantDeviceAutoGrant(ctx, d1); err != nil || pushed || activeAccount(t, f.st, d1) != "" {
		t.Fatalf("stopped device took the account back: %v %v", pushed, err)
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

	if pushed, err := f.host(dev); err != nil || !pushed {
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
	f.host(dev)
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
	f.host(dev)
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
	snap, _ := f.st.BuildSnapshot("platform", "", nil)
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
	snap, _ = f.st.BuildSnapshot("platform", "", nil)
	if snap.Summary.PendingSwapRequests != 1 || snap.SwapRequests[0].Status != store.SwapPending || !strings.Contains(snap.SwapRequests[0].ProbeDetail, "上限") {
		t.Fatalf("limit fallback: %+v", snap.SwapRequests)
	}
	if ta, _ = f.st.GetTenantAccess(tenant); ta.CurrentAccountID != second {
		t.Fatal("over the limit the account must not change")
	}
	// Tenants only see sanitized outcomes.
	tsnap, _ := f.st.BuildSnapshot("tenant", tenant, nil)
	for _, r := range tsnap.SwapRequests {
		if r.ProbeHealthCode != "" || r.ProbeDetail != "" || r.ProbeLevel != "" {
			t.Fatalf("tenant view leaked diagnostics: %+v", r)
		}
	}
	if len(tsnap.Accounts) != 1 || tsnap.Accounts[0].ID != second || len(tsnap.Pools) != 0 {
		t.Fatalf("managed tenant must only see its current account: %+v", tsnap.Accounts)
	}
}

func TestReviewRegressionsModeTransitionsPoolExpiryAndVoluntaryReturn(t *testing.T) {
	f := newHealthFixture(t)
	ctx := context.Background()

	// 1. single -> pool_managed must bind grants to pool expiry (both different-account and same-account).
	x := f.account("single-x", "cg-x", store.GrantShare, "plus")
	y := f.account("managed-y", "cg-y", store.GrantShare, "plus")
	pY := f.pool(y)
	t1 := f.tenant(&store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: x})
	dev1, ch1 := f.device(t1)
	if ok, err := f.host(dev1); err != nil || !ok {
		t.Fatalf("single auto grant: ok=%v err=%v", ok, err)
	}
	waitPush(t, ch1, x)
	drain(ch1)

	expShort := f.clock().Add(2 * time.Hour).Unix()
	if _, err := f.st.UpdateTenantWithSync(t1, store.TenantInput{
		Name: "T1-Managed", Status: "active", MaxDevices: 5,
		Pools: []store.TenantPoolInput{{PoolID: pY, ExpiresAt: expShort}},
		Mode:  managedConfig(store.SwapPolicyManual, 3, false),
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := f.coord.ExpireGrants(); err != nil {
		t.Fatal(err)
	}
	// Its account is gone, so the device has to start again.
	if ok, err := f.host(dev1); err != nil || !ok {
		t.Fatal(ok, err)
	}
	waitPush(t, ch1, y)
	open, _ := f.st.ListDeviceOpenGrants(dev1)
	if len(open) != 1 || open[0].AccountID != y || !open[0].ViaPool || !open[0].FollowPoolExpiry || open[0].EndsAt != expShort {
		t.Fatalf("managed grant after single->managed must follow pool expiry: %+v", open)
	}

	// Same-account case: single on x -> pool_managed whose pool contains x.
	pX := f.pool(x)
	t2 := f.tenant(&store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: x})
	dev2, _ := f.device(t2)
	_, _ = f.host(dev2)
	if _, err := f.st.UpdateTenantWithSync(t2, store.TenantInput{
		Name: "T2-ManagedSame", Status: "active", MaxDevices: 5,
		Pools: []store.TenantPoolInput{{PoolID: pX, ExpiresAt: expShort}},
		Mode:  managedConfig(store.SwapPolicyManual, 3, false),
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	f.coord.SyncTenantDevices(ctx, t2)
	open2, _ := f.st.ListDeviceOpenGrants(dev2)
	if len(open2) != 1 || !open2[0].ViaPool || !open2[0].FollowPoolExpiry || open2[0].EndsAt != expShort {
		t.Fatalf("same-account single->managed must bind to pool expiry: %+v", open2)
	}

	// 2. single -> pool_free without covering pool must retire the old direct grant via ExpireGrants.
	t3 := f.tenant(&store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: x})
	dev3, _ := f.device(t3)
	_, _ = f.host(dev3)
	if _, err := f.st.UpdateTenantWithSync(t3, store.TenantInput{
		Name: "T3-Free", Status: "active", MaxDevices: 5,
		Pools: []store.TenantPoolInput{{PoolID: pY, ExpiresAt: 0}},
		Mode:  &store.TenantModeConfig{AccessMode: store.AccessPoolFree},
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := f.coord.ExpireGrants(); err != nil {
		t.Fatal(err)
	}
	if g, valid, _ := f.st.CheckActiveGrantValid(dev3); g != nil && valid {
		t.Fatalf("single->pool_free must retire uncovered direct grant: %+v", g)
	}

	// 3. pool_managed with P1 (expiring) + P2 (permanent): when P1 expires, RunTick auto-rebinds to P2!
	z := f.account("managed-z", "cg-z", store.GrantShare, "plus")
	pZ := f.pool(z)
	if _, err := f.st.UpdateTenantWithSync(t1, store.TenantInput{
		Name: "T1-Managed", Status: "active", MaxDevices: 5,
		Pools: []store.TenantPoolInput{
			{PoolID: pY, ExpiresAt: expShort},
			{PoolID: pZ, ExpiresAt: 0},
		},
		Mode: managedConfig(store.SwapPolicyManual, 3, false),
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	drain(ch1)
	f.advance(3 * time.Hour)
	f.coord.RunTick(ctx)
	if ok, err := f.host(dev1); err != nil || !ok {
		t.Fatal(ok, err)
	}
	waitPush(t, ch1, z)
	ta1, _ := f.st.GetTenantAccess(t1)
	if ta1.CurrentAccountID != z {
		t.Fatalf("expired P1 must auto-rebind managed tenant to P2: %+v", ta1)
	}

	// 4. Voluntary return of a Mode B lease on the still-current account must NOT immediately re-lease it.
	bAcc := f.account("lease-b", "cg-b", store.GrantLease, "plus")
	tB := f.tenant(&store.TenantModeConfig{AccessMode: store.AccessSingle, SingleAccountID: bAcc})
	devB, chB := f.device(tB)
	leaseTo(t, f.coord, bAcc, devB, store.GrantTerm{Minutes: 600, ForceDirect: true})
	f.resume(devB, f.h.Current(devB).ID)
	waitPush(t, chB, bAcc)
	gB, _, _ := f.st.CheckActiveGrantValid(devB)
	accB, _, err := f.st.GetAccountTokens(bAcc)
	if err != nil {
		t.Fatal(err)
	}
	retBundle := vault.TokenBundle{AuthMode: "chatgpt", AccessToken: "at-returned", RefreshToken: "rt-voluntary-returned", ChatGPTAccountID: accB.ChatGPTAccountID}
	nextGen, err := f.st.StageLeaseReturnUpload(gB.ID, bAcc, devB, accB.Generation, retBundle, accB.ChatGPTAccountID, accB.ChatGPTUserID, accB.ATExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.ConfirmLeaseReturnWipe(gB.ID, bAcc, devB, nextGen, true); err != nil {
		t.Fatal(err)
	}
	f.coord.AfterSessionReturn(ctx, devB, bAcc, f.h.Current(devB).ID)
	if gAfter, _, _ := f.st.CheckActiveGrantValid(devB); gAfter != nil {
		t.Fatalf("voluntary return of current account must not re-lease: %+v", gAfter)
	}

	// 5. Concurrent ApproveSwap / RejectSwap on the same pending request allows only one winner.
	a1 := f.account("race-1", "cg-r1", store.GrantShare, "plus")
	a2 := f.account("race-2", "cg-r2", store.GrantShare, "plus")
	pRace := f.pool(a1, a2)
	tRace := f.tenant(managedConfig(store.SwapPolicyManual, 3, false), pRace)
	devR, _ := f.device(tRace)
	_, _ = f.host(devR)
	swOut, err := f.coord.RequestSwap(ctx, tRace, devR, store.SwapSourcePortal, "test")
	if err != nil || swOut.Status != store.SwapPending {
		t.Fatalf("create pending swap: %+v %v", swOut, err)
	}
	errCh := make(chan error, 2)
	go func() { _, e := f.coord.ApproveSwap(ctx, swOut.RequestID, "", "ok", "platform"); errCh <- e }()
	go func() { errCh <- f.coord.RejectSwap(swOut.RequestID, "no", "platform") }()
	e1, e2 := <-errCh, <-errCh
	if (e1 == nil) == (e2 == nil) {
		t.Fatalf("expected exactly one winner between Approve and Reject: e1=%v e2=%v", e1, e2)
	}
}

func TestExclusiveSkipsLegacyDispatchAndSwap(t *testing.T) {
	f := newHealthFixture(t)
	tenant := f.tenant(nil)
	if err := f.st.UpdateTenant(tenant, store.TenantInput{Name: "personal", MaxDevices: 3, UserKind: store.UserKindExclusive}, "platform"); err != nil {
		t.Fatal(err)
	}
	dev, ch := f.device(tenant)
	if pushed, err := f.coord.EnsureTenantDeviceAutoGrant(t.Context(), dev); err != nil || pushed {
		t.Fatal(pushed, err)
	}
	f.coord.SyncTenantDevices(t.Context(), tenant)
	if _, err := f.coord.RequestSwap(t.Context(), tenant, dev, store.SwapSourcePortal, ""); err != ErrSwapUnsupported {
		t.Fatal(err)
	}
	if activeAccount(t, f.st, dev) != "" || len(ch) > 0 {
		t.Fatal("unexpected dispatch")
	}
}

func TestExclusiveExpiryScanPrefersAvailableCard(t *testing.T) {
	f := newHealthFixture(t)
	s := f.st
	tenant := f.tenant(nil)
	if err := s.UpdateTenant(tenant, store.TenantInput{Name: "expiry", UserKind: store.UserKindExclusive, MaxDevices: 1}, "platform"); err != nil {
		t.Fatal(err)
	}
	f.device(tenant)
	sample := func(id string, used float64) {
		t.Helper()
		a, err := s.Exclusive(id)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := s.SaveExclusiveQuota(a, "pro", store.QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 604800, PrimaryUsedPercent: used}, "", false)
		if !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	add := func(name string, days int64) string {
		t.Helper()
		email := name + "@example.test"
		id, err := s.CreateExclusive(store.ExclusiveInput{Email: email, Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", ValidDays: days}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		if err = s.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{
			Email: email, PlanType: "pro", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: f.clock().Add(72 * time.Hour).Unix(),
			Bundle: vault.TokenBundle{AccessToken: "at-" + id, RefreshToken: "rt-" + id, ChatGPTAccountID: id}, SourceKind: "login", Actor: "platform",
		}); err != nil {
			t.Fatal(err)
		}
		sample(id, 0)
		if err = s.AssignExclusive(id, tenant, "platform"); err != nil {
			t.Fatal(err)
		}
		return id
	}
	add("first", 1)
	b, c := add("second", 2), add("third", 3)
	if err := s.SetExclusiveAutoSwitch(tenant, true, "tenant"); err != nil {
		t.Fatal(err)
	}
	// Automatic switching does not make every card due sooner.
	for after, want := range map[time.Duration]int{9 * time.Minute: 0, 10 * time.Minute: 3} {
		s.SetClock(func() time.Time { return f.clock().Add(after) })
		if ids, err := s.ExclusiveDue(60, 600); err != nil || len(ids) != want {
			t.Fatal(after, ids, err)
		}
	}
	s.SetClock(f.clock)
	f.advance(24 * time.Hour)
	sample(b, 100)
	sample(c, 0)
	f.coord.runExpiryPass(t.Context())
	state, err := s.BuildSnapshot("tenant", tenant, nil)
	if err != nil || state.Devices[0].ExclusiveCurrentID != c {
		t.Fatal(state.Devices, err)
	}
}
