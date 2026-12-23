package store

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// insertBudgetRule writes an enforced rule directly, so the swap logic is
// checked against the real budget gate.
func insertBudgetRule(t *testing.T, st *Store, tenant, scope, target string, limit, used int64) string {
	t.Helper()
	id := NewID("bud")
	now := st.Now().Unix()
	if _, err := st.db.Exec(`INSERT INTO budget_rules(id,tenant_id,scope,target_id,state,version,policy,start_ms,end_at,cap,spent,checked_at)
		VALUES(?,?,?,?,'enforce',1,'{}',?,0,?,?,?)`, id, tenant, scope, target, now*1000, limit, used, now); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestBudgetSwapAgainstRealBudgetGate(t *testing.T) {
	st := openTestStore(t)
	a := addHealthAccount(t, st, "bs-a", "cg-a")
	b := addHealthAccount(t, st, "bs-b", "cg-b")
	x := addHealthAccount(t, st, "bs-x", "cg-x")
	for id, plan := range map[string]string{a: "plus", b: "pro", x: "plus"} {
		if err := st.SaveAccountQuota(id, QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(`UPDATE accounts SET plan_type=? WHERE id=?`, plan, id); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := st.CreatePool("budget-pool", "", []string{a, b}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.CreatePool("other-pool", "", []string{x}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	tenant, err := st.CreateTenant(TenantInput{Name: "bs", Username: "bs-user", Password: "password-123", MaxDevices: 3,
		Pools: []TenantPoolInput{{PoolID: other}, {PoolID: pool}}, Mode: &TenantModeConfig{AccessMode: AccessPoolManaged}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	unbudgeted, err := st.CreateTenant(TenantInput{Name: "free", Username: "free-user", Password: "password-123", MaxDevices: 3,
		Pools: []TenantPoolInput{{PoolID: other}, {PoolID: pool}}, Mode: &TenantModeConfig{AccessMode: AccessPoolManaged}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	poolRule := insertBudgetRule(t, st, tenant, "pool", pool, 1000, 100)

	if got, _ := st.BudgetSwapPool(tenant); got != pool {
		t.Fatalf("enforced pool: %q", got)
	}
	if got, _ := st.BudgetSwapPool(unbudgeted); got != "" {
		t.Fatalf("unbudgeted tenant has a pool: %q", got)
	}
	picked, err := st.PickManagedAccount(tenant)
	if err != nil || picked != a {
		t.Fatalf("expected Plus a from the enforced pool: %s %v", picked, err)
	}
	if err := st.SetTenantCurrentAccount(tenant, "", x, "platform"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("outside target must be refused: %v", err)
	}
	if err := st.SaveAccountQuota(a, QuotaSnapshot{Allowed: true}); err != nil {
		t.Fatal(err)
	}
	if id, err := st.PickManagedAccount(tenant); err != nil || id != b {
		t.Fatal("missing window treated as zero percent", id, err)
	}
	if err := st.SetTenantCurrentAccount(tenant, "", a, "platform"); !errors.Is(err, ErrBudgetNoCandidate) {
		t.Fatal("manual selection bypassed quota check", err)
	}
	if err := st.SaveAccountQuota(a, QuotaSnapshot{Allowed: true, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTenantCurrentAccount(tenant, "", a, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTenantCurrentAccount(unbudgeted, "", x, "platform"); err != nil {
		t.Fatalf("unbudgeted tenants keep every pool: %v", err)
	}

	// Personal account budget on a: swap within the pool, not counted.
	insertBudgetRule(t, st, tenant, "account", a, 10, 10)
	res, err := st.CommitBudgetSwapTx(tenant, a)
	if err != nil || !res.Swapped || res.NewAccountID != b || res.Trigger != BudgetSwapAccount {
		t.Fatalf("account budget swap: %+v %v", res, err)
	}
	if n, _ := st.CountAutoSwaps(tenant); n != 0 {
		t.Fatalf("budget swap counted: %d", n)
	}

	// b banned with a used up: wait.
	if _, err := st.ApplyAccountHealth(HealthUpdate{AccountID: b, Status: HealthBanned, Code: "account_deactivated"}); err != nil {
		t.Fatal(err)
	}
	if res, err = st.CommitBudgetSwapTx(tenant, b); err != nil || !res.Waiting {
		t.Fatalf("expected waiting: %+v %v", res, err)
	}
	if w, _ := st.BudgetWaitState(tenant); w == nil || w.Reason != BudgetSwapBanned {
		t.Fatalf("wait state: %+v", w)
	}

	// The pool budget runs out while waiting: cancel, never resume.
	if _, err := st.db.Exec(`UPDATE budget_rules SET spent=cap WHERE id=?`, poolRule); err != nil {
		t.Fatal(err)
	}
	if res, err = st.ResumeBudgetWaitTx(tenant); err != nil || !res.Stopped {
		t.Fatalf("pool exhaustion must cancel: %+v %v", res, err)
	}
	if w, _ := st.BudgetWaiting(tenant); w {
		t.Fatal("still waiting")
	}

	// Stale usage data refuses new targets without touching state.
	if _, err := st.db.Exec(`UPDATE budget_rules SET spent=0, checked_at=? WHERE id=?`, st.Now().Unix()-3600, poolRule); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PickManagedAccount(tenant); !errors.Is(err, ErrBudgetData) {
		t.Fatalf("stale data must stop the pick: %v", err)
	}
}

// The list offered to an administrator must agree with the approval itself.
func TestSwapTargetsMatchApproval(t *testing.T) {
	st := openTestStore(t)
	now := time.Now().Truncate(time.Second)
	st.SetClock(func() time.Time { return now })
	good := QuotaSnapshot{Allowed: true, HasPrimaryWindow: true, PrimaryWindowSeconds: 18000}
	ids := map[string]string{}
	var members []string
	for _, name := range []string{"current", "stale", "none", "spent", "banned", "personal", "usable"} {
		ids[name] = addHealthAccount(t, st, "tg-"+name, "cg-"+name)
		members = append(members, ids[name])
	}
	save := func(name string, q QuotaSnapshot) {
		t.Helper()
		if err := st.SaveAccountQuota(ids[name], q); err != nil {
			t.Fatal(err)
		}
	}
	save("stale", good)
	now = now.Add(20 * time.Minute)
	for _, name := range []string{"current", "banned", "personal", "usable"} {
		save(name, good)
	}
	spent := good
	spent.PrimaryUsedPercent = 100
	save("spent", spent)
	for name := range ids {
		status := HealthHealthy
		if name == "banned" {
			status = HealthBanned
		}
		if _, err := st.ApplyAccountHealth(HealthUpdate{AccountID: ids[name], Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := st.CreatePool("targets", "", members, "platform")
	if err != nil {
		t.Fatal(err)
	}
	tenant, err := st.CreateTenant(TenantInput{Name: "tg", Username: "tg-user", Password: "password-123", MaxDevices: 3,
		Pools: []TenantPoolInput{{PoolID: pool}}, Mode: &TenantModeConfig{AccessMode: AccessPoolManaged}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	insertBudgetRule(t, st, tenant, "pool", pool, 1000, 100)
	insertBudgetRule(t, st, tenant, "account", ids["personal"], 10, 10)
	if err := st.SetTenantCurrentAccount(tenant, "", ids["current"], "platform"); err != nil {
		t.Fatal(err)
	}
	req, err := st.CreateSwapRequest(SwapRequest{TenantID: tenant, OldAccountID: ids["current"], TriggerSource: SwapSourcePortal})
	if err != nil {
		t.Fatal(err)
	}
	// A suspended user cannot be approved, so nothing may be offered.
	setStatus := func(status string) {
		t.Helper()
		if _, err := st.db.Exec(`UPDATE tenants SET status=? WHERE id=?`, status, tenant); err != nil {
			t.Fatal(err)
		}
	}
	setStatus("suspended")
	if _, err := st.SwapTargets(req.ID); !errors.Is(err, ErrForbidden) {
		t.Fatal("offered targets for a suspended user", err)
	}
	setStatus("active")
	targets, err := st.SwapTargets(req.ID)
	if err != nil || len(targets) != len(ids)-1 {
		t.Fatal(targets, err)
	}
	reasons := map[string]string{
		ids["stale"]: "超过 15 分钟", ids["none"]: "没有额度读数", ids["spent"]: "已用尽", ids["banned"]: "异常状态", ids["personal"]: "额度",
	}
	for _, v := range targets {
		if v.Eligible != (v.AccountID == ids["usable"]) || !strings.Contains(v.Reason, reasons[v.AccountID]) || !v.Eligible && v.Reason == "" {
			t.Errorf("%+v", v)
		}
		if !v.Eligible {
			if _, _, err := st.CommitApprovedSwapTx(req.ID, v.AccountID, "", "platform"); err == nil {
				t.Fatal("approved an account listed as unusable", v)
			}
		}
	}
	if _, _, err := st.CommitApprovedSwapTx(req.ID, ids["usable"], "", "platform"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SwapTargets(req.ID); !errors.Is(err, ErrConflict) {
		t.Fatal("a decided request still lists targets", err)
	}
}

func TestPendingSwapPagesStartWithTheOldest(t *testing.T) {
	st := openTestStore(t)
	now := time.Now().Truncate(time.Second)
	st.SetClock(func() time.Time { return now })
	var want []string
	for i := range 3 {
		tenant, err := st.CreateTenant(TenantInput{Name: "p" + strconv.Itoa(i), Username: "page-" + strconv.Itoa(i), Password: "password-123", MaxDevices: 1}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		r, err := st.CreateSwapRequest(SwapRequest{TenantID: tenant, TriggerSource: SwapSourcePortal})
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, r.ID)
		now = now.Add(time.Minute)
	}
	for i, id := range want {
		items, total, err := st.AdminSwapRequestsPage(HistoryFilter{Status: SwapPending, Limit: 1, Offset: i})
		if err != nil || total != 3 || len(items) != 1 || items[0].ID != id {
			t.Fatal(i, items, total, err)
		}
	}
	all, _, err := st.AdminSwapRequestsPage(HistoryFilter{Limit: 1})
	if err != nil || all[0].ID != want[2] {
		t.Fatal("the full history starts with the newest", all, err)
	}
}
