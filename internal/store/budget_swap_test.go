package store

import (
	"errors"
	"testing"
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
		PoolIDs: []string{other, pool}, Mode: &TenantModeConfig{AccessMode: AccessPoolManaged}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	unbudgeted, err := st.CreateTenant(TenantInput{Name: "free", Username: "free-user", Password: "password-123", MaxDevices: 3,
		PoolIDs: []string{other, pool}, Mode: &TenantModeConfig{AccessMode: AccessPoolManaged}}, "platform")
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
