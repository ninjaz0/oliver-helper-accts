package scheduler

import (
	"context"
	"errors"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Exercise the same persisted policy checks used by the server.
func (f *healthFixture) allocation(tenant, scope, target string, limit int64) {
	f.t.Helper()
	in := store.BudgetInput{TenantID: tenant, Scope: scope, TargetID: target, State: "enforce", BudgetPolicy: store.BudgetPolicy{Mode: "tokens", Tokens: limit, Period: "once"}}
	rules, err := f.st.Budgets(tenant)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, b := range rules {
		if b.Scope == scope && b.TargetID == target {
			in.Version = b.Version
		}
	}
	if limit < 0 {
		in.State = "off"
		in.Tokens = 0
	}
	if _, err := f.st.ChangeBudget(in, "platform"); err != nil {
		f.t.Fatal(err)
	}
	f.syncAllowances()
}
func (f *healthFixture) syncAllowances() {
	f.t.Helper()
	list, err := f.st.BudgetWindows()
	if err != nil {
		f.t.Fatal(err)
	}
	if err = f.st.ApplyBudgetTotals(list, make([]budget.Total, len(list)), "test", f.clock().Unix(), nil); err != nil {
		f.t.Fatal(err)
	}
}
func (f *healthFixture) eligible(dev string) {
	f.t.Helper()
	if err := f.st.BudgetCapability(dev, true); err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.BudgetDeviceReport(dev, "active"); err != nil {
		f.t.Fatal(err)
	}
}

func current(t *testing.T, st *store.Store, tenant string) string {
	t.Helper()
	ta, err := st.GetTenantAccess(tenant)
	if err != nil {
		t.Fatal(err)
	}
	return ta.CurrentAccountID
}

func (f *healthFixture) mark(id, status, code string, reset int64) {
	f.t.Helper()
	if _, err := f.st.ApplyAccountHealth(store.HealthUpdate{AccountID: id, Status: status, Code: code, ResetAt: reset}); err != nil {
		f.t.Fatal(err)
	}
}

func TestBudgetPoolPicksPlusInsideEnforcedPoolOnly(t *testing.T) {
	f := newHealthFixture(t)

	ctx := context.Background()
	other := f.account("other-plus", "cg-o", store.GrantShare, "plus")
	pro := f.account("in-pro", "cg-p", store.GrantShare, "pro")
	plusBusy := f.account("in-plus-a", "cg-a", store.GrantShare, "plus")
	plusFree := f.account("in-plus-b", "cg-b", store.GrantShare, "plus")
	lease := f.account("only-b", "cg-lease", store.GrantLease, "plus")
	_ = f.st.SaveAccountQuota(lease, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000})
	p1, p2 := f.pool(other), f.pool(pro, plusBusy, plusFree, lease)
	tenant := f.tenant(managedConfig(store.SwapPolicyManual, 3, false), p1, p2)
	f.allocation(tenant, "pool", p2, 100)
	// plusBusy has less quota left than plusFree.
	_ = f.st.SaveAccountQuota(plusBusy, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 80})
	_ = f.st.SaveAccountQuota(plusFree, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 10})
	_ = f.st.SaveAccountQuota(pro, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 0})
	dev, ch := f.device(tenant)
	f.eligible(dev)
	if _, err := f.coord.EnsureTenantDeviceAutoGrant(ctx, dev); err != nil {
		t.Fatal(err)
	}
	if got := current(t, f.st, tenant); got != plusFree {
		t.Fatalf("expected the emptier Plus in the enforced pool, got %s", got)
	}
	waitPush(t, ch, plusFree)

	if err := f.st.SetTenantCurrentAccount(tenant, plusFree, lease, "platform"); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("selected a lease: %v", err)
	}
	// No path may move the tenant outside the enforced pool.
	if err := f.st.SetTenantCurrentAccount(tenant, plusFree, other, "platform"); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("manual move outside the enforced pool: %v", err)
	}
	req, err := f.st.CreateSwapRequest(store.SwapRequest{TenantID: tenant, OldAccountID: plusFree, TriggerSource: store.SwapSourcePortal})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.coord.ApproveSwap(ctx, req.ID, other, "", "platform"); err == nil {
		t.Fatal("approval outside the enforced pool must fail")
	}
	// A used-up account budget is excluded from approvals too.
	f.allocation(tenant, "account", plusBusy, 0)
	if _, err := f.coord.ApproveSwap(ctx, req.ID, plusBusy, "", "platform"); !errors.Is(err, store.ErrAccountBudget) {
		t.Fatalf("approval to a used-up account: %v", err)
	}
	ap, err := f.coord.ApproveSwap(ctx, req.ID, "", "", "platform")
	if err != nil || ap.NewAccountID != pro {
		t.Fatalf("auto-picked approval should stay in the pool: %+v %v", ap, err)
	}

	// Removing the rule restores the legacy behavior.
	f.allocation(tenant, "pool", p2, -1)
	if ok, _ := f.st.HasValidPoolForAccount(tenant, other); !ok {
		t.Fatal("without a rule every valid pool covers the account")
	}
}

func TestBudgetSwapBanExhaustionAccountBudgetWaitAndResume(t *testing.T) {
	f := newHealthFixture(t)

	ctx := context.Background()
	a := f.account("a", "cg-a", store.GrantShare, "plus")
	b := f.account("b", "cg-b", store.GrantShare, "plus")
	pro := f.account("pro", "cg-p", store.GrantShare, "pro")
	pool := f.pool(a, b, pro)
	// Manual policy, no silent auto and a daily limit of 1: budget swaps must
	// not depend on or consume any of them.
	tenant := f.tenant(managedConfig(store.SwapPolicyManual, 1, false), pool)
	f.allocation(tenant, "pool", pool, 100)
	_ = f.st.SaveAccountQuota(a, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 5})
	_ = f.st.SaveAccountQuota(b, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 20})
	d1, ch1 := f.device(tenant)
	d2, ch2 := f.device(tenant)
	f.eligible(d1)
	f.eligible(d2)
	_ = f.st.SaveAccountQuota(pro, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000})
	for _, d := range []string{d1, d2} {
		if _, err := f.coord.EnsureTenantDeviceAutoGrant(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	first := current(t, f.st, tenant)
	if first != a {
		t.Fatalf("expected Plus a first, got %s", first)
	}
	drain(ch1)
	drain(ch2)

	// Confirmed ban: same-pool Plus replacement, both devices follow.
	f.mark(a, store.HealthBanned, "account_deactivated", 0)
	f.coord.RunSilentSwapPass(ctx)
	if got := current(t, f.st, tenant); got != b {
		t.Fatalf("ban should swap to Plus b, got %s", got)
	}
	waitPush(t, ch1, b)
	waitPush(t, ch2, b)
	if activeAccount(t, f.st, d1) != b || activeAccount(t, f.st, d2) != b {
		t.Fatal("devices did not converge on the new account")
	}
	if n, _ := f.st.CountAutoSwaps(tenant); n != 0 {
		t.Fatalf("budget swaps must not consume the automatic allowance: %d", n)
	}

	// A plain 429 is only a review signal.
	f.mark(b, store.HealthRateLimited, "http_429", f.clock().Unix()+600)
	f.coord.RunBudgetSwapPass(ctx)
	f.coord.RunSilentSwapPass(ctx)
	if got := current(t, f.st, tenant); got != b {
		t.Fatalf("plain 429 must not swap, got %s", got)
	}

	// A real window exhaustion swaps to the Pro fallback.
	f.mark(b, store.HealthRateLimited, "usage_limit_reached", f.clock().Unix()+1800)
	f.coord.RunBudgetSwapPass(ctx)
	if got := current(t, f.st, tenant); got != pro {
		t.Fatalf("exhaustion should swap to Pro, got %s", got)
	}
	waitPush(t, ch1, pro)

	// Repeated notifications for the same fault swap only once.
	f.coord.RunBudgetSwapPass(ctx)
	if got := current(t, f.st, tenant); got != pro {
		t.Fatalf("repeat pass moved again: %s", got)
	}

	// The personal account budget on Pro runs out: nothing else is usable.
	f.allocation(tenant, "account", pro, 0)
	f.coord.RunBudgetSwapPass(ctx)
	if got := current(t, f.st, tenant); got != "" {
		t.Fatalf("without candidates the tenant should wait, got %s", got)
	}
	if w, err := f.st.BudgetWaiting(tenant); err != nil || !w {
		t.Fatalf("waiting state: %v %v", w, err)
	}
	// Device dispatch while waiting never re-issues the used-up account.
	if _, err := f.coord.EnsureTenantDeviceAutoGrant(ctx, d1); err != nil {
		t.Fatal(err)
	}
	if got := current(t, f.st, tenant); got != "" {
		t.Fatalf("dispatch picked during wait: %s", got)
	}
	if n, _ := f.st.CountAutoSwaps(tenant); n != 0 {
		t.Fatalf("allowance consumed: %d", n)
	}
	snap, _ := f.st.BuildSnapshot("platform", "", "", nil)
	for _, r := range snap.SwapRequests {
		if r.Status == store.SwapPending {
			t.Fatal("waiting must not create a pending request")
		}
	}

	// b really recovers: the pass resumes the tenant on it.
	f.advance(31 * 60 * 1e9)
	if _, err := f.st.RecoverExpiredRateLimits(); err != nil {
		t.Fatal(err)
	}
	drain(ch1)
	drain(ch2)
	f.syncAllowances()
	f.eligible(d1)
	f.eligible(d2)
	f.coord.RunBudgetSwapPass(ctx)
	if current(t, f.st, tenant) != "" {
		t.Fatal("timer alone must not authorize recovery")
	}
	_ = f.st.SaveAccountQuota(b, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000})
	f.coord.RunBudgetSwapPass(ctx)
	if got := current(t, f.st, tenant); got != b {
		t.Fatalf("resume should pick the recovered b, got %s", got)
	}
	waitPush(t, ch1, b)
	waitPush(t, ch2, b)
	if w, _ := f.st.BudgetWaiting(tenant); w {
		t.Fatal("waiting flag survived the resume")
	}
}

func TestBudgetPoolExhaustionStopsBeforeSwapAndCancelsWait(t *testing.T) {
	f := newHealthFixture(t)

	ctx := context.Background()
	a := f.account("a", "cg-a", store.GrantShare, "plus")
	b := f.account("b", "cg-b", store.GrantShare, "plus")
	pool := f.pool(a, b)
	tenant := f.tenant(managedConfig(store.SwapPolicyAuto, 5, true), pool)
	f.allocation(tenant, "pool", pool, 100)
	_ = f.st.SaveAccountQuota(a, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 5})
	_ = f.st.SaveAccountQuota(b, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 20})
	dev, _ := f.device(tenant)
	f.eligible(dev)
	f.coord.EnsureTenantDeviceAutoGrant(ctx, dev)
	if current(t, f.st, tenant) != a {
		t.Fatal("expected a")
	}

	// Pool budget used up at the same time as the ban: stop, never swap.
	f.allocation(tenant, "pool", pool, 0)
	f.mark(a, store.HealthBanned, "account_deactivated", 0)
	f.coord.RunSilentSwapPass(ctx)
	if got := current(t, f.st, tenant); got != a {
		t.Fatalf("pool exhaustion must stop before any swap, got %s", got)
	}
	if out, err := f.coord.RequestSwap(ctx, tenant, dev, store.SwapSourceClient, ""); !errors.Is(err, store.ErrPoolBudget) {
		t.Fatalf("manual swap must not bypass the pool budget: %+v %v", out, err)
	}

	// Unverifiable usage defers without swapping.
	f.allocation(tenant, "pool", pool, 100)
	f.advance(90 * 1e9)
	f.coord.RunBudgetSwapPass(ctx)
	if got := current(t, f.st, tenant); got != a {
		t.Fatalf("stale usage must not swap, got %s", got)
	}

	// Data fresh again and every account banned: wait.
	f.syncAllowances()
	f.mark(b, store.HealthBanned, "account_deactivated", 0)
	f.coord.RunBudgetSwapPass(ctx)
	if w, _ := f.st.BudgetWaiting(tenant); !w || current(t, f.st, tenant) != "" {
		t.Fatal("expected waiting with every account banned")
	}
	// Replenishing the pool resumes the waiting tenant.
	c := f.account("c", "cg-c", store.GrantShare, "plus")
	_ = f.st.SaveAccountQuota(c, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000})
	if err := f.st.UpdatePool(pool, "replenished", "", []string{a, b, c}, "platform"); err != nil {
		t.Fatal(err)
	}
	f.coord.RunBudgetSwapPass(ctx)
	if got := current(t, f.st, tenant); got != c {
		t.Fatalf("replenished pool should resume on c, got %s", got)
	}
	if activeAccount(t, f.st, dev) != c {
		t.Fatal("device did not follow the resume")
	}
	// Wait again, then the pool budget runs out: the resume intent is cancelled.
	f.mark(c, store.HealthBanned, "account_deactivated", 0)
	f.coord.RunBudgetSwapPass(ctx)
	if w, _ := f.st.BudgetWaiting(tenant); !w {
		t.Fatal("expected waiting again")
	}
	f.allocation(tenant, "pool", pool, 0)
	f.coord.RunBudgetSwapPass(ctx)
	if w, _ := f.st.BudgetWaiting(tenant); w || current(t, f.st, tenant) != "" {
		t.Fatal("pool exhaustion must cancel waiting and not resume")
	}
	d := f.account("d", "cg-d", store.GrantShare, "plus")
	_ = f.st.UpdatePool(pool, "replenished-2", "", []string{a, b, c, d}, "platform")
	f.coord.RunBudgetSwapPass(ctx)
	f.coord.EnsureTenantDeviceAutoGrant(ctx, dev)
	if got := current(t, f.st, tenant); got != "" {
		t.Fatalf("an exhausted pool budget must not resume: %s", got)
	}
}

func TestBudgetSwapRespectsManualLockAndModeSwitch(t *testing.T) {
	f := newHealthFixture(t)

	ctx := context.Background()
	a := f.account("a", "cg-a", store.GrantShare, "plus")
	b := f.account("b", "cg-b", store.GrantShare, "plus")
	outside := f.account("x", "cg-x", store.GrantShare, "plus")
	pool, p1 := f.pool(a, b), f.pool(outside)
	_ = f.st.SaveAccountQuota(a, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 5})
	_ = f.st.SaveAccountQuota(b, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 20})
	tenant := f.tenant(managedConfig(store.SwapPolicyManual, 3, false), p1, pool)
	dev, _ := f.device(tenant)
	f.eligible(dev)
	// Before enforcement the tenant may sit on the other pool.
	f.coord.EnsureTenantDeviceAutoGrant(ctx, dev)
	if err := f.st.SetTenantCurrentAccount(tenant, current(t, f.st, tenant), outside, "platform"); err != nil {
		t.Fatal(err)
	}
	f.allocation(tenant, "pool", pool, 100)
	// Saving the same managed mode drops a binding outside the enforced pool.
	if err := f.st.UpdateTenant(tenant, store.TenantInput{Name: "renamed", MaxDevices: 10, Status: "active", Pools: []store.TenantPoolInput{{PoolID: p1}, {PoolID: pool}},
		Mode: managedConfig(store.SwapPolicyManual, 3, false)}, "platform"); err != nil {
		t.Fatal(err)
	}
	if got := current(t, f.st, tenant); got != "" {
		t.Fatalf("mode save kept an account outside the enforced pool: %s", got)
	}
	f.coord.EnsureTenantDeviceAutoGrant(ctx, dev)
	in := current(t, f.st, tenant)
	if in != a && in != b {
		t.Fatalf("dispatch should pick inside the pool, got %s", in)
	}
	spare := a
	if in == a {
		spare = b
	}

	// A pending request is a manual lock.
	if _, err := f.st.CreateSwapRequest(store.SwapRequest{TenantID: tenant, OldAccountID: in, TriggerSource: store.SwapSourcePortal}); err != nil {
		t.Fatal(err)
	}
	f.mark(in, store.HealthBanned, "account_deactivated", 0)
	f.coord.RunBudgetSwapPass(ctx)
	if got := current(t, f.st, tenant); got != in {
		t.Fatalf("pending request must block the budget swap, got %s", got)
	}

	f.mark(spare, store.HealthBanned, "account_deactivated", 0)
	p, _ := f.st.FindPendingSwapRequest(tenant)
	if err := f.coord.RejectSwap(p.ID, "", "platform"); err != nil {
		t.Fatal(err)
	}
	// A recent explicit rejection for this account is also respected.
	f.coord.RunBudgetSwapPass(ctx)
	if got := current(t, f.st, tenant); got != in {
		t.Fatalf("recent rejection must block the budget swap, got %s", got)
	}
	f.advance(25 * 3600 * 1e9)
	f.syncAllowances()
	f.coord.RunBudgetSwapPass(ctx)
	if w, _ := f.st.BudgetWaiting(tenant); !w {
		t.Fatal("expected waiting once the rejection expired")
	}
	if err := f.st.UpdateTenant(tenant, store.TenantInput{Name: "renamed", MaxDevices: 10, Status: "active", Pools: []store.TenantPoolInput{{PoolID: p1}, {PoolID: pool}},
		Mode: &store.TenantModeConfig{AccessMode: store.AccessPoolFree}}, "platform"); err != nil {
		t.Fatal(err)
	}
	if w, _ := f.st.BudgetWaiting(tenant); w {
		t.Fatal("leaving managed mode must cancel waiting")
	}
}

func TestUnbudgetedTenantKeepsLegacySilentSwap(t *testing.T) {
	f := newHealthFixture(t)
	ctx := context.Background()
	a := f.account("a", "cg-a", store.GrantShare, "plus")
	b := f.account("b", "cg-b", store.GrantShare, "plus")
	tenant := f.tenant(managedConfig(store.SwapPolicyManual, 3, true), f.pool(a, b))
	dev, _ := f.device(tenant)
	f.eligible(dev)
	f.coord.EnsureTenantDeviceAutoGrant(ctx, dev)
	first := current(t, f.st, tenant)
	f.mark(first, store.HealthBanned, "account_deactivated", 0)
	f.coord.RunSilentSwapPass(ctx)
	if got := current(t, f.st, tenant); got == first || got == "" {
		t.Fatalf("legacy silent swap did not run: %s", got)
	}
	if n, _ := f.st.CountAutoSwaps(tenant); n != 1 {
		t.Fatalf("legacy swaps still count: %d", n)
	}
	if w, _ := f.st.BudgetWaiting(tenant); w {
		t.Fatal("unbudgeted tenants never wait")
	}
}

func TestBudgetSwapFromWindowProbe(t *testing.T) {
	for name, raw := range map[string]string{
		"five_hours":  `{"plan_type":"plus","rate_limit":{"allowed":true,"primary_window":{"limit_window_seconds":18000,"used_percent":100},"secondary_window":{"limit_window_seconds":604800,"used_percent":28}}}`,
		"week":        `{"plan_type":"plus","rate_limit":{"allowed":true,"primary_window":{"limit_window_seconds":18000,"used_percent":27},"secondary_window":{"limit_window_seconds":604800,"used_percent":100}}}`,
		"weekly_only": `{"plan_type":"plus","rate_limit":{"allowed":true,"primary_window":{"limit_window_seconds":604800,"used_percent":100}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newHealthFixture(t)
			a := f.account("a", "cg-a", store.GrantShare, "plus")
			b := f.account("b", "cg-b", store.GrantShare, "pro")
			p := f.pool(a, b)
			tenant := f.tenant(managedConfig(store.SwapPolicyManual, 1, false), p)
			f.allocation(tenant, "pool", p, 1000)
			for _, id := range []string{a, b} {
				if err := f.st.SaveAccountQuota(id, store.QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000}); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.st.SetTenantCurrentAccount(tenant, "", a, "platform"); err != nil {
				t.Fatal(err)
			}
			var observed store.QuotaSnapshot
			f.coord.OnQuotaSample = func(id string, _ int64, q store.QuotaSnapshot) {
				if id == a {
					observed = q
				}
			}
			f.set(jsonStatus(200, raw), nil, nil)
			r := f.probe(a, false)
			if r.Status != store.HealthRateLimited || r.Code != "usage_limit_reached" || observed.SamplePlanType != "plus" {
				t.Fatalf("window probe: %+v %+v", r, observed)
			}
			f.coord.RunSilentSwapPass(t.Context())
			if current(t, f.st, tenant) != b {
				t.Fatal("a confirmed window must trigger an in-pool replacement")
			}
			rules, err := f.st.Budgets(tenant)
			if err != nil || len(rules) != 1 || rules[0].Remaining != 1000 {
				t.Fatal("provider percentage affected personal allowance", rules, err)
			}
		})
	}
}
