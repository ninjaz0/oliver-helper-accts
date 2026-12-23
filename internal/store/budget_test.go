package store

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
)

func allocation(f *usageFixture, n int64) BudgetInput {
	return BudgetInput{TenantID: f.tenant, Scope: "account", TargetID: f.acc[0], State: "enforce", BudgetPolicy: BudgetPolicy{Mode: "tokens", Period: "week", Tokens: n}}
}

func syncBudgetFixture(t *testing.T, s *Store, used, rev int64) Budget {
	t.Helper()
	list, err := s.BudgetWindows()
	if err != nil || len(list) != 1 {
		t.Fatalf("windows %v %v", list, err)
	}
	if err = s.ApplyBudgetTotals(list, []budget.Total{{Used: used, Revision: rev}}, "ledger-1", s.Now().Unix(), nil); err != nil {
		t.Fatal(err)
	}
	list, err = s.Budgets(list[0].TenantID)
	if err != nil {
		t.Fatal(err)
	}
	return list[0]
}

func TestBudgetCalendarAndAdjustments(t *testing.T) {
	f := newUsageFixture(t, 2)
	f.now = time.Date(2026, 12, 20, 15, 59, 59, 0, time.UTC)
	s := f.st
	in := allocation(f, 100)
	in.Preview = true
	change, err := s.ChangeBudget(in, "platform")
	if err != nil || change.Budget.Remaining != 100 {
		t.Fatalf("preview %+v %v", change, err)
	}
	if list, err := s.Budgets(""); err != nil || len(list) != 0 {
		t.Fatal("preview mutated rules", list, err)
	}
	in.Preview = false
	if _, err = s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckBudget(f.tenant, f.acc[0], GrantShare); !errors.Is(err, ErrBudgetData) {
		t.Fatalf("new rule not verified: %v", err)
	}
	if _, err = s.ChangeBudget(in, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale update %v", err)
	}
	b := syncBudgetFixture(t, s, 80, 1)
	if b.ResetAt != f.now.Unix()+1 || b.Remaining != 20 || b.Warning != 80 {
		t.Fatalf("pre-reset %+v", b)
	}
	in.Version = b.Version
	in.Extra = 20
	if _, err = s.ChangeBudget(in, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal("unexplained adjustment", err)
	}
	in.Reason = "测试临时增加"
	in.Period = "month"
	change, err = s.ChangeBudget(in, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if b = change.Budget; b.Next == nil || b.Period != "week" || b.Remaining != 40 {
		t.Fatalf("scheduled %+v", b)
	}
	f.now = f.now.Add(time.Second)
	if err = s.CheckBudget(f.tenant, f.acc[0], GrantShare); !errors.Is(err, ErrBudgetData) {
		t.Fatalf("old period reused %v", err)
	}
	b = syncBudgetFixture(t, s, 0, 1)
	if b.Period != "month" || b.Extra != 0 || b.Next != nil || b.Limit != 100 || b.ResetAt != time.Date(2027, 1, 1, 0, 0, 0, 0, beijing).Unix() {
		t.Fatalf("new period %+v", b)
	}
	in.Version = b.Version
	in.Extra = 0
	in.Tokens = 0
	if _, err = s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.CheckBudget(f.tenant, f.acc[0], GrantShare), ErrAccountBudget) {
		t.Fatal("zero is a pause")
	}
	if s.CheckBudget(f.tenant, f.acc[0], GrantLease) != nil || s.CheckBudget(f.tenant, f.acc[1], GrantShare) != nil {
		t.Fatal("unrelated entitlement was lost")
	}
}

func TestBudgetPlanOnePlusBasis(t *testing.T) {
	f := newUsageFixture(t, 1)
	s := f.st
	in := allocation(f, 0)
	in.Mode = "plan"
	in.Plan = "pro100"
	in.BasisPoints = 2500
	if _, err := s.ChangeBudget(in, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("plan with no baseline", err)
	}
	cal := budget.Calibration{Ready: true, Capacity: 1000000, Version: "one", Weights: []budget.Weight{{Model: "standard", Input: 1000000}}}
	if err := s.PublishBudget(cal, f.acc, "platform"); err != nil {
		t.Fatal(err)
	}
	for i, p := range []string{"plus", "pro100", "pro200", "pro500"} {
		in.Plan = p
		in.Preview = true
		c, err := s.ChangeBudget(in, "platform")
		if err != nil || c.Budget.Limit != []int64{250000, 2500000, 5000000, 12500000}[i] {
			t.Fatalf("%s %+v %v", p, c, err)
		}
	}
	in.Preview = false
	in.Plan = "pro100"
	if _, err := s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	cal.Version = "two"
	cal.Capacity *= 2
	if err := s.PublishBudget(cal, f.acc, "platform"); err != nil {
		t.Fatal(err)
	}
	b := syncBudgetFixture(t, s, 800000, 5)
	if b.Remaining != 1700000 || b.CalibrationVersion != "one" {
		t.Fatalf("recalculated current week %+v", b)
	}
	f.now = time.Unix(b.ResetAt, 0)
	b = syncBudgetFixture(t, s, 0, 6)
	if b.Limit != 5000000 || b.CalibrationVersion != "two" {
		t.Fatalf("next week %+v", b)
	}
}

func TestBudgetRevisionGraceAndErase(t *testing.T) {
	f := newUsageFixture(t, 1)
	s := f.st
	in := allocation(f, 100)
	in.Period = "once"
	if _, err := s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	b := syncBudgetFixture(t, s, 95, 9)
	if b.Warning != 95 || b.ResetAt != 0 {
		t.Fatalf("wrong one-time allowance %+v", b)
	}
	check := func(gen string, revision int64) error {
		return s.ApplyBudgetTotals([]Budget{b}, []budget.Total{{Used: 1, Revision: revision}}, gen, s.Now().Unix(), nil)
	}
	if !errors.Is(check("ledger-1", 8), ErrConflict) || !errors.Is(check("ledger-2", 10), ErrConflict) {
		t.Fatal("ledger rollback not rejected")
	}
	f.now = f.now.Add(61 * time.Second)
	if err := s.CheckBudget(f.tenant, f.acc[0], GrantShare); !errors.Is(err, ErrBudgetData) {
		t.Fatal("stale grant authorized", err)
	}
	_, end, err := budgetGate(s.db, f.tenant, f.acc[0], f.now.Unix(), true)
	if err != nil || end != b.CheckedAt+360 {
		t.Fatalf("heartbeat grace: %d %v", end, err)
	}
	f.now = time.Unix(end, 0)
	if _, _, err = budgetGate(s.db, f.tenant, f.acc[0], f.now.Unix(), true); !errors.Is(err, ErrBudgetData) {
		t.Fatal("grace extended")
	}
	if err = s.FreezeBudgets(f.tenant); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(check("ledger-1", 11), ErrConflict) {
		t.Fatal("resurrected stale snapshot")
	}
	bs, _ := s.Budgets(f.tenant)
	if !bs[0].Frozen || bs[0].Used != 0 {
		t.Fatal(bs)
	}
	in.Version = bs[0].Version
	if _, err = s.ChangeBudget(in, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("automatic reset after erase", err)
	}
	in.Reason = "重新核准"
	in.Tokens = 5
	if _, err = s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	if b = syncBudgetFixture(t, s, 0, 12); b.Remaining != 5 || b.Frozen {
		t.Fatal(b)
	}
}

func TestBudgetObserveAccountActivationAndStandby(t *testing.T) {
	f := newUsageFixture(t, 2)
	s := f.st
	old := f.share(f.acc[1], f.dev1, 60)
	standby := f.share(f.acc[0], f.dev1, 60)
	in := allocation(f, 100)
	in.State = "observe"
	if _, err := s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	b := syncBudgetFixture(t, s, 125, 2)
	if b.Status != "exhausted" || s.CheckBudget(f.tenant, f.acc[0], GrantShare) != nil {
		t.Fatal("observation blocked dispatch")
	}
	in.Version = b.Version
	in.State = "enforce"
	f.now = f.now.Add(time.Second)
	if _, err := s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	b = syncBudgetFixture(t, s, 0, 2)
	if b.Used != 0 || b.StartMs != f.now.UnixMilli() {
		t.Fatal("backcharged pre-enforcement events")
	}
	b = syncBudgetFixture(t, s, 101, 3)
	if _, _, err := s.SwitchActiveGrant(f.dev1, standby.ID); !errors.Is(err, ErrAccountBudget) {
		t.Fatal("standby bypass", err)
	}
	if _, err := s.StopBudgetGrants(); err != nil {
		t.Fatal(err)
	}
	cur, _, err := s.CheckActiveGrantValid(f.dev1)
	if err != nil || cur == nil || cur.ID != old.ID || old.DeviceSeq+1 != cur.DeviceSeq {
		t.Fatalf("standby removal invalidated active grant %+v %v", cur, err)
	}
	in.Version = b.Version
	in.State = "off"
	if _, err = s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	in.Version++
	in.State = "enforce"
	if _, err = s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	b = syncBudgetFixture(t, s, 101, 3)
	if b.Used != 101 || b.Remaining != 0 {
		t.Fatal("disabled rule reset", b)
	}
}

func TestBudgetDeviceConfirmationAndCleanup(t *testing.T) {
	f := newUsageFixture(t, 1)
	s := f.st
	if _, err := s.ChangeBudget(allocation(f, 500), "platform"); err != nil {
		t.Fatal(err)
	}
	syncBudgetFixture(t, s, 0, 1)
	g := f.share(f.acc[0], f.dev1, 60)
	if err := s.RecordGrantPush(g.ID); !errors.Is(err, ErrBudgetDevice) {
		t.Fatal("unsupported client received grant", err)
	}
	if err := s.BudgetCapability(f.dev1, true); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordGrantPush(g.ID); err != nil {
		t.Fatal(err)
	}
	until, err := budgetDeviceGate(s.db, f.dev1, f.now.Unix())
	if err != nil || until != f.now.Unix()+180 {
		t.Fatal("startup window", until, err)
	}
	f.now = f.now.Add(120 * time.Second)
	syncBudgetFixture(t, s, 0, 1)
	if err := s.RecordGrantPush(g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = budgetDeviceGate(s.db, f.dev1, until); !errors.Is(err, ErrBudgetDevice) {
		t.Fatal("reconnect extended startup", err)
	}
	if err = s.BudgetDeviceReport(f.dev1, "active"); err != nil {
		t.Fatal(err)
	}
	if _, err = budgetDeviceGate(s.db, f.dev1, until); err != nil {
		t.Fatal(err)
	}
	var revoked string
	s.SetOnGrantActivity(func(e GrantActivityEvent) {
		if e.Action == GrantActivityRevoked {
			revoked = e.GrantID
		}
	})
	syncBudgetFixture(t, s, 500, 2)
	pending, err := s.StopBudgetGrants()
	if err != nil || len(pending) != 1 || revoked != g.ID {
		t.Fatal("missing revocation or cleanup", pending, revoked, err)
	}
	if d, err := budgetDeviceGate(s.db, f.dev1, f.now.Unix()); err != nil || d != f.now.Unix()+180 {
		t.Fatal("verified close did not prepare next startup", d, err)
	}
	f.now = time.Now().Add(100 * 24 * time.Hour)
	check := func(want int) {
		t.Helper()
		if err := s.PruneBudgetHistory(); err != nil {
			t.Fatal(err)
		}
		items, err := s.LookupBudgetCoverage(f.dev1, []string{g.ID})
		if err != nil || len(items) != want {
			t.Fatal("unexpected attribution count", len(items), err)
		}
	}
	check(1)
	if err = s.AckBudgetCleanup(f.dev1, pending[0], "clean"); err != nil {
		t.Fatal(err)
	}
	check(1)
	f.now = f.now.Add(91 * 24 * time.Hour)
	check(0)
}

func TestLiveDirectGrantCannotMoveIntoBudgetPool(t *testing.T) {
	f := newUsageFixture(t, 2)
	s := f.st
	p, err := s.CreatePool("test", "", f.acc[1:], "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO tenant_pools (tenant_id,pool_id,expires_at) VALUES(?,?,0)", f.tenant, p); err != nil {
		t.Fatal(err)
	}
	in := allocation(f, 500)
	in.Scope, in.TargetID = "pool", p
	if _, err = s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	syncBudgetFixture(t, s, 0, 1)
	g := f.share(f.acc[0], f.dev1, 60)
	if err = s.BudgetCapability(f.dev1, true); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordGrantPush(g.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.UpdatePool(p, "test", "", f.acc, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("allowed live attribution change: %v", err)
	}
	if applies, _, err := grantBudgetGate(s.db, g.ID, f.dev1, f.now.Unix(), true); err != nil || applies {
		t.Fatal("pool edit was not rolled back", applies, err)
	}
	// Also guard the delivery path against inconsistent historic assignments.
	if _, err = s.db.Exec("INSERT INTO pool_accounts (pool_id,account_id) VALUES(?,?)", p, f.acc[0]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := grantBudgetGate(s.db, g.ID, f.dev1, f.now.Unix(), true); !errors.Is(err, ErrForbidden) {
		t.Fatal("heartbeat with inconsistent coverage", err)
	}
	tasks, err := s.StopBudgetGrants()
	if err != nil || len(tasks) != 1 || tasks[0].GrantID != g.ID {
		t.Fatal(tasks, err)
	}
	next := f.share(f.acc[0], f.dev1, 60)
	if err = s.RecordGrantPush(next.ID); err != nil {
		t.Fatal(err)
	}
	history, err := s.LookupBudgetCoverage(f.dev1, []string{g.ID, next.ID})
	if err != nil || len(history) != 2 || history[g.ID].PoolID != "" || history[next.ID].PoolID != p {
		t.Fatal(history, err)
	}
}

func TestBudgetBriefUploadFailureAndBoundedGrace(t *testing.T) {
	f := newUsageFixture(t, 1)
	s := f.st
	if _, err := s.ChangeBudget(allocation(f, 500), "platform"); err != nil {
		t.Fatal(err)
	}
	syncBudgetFixture(t, s, 0, 1)
	g := f.share(f.acc[0], f.dev1, 60)
	if err := s.BudgetCapability(f.dev1, true); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordGrantPush(g.ID); err != nil {
		t.Fatal(err)
	}
	report := func(state string, dt int) {
		f.now = f.now.Add(time.Duration(dt) * time.Second)
		if err := s.BudgetDeviceReport(f.dev1, state); err != nil {
			t.Fatal(err)
		}
		syncBudgetFixture(t, s, 0, 1)
	}
	check := func(seconds int64) {
		t.Helper()
		end, err := budgetDeviceGate(s.db, f.dev1, f.now.Unix())
		if err != nil || end != f.now.Unix()+seconds {
			t.Fatalf("want %d seconds left, got %d, error %v", seconds, end-f.now.Unix(), err)
		}
		if stopped, err := s.StopBudgetGrants(); err != nil || len(stopped) > 0 {
			t.Fatal(stopped, err)
		}
	}
	report("active", 1)
	report("partial", 255)
	check(120)
	report("active", 60)
	check(420)
	report("partial", 270)
	check(120)
	report("degraded", 100)
	check(20)
	report("partial", 20)
	if stopped, err := s.StopBudgetGrants(); err != nil || len(stopped) != 1 || stopped[0].Reason != "budget_unavailable" {
		t.Fatal(stopped, err)
	}
}

func TestBudgetPendingPlanReviewOnlyThisWeek(t *testing.T) {
	f := newUsageFixture(t, 1)
	s := f.st
	cal := budget.Calibration{Ready: true, Capacity: 1000, Version: "p", Weights: []budget.Weight{{Model: "m", ServiceTier: "standard", Input: budget.Scale}}}
	if err := s.PublishBudget(cal, f.acc, "platform"); err != nil {
		t.Fatal(err)
	}
	in := allocation(f, 0)
	in.Mode, in.Plan, in.BasisPoints = "plan", "pro100", 2500
	if _, err := s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	b := syncBudgetFixture(t, s, 1000, 1)
	temp := allocation(f, 81)
	temp.ReviewRemaining = true
	temp.Version = b.Version
	temp.Reason = "已核对无价模型的实际用量"
	if _, err := s.ChangeBudget(temp, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("regular plan reset", err)
	}
	if err := s.ApplyBudgetTotals([]Budget{b}, []budget.Total{{Used: 1000, Revision: 2, Unknown: true}}, "ledger-1", s.Now().Unix(), nil); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	temp.Reason = ""
	if _, err := s.ChangeBudget(temp, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal("review without reason", err)
	}
	temp.Reason = "已核对无价模型的实际用量"
	temp.Preview = true
	res, err := s.ChangeBudget(temp, "platform")
	if err != nil || res.Budget.Next == nil || res.Budget.Next.Plan != "pro100" || res.Budget.Remaining != 81 {
		t.Fatal(res, err)
	}
	temp.Preview = false
	if _, err = s.ChangeBudget(temp, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ChangeBudget(temp, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("double recovery", err)
	}
	reviewed := syncBudgetFixture(t, s, 17, 3)
	if reviewed.Mode != "tokens" || reviewed.Remaining != 64 || reviewed.ResetAt != b.ResetAt || reviewed.StartMs != f.now.UnixMilli() {
		t.Fatal(reviewed)
	}
	f.now = time.Unix(b.ResetAt, 0)
	next := syncBudgetFixture(t, s, 0, 4)
	if next.Plan != "pro100" || next.Mode != "plan" || next.Remaining != 2500 || next.Next != nil {
		t.Fatal(next)
	}
}

// Pool budgets cannot follow a user onto exclusive cards: conversion retires
// the rules and no new rule can be saved for an exclusive user.
func TestBudgetRulesStayWithPoolUsers(t *testing.T) {
	f := newUsageFixture(t, 1)
	s := f.st
	in := allocation(f, 100)
	in.State = "observe"
	if _, err := s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTenant(f.tenant, TenantInput{Name: "UsageTenant", UserKind: UserKindExclusive, MaxDevices: 5}, "platform"); err != nil {
		t.Fatal(err)
	}
	list, err := s.Budgets(f.tenant)
	if err != nil || len(list) != 1 || list[0].State != "off" {
		t.Fatalf("rule still applies after conversion: %+v %v", list, err)
	}
	in.Version = list[0].Version
	if _, err := s.ChangeBudget(in, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal("saved a pool budget for an exclusive user", err)
	}
	in.State = "off"
	if _, err := s.ChangeBudget(in, "platform"); err != nil {
		t.Fatal("cannot edit a retired rule", err)
	}
	if kind, err := s.TenantUserKind(f.tenant); err != nil || kind != UserKindExclusive {
		t.Fatal(kind, err)
	}
}

func TestBudgetResumeWaitsAcrossPeriodEnd(t *testing.T) {
	f := newUsageFixture(t, 1)
	s := f.st
	pool, err := s.CreatePool("waiting", "", f.acc, "platform")
	if err != nil {
		t.Fatal(err)
	}
	id := insertBudgetRule(t, s, f.tenant, "pool", pool, 10, 1)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO tenant_pools(tenant_id,pool_id) VALUES(?,?)", f.tenant, pool)
	exec("UPDATE tenants SET access_mode='pool_managed',current_account_id=? WHERE id=?", f.acc[0], f.tenant)
	exec("UPDATE budget_rules SET end_at=? WHERE id=?", f.now.Unix()+1, id)
	exec("INSERT INTO budget_cleanup(id,device_id,grant_id,seq,reason,created_at) VALUES('task',?,'g',1,'budget_wait',?)", f.dev1, f.now.Unix())
	exec("INSERT INTO budget_resumes(device_id,rule_id,cleanup_id,start_ms) SELECT ?,id,'task',start_ms FROM budget_rules WHERE id=?", f.dev1, id)
	if !s.CanResumeBudget(f.tenant, f.dev1, id) {
		t.Fatal("no consent before reset")
	}

	// Queue the check behind another transaction until the exact reset time.
	var elapsed atomic.Int64
	s.SetClock(func() time.Time { return f.now.Add(time.Duration(elapsed.Load())) })
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	waits := s.db.Stats().WaitCount
	done := make(chan bool, 1)
	go func() { done <- s.CanResumeBudget(f.tenant, f.dev1, id) }()
	deadline := time.Now().Add(5 * time.Second)
	for s.db.Stats().WaitCount == waits {
		if time.Now().After(deadline) {
			t.Fatal("check did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	elapsed.Store(int64(time.Second))
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if <-done {
		t.Fatal("queued check used consent from the previous period")
	}
}
