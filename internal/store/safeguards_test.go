package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/budget"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestGrantHealthDenials(t *testing.T) {
	f := newPoolFixture(t)
	a, b := f.account("shared", GrantShare), f.account("leased", GrantLease)
	pool := f.pool("members", a, b)
	tenant := f.tenant("health", TenantPoolInput{PoolID: pool})
	device := f.device(tenant)
	for _, status := range []string{HealthAuthInvalid, HealthBanned} {
		if _, err := f.st.db.Exec("UPDATE accounts SET health_status=?", status); err != nil {
			t.Fatal(err)
		}
		for _, role := range []struct{ actor, scope string }{{"platform", ""}, {"admin:operator", ""}, {"tenant:" + tenant, tenant}, {"system:auto", ""}} {
			for kind, account := range map[string]string{GrantShare: a, GrantLease: b} {
				_, _, err := f.st.ValidateGrantPreconditions(account, device, kind, role.scope, 60)
				if !errors.Is(err, ErrConflict) || DenialCode(err) != status {
					t.Fatalf("preflight %s %s %s: %v", role.actor, kind, status, err)
				}
				if kind == GrantShare {
					_, _, err = f.st.CreateShareGrant(account, device, role.scope, 60, role.actor)
				} else {
					_, _, err = f.st.CreateLeaseGrant(account, device, role.scope, 60, 1, vault.TokenBundle{RefreshToken: "fixture"}, f.unix(time.Hour), role.actor)
				}
				if !errors.Is(err, ErrConflict) || DenialCode(err) != status {
					t.Fatalf("commit %s %s %s: %v", role.actor, kind, status, err)
				}
			}
		}
	}
	var n int
	if err := f.st.db.QueryRow("SELECT count(*) FROM grants").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	// Corrupt a health-only field so that the status query fails to scan.
	if _, err := f.st.db.Exec("UPDATE accounts SET health_status='healthy',health_checked_at='bad'"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.ValidateGrantPreconditions(a, device, GrantShare, "", 60); err == nil {
		t.Fatal("ignored health read failure")
	}
}

func TestPoolImpactAndStandbyAudit(t *testing.T) {
	f := newPoolFixture(t)
	a, b, c := f.account("one", GrantShare), f.account("two", GrantShare), f.account("three", GrantShare)
	pool, other := f.pool("pool", a, b, c), f.pool("backup", c)
	tenant := f.tenant("impact", TenantPoolInput{PoolID: pool}, TenantPoolInput{PoolID: other, ExpiresAt: f.unix(time.Hour)})
	d := f.device(tenant)
	grant := func(account string) Grant {
		g, _, err := f.st.CreateShareGrantTerm(account, d, tenant, GrantTerm{FollowPoolExpiry: true}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	active, standby, short := grant(a), grant(b), grant(c)
	p, err := f.st.PreviewPoolDelete(pool)
	if err != nil || len(p.Active) != 1 || p.Active[0].ID != active.ID || len(p.Standby) != 1 || p.Standby[0].ID != standby.ID || len(p.Shortened) != 1 || p.Shortened[0].ID != short.ID || p.Shortened[0].NewEndsAt != f.unix(time.Hour) || len(p.Bindings) != 1 {
		t.Fatal(p, err)
	}
	m, err := f.st.PreviewPoolMembershipChange(pool, []string{c, a})
	if err != nil || len(m.Active) != 0 || len(m.Standby) != 1 || len(m.Shortened) != 0 {
		t.Fatal(m, err)
	}
	u, err := f.st.PreviewTenantPoolUnbind(tenant, pool)
	if err != nil || len(u.Active) != 1 || len(u.Shortened) != 1 || u.ImpactDigest == p.ImpactDigest {
		t.Fatal(u, err)
	}
	var stale *PoolConflict
	if _, err = f.st.DeletePoolConfirmed(pool, "", "platform"); !errors.As(err, &stale) || !errors.Is(err, ErrConflict) || stale.Impact.ImpactDigest != p.ImpactDigest {
		t.Fatal(stale, err)
	}
	if _, _, err = f.st.ReleaseGrant(standby.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}
	var count, wipes int
	if err = f.st.db.QueryRow("SELECT count(*) FILTER(WHERE kind='revoke_standby'),count(*) FILTER(WHERE kind='wipe') FROM token_events WHERE account_id=?", b).Scan(&count, &wipes); err != nil || count != 1 || wipes != 0 {
		t.Fatal(count, wipes, err)
	}
	replacement := grant(b)
	if _, err = f.st.DeletePoolConfirmed(pool, p.ImpactDigest, "platform"); !errors.As(err, &stale) || stale.Impact.Standby[0].ID != replacement.ID {
		t.Fatal("same counts changed IDs", err)
	}
	if _, err = f.st.DeletePoolConfirmed(pool, stale.Impact.ImpactDigest, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.st.ReleaseGrant(active.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}
	if err = f.st.db.QueryRow("SELECT count(*) FROM token_events WHERE kind='wipe' AND account_id=?", a).Scan(&wipes); err != nil || wipes != 1 {
		t.Fatal(wipes, err)
	}
}

func TestDeleteEnforcedPoolAndVersion(t *testing.T) {
	f := newPoolFixture(t)
	a := f.account("one", GrantShare)
	pool := f.pool("pool", a)
	tenant := f.tenant("budget", TenantPoolInput{PoolID: pool})
	p, err := f.st.PreviewPoolMembershipChange(pool, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.st.UpdatePool(pool, "modified", "", nil, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.st.UpdatePoolConfirmed(pool, "stale", "", []string{}, p.Version, p.ImpactDigest, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	in := BudgetInput{TenantID: tenant, Scope: "pool", State: "enforce", TargetID: pool, BudgetPolicy: BudgetPolicy{Mode: "tokens", Tokens: 100, Period: "week"}}
	if _, err = f.st.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	p, err = f.st.PreviewPoolDelete(pool)
	if err != nil || len(p.EnforceRules) != 1 {
		t.Fatal(p, err)
	}
	var blocked *PoolConflict
	if _, err = f.st.DeletePoolConfirmed(pool, p.ImpactDigest, "platform"); !errors.As(err, &blocked) || blocked.Code != "pool_enforced" {
		t.Fatal(err)
	}
	if err = f.st.DeletePool(pool, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

func TestBudgetExhaustionRearmedOnlyOnRecovery(t *testing.T) {
	f := newUsageFixture(t, 1)
	in := allocation(f, 100)
	if _, err := f.st.ChangeBudget(in, "platform"); err != nil {
		t.Fatal(err)
	}
	b := syncBudgetFixture(t, f.st, 100, 1)
	if b.ExhaustionSeq != 1 {
		t.Fatal(b)
	}
	if err := f.st.ApplyBudgetTotals([]Budget{b}, []budget.Total{{Unknown: true, Revision: 2}}, "ledger-1", f.now.Unix(), nil); err != nil {
		t.Fatal(err)
	}
	if rows, err := f.st.Budgets(f.tenant); err != nil || rows[0].ReviewReason != "unknown" || rows[0].ExhaustionSeq != 1 {
		t.Fatal(rows, err)
	}
	b = syncBudgetFixture(t, f.st, 101, 3)
	if b.ExhaustionSeq != 1 {
		t.Fatal(b)
	}
	in.Version, in.Extra, in.Reason = b.Version, 50, "补额"
	change, err := f.st.ChangeBudget(in, "platform")
	if err != nil || change.Budget.ExtraExpiresAt != b.ResetAt || change.Budget.ExhaustionSeq != 1 {
		t.Fatal(change, err)
	}
	b = syncBudgetFixture(t, f.st, 150, 4)
	if b.ExhaustionSeq != 2 {
		t.Fatal(b)
	}
	in.Version = b.Version
	in.BudgetPolicy = BudgetPolicy{Mode: "plan", Period: "week", Plan: "pro100", BasisPoints: 10000}
	for _, in.Preview = range []bool{true, false} {
		if _, err = f.st.ChangeBudget(in, "platform"); DenialCode(err) != "missing_baseline" {
			t.Fatal(err)
		}
	}
}

func TestScopedHistoryAndVersionedReport(t *testing.T) {
	f := newPoolFixture(t)
	tenant := f.tenant("history")
	for i, owner := range []string{tenant, tenant, "elsewhere"} {
		if _, _, err := f.st.CreateReport(fmt.Sprint(i), ClientReport{TenantID: owner, DeviceID: "fixture", Kind: "manual", Payload: []byte("{}")}); err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if _, err := f.st.CreateSwapRequest(SwapRequest{TenantID: owner, Status: SwapRejected, TriggerSource: SwapSourcePortal, ProbeDetail: "internal", ResolutionNote: "declined"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	reports, total, err := f.st.ReportsPage(ReportFilter{Tenant: tenant, Limit: 1}, 1)
	if err != nil || total != 2 || len(reports) != 1 || reports[0].Count != 2 {
		t.Fatal(reports, total, err)
	}
	r := reports[0]
	note := "saved"
	if err = f.st.ChangeReportVersioned("platform", "client_report.update", r.ID, nil, &note, r.Version); err != nil {
		t.Fatal(err)
	}
	if err = f.st.ChangeReportVersioned("platform", "client_report.delete", r.ID, nil, nil, r.Version); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	logs, total, err := f.st.AuditLogsPage(HistoryFilter{TenantID: tenant, TargetType: "client_report", Limit: 1, Offset: 1})
	if err != nil || len(logs) != 1 || total != 2 {
		t.Fatal(logs, total, err)
	}
	swaps, total, err := f.st.SwapRequestsPage(HistoryFilter{TenantID: tenant, Status: SwapRejected, Limit: 1, Offset: 1})
	if err != nil || len(swaps) != 1 || total != 2 || swaps[0].ProbeDetail != "" || swaps[0].ResolutionNote != "declined" {
		t.Fatal(swaps, total, err)
	}
	if logs, total, err = f.st.AuditLogsPage(HistoryFilter{TenantID: tenant, TargetType: "client_report", Offset: 3}); err != nil || len(logs) != 0 || total != 2 {
		t.Fatal(logs, total, err)
	}
}

func TestDeviceCertValidityFollowsPin(t *testing.T) {
	f := newPoolFixture(t)
	d := f.device(f.tenant("certs"))
	if err := f.st.RecordDeviceCertValidity(d, "fp-pool-1", f.now.Unix(), f.unix(time.Hour)); err != nil {
		t.Fatal(err)
	}
	snap, err := f.st.BuildSnapshot("platform", "", "", nil)
	if err != nil || snap.Devices[0].CertExpiresAt != FormatTime(f.unix(time.Hour)) {
		t.Fatal(err)
	}
	if err = f.st.RenewDeviceCert(d, "fp-pool-1", "next"); err != nil {
		t.Fatal(err)
	}
	if err = f.st.RecordDeviceCertValidity(d, "fp-pool-1", 1, 2); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	dev, err := f.st.LookupActiveDeviceByCert("next")
	if err != nil || dev.CertExpiresAt != 0 || dev.CertIssuedAt != 0 {
		t.Fatal(err)
	}
}

func TestSafeguardMigrationIsIdempotent(t *testing.T) {
	f := newUsageFixture(t, 1)
	if _, err := f.st.ChangeBudget(allocation(f, 10), "platform"); err != nil {
		t.Fatal(err)
	}
	syncBudgetFixture(t, f.st, 10, 1)
	if _, err := f.st.db.Exec(`
 DROP TRIGGER budget_exhaustion;
 DROP TRIGGER pool_edit_version;
 DROP TRIGGER pool_member_added;
 DROP TRIGGER pool_member_removed;
 ALTER TABLE budget_rules DROP COLUMN exhaustion_seq;
 ALTER TABLE budget_rules DROP COLUMN exhaustion_latched;
 ALTER TABLE pools DROP COLUMN version;
 ALTER TABLE client_reports DROP COLUMN version;
 ALTER TABLE devices DROP COLUMN cert_issued_at;
 ALTER TABLE devices DROP COLUMN cert_expires_at;`); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := f.st.initialize(); err != nil {
			t.Fatal(err)
		}
		b := syncBudgetFixture(t, f.st, 10, int64(i+2))
		if b.ExhaustionSeq != 1 {
			t.Fatalf("startup %d: got %d", i, b.ExhaustionSeq)
		}
		if _, err := f.st.BuildSnapshot("platform", "", "", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.Reports(ReportFilter{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAdminSensitiveChangesHaveSeparateAuditEntries(t *testing.T) {
	f := newPoolFixture(t)
	id := f.tenant("operator")
	admin := true
	input := TenantInput{Name: "operator", MaxDevices: 10, IsAdmin: &admin, Password: "new-secret-value"}
	if err := f.st.UpdateTenant(id, input, "admin:author"); err != nil {
		t.Fatal(err)
	}
	input.Password = ""
	if err := f.st.UpdateTenant(id, input, "admin:author"); err != nil {
		t.Fatal(err)
	}
	entries, _, err := f.st.AuditLogsPage(HistoryFilter{TenantID: id})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, v := range entries {
		if v.Actor != "admin:author" {
			continue
		}
		counts[v.Action]++
		if strings.Contains(v.Detail, "new-secret-value") || v.Action == "重置密码" && v.Detail != "" ||
			v.Action == "变更管理员权限" && v.Detail != "普通用户 → 管理员" {
			t.Fatal(v.Action)
		}
	}
	if counts["重置密码"] != 1 || counts["变更管理员权限"] != 1 {
		t.Fatal(counts)
	}
}

func TestTokenHistoryBeyondSnapshot(t *testing.T) {
	f := newPoolFixture(t)
	id := f.account("历史样本", GrantShare)
	for i := range 154 {
		if _, err := f.st.db.Exec("INSERT INTO token_events(id,account_id,generation,source,kind,detail,at) VALUES(?,?,?,'test','error','Bearer sensitive',?)", fmt.Sprint(i), id, i, f.st.Now().Unix()+1); err != nil {
			t.Fatal(err)
		}
	}
	if _, total, err := f.st.TokenEventsPage(HistoryFilter{Query: "sensitive"}); err != nil || total != 0 {
		t.Fatal("matched redacted detail", total, err)
	}
	for _, query := range []string{"历史样本", "异常", ""} {
		list, count, err := f.st.TokenEventsPage(HistoryFilter{Query: query, Offset: 150, Limit: 2})
		if err != nil || count < 154 || len(list) != 2 || list[0].Generation != 3 || list[1].Generation != 2 || strings.Contains(list[0].Detail, "sensitive") {
			t.Fatal(list, count, err)
		}
	}
}

func TestLegacySwapAuditRecoversMatchingNote(t *testing.T) {
	f := newPoolFixture(t)
	id := f.tenant("legacy-review")
	req, err := f.st.CreateSwapRequest(SwapRequest{TenantID: id, TriggerSource: SwapSourcePortal})
	if err != nil {
		t.Fatal(err)
	}
	note := strings.Repeat("字", 120) + "末尾"
	if err = f.st.ResolveSwapRequest(req.ID, SwapRejected, "", note, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.st.db.Exec("UPDATE audit_logs SET detail=substr(detail,1,120) WHERE target_id=?", req.ID); err != nil {
		t.Fatal(err)
	}
	logs, n, err := f.st.AuditLogsPage(HistoryFilter{TenantID: id, Query: "末尾"})
	if err != nil || n != 1 || logs[0].Detail != note {
		t.Fatal(logs, err)
	}
}

// Two pools cover one account. Each unbinding alone keeps the grant alive.
func TestUnbindReviewCoversTheWholeEdit(t *testing.T) {
	f := newPoolFixture(t)
	account, other := f.account("both", GrantShare), f.account("later", GrantShare)
	one, two, late := f.pool("one", account), f.pool("two", account), f.pool("late", other)
	tenant := f.tenant("joint", TenantPoolInput{PoolID: one}, TenantPoolInput{PoolID: two})
	device := f.device(tenant)
	if _, _, err := f.st.CreateShareGrantTerm(account, device, tenant, GrantTerm{FollowPoolExpiry: true}, "platform"); err != nil {
		t.Fatal(err)
	}
	preview := func(pool string, others ...string) PoolImpact {
		t.Helper()
		p, err := f.st.PreviewTenantPoolUnbind(tenant, pool, others...)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if alone := preview(one); len(alone.Active) != 0 {
		t.Fatal(alone)
	}
	a, b := preview(one, two), preview(two, one)
	if len(a.Active) != 1 || len(b.Active) != 1 {
		t.Fatal("joint loss not shown", a, b)
	}
	save := func(digests map[string]string, pools ...TenantPoolInput) error {
		return f.st.UpdateTenant(tenant, TenantInput{Name: "joint", MaxDevices: 3, Pools: append([]TenantPoolInput{}, pools...), UnbindDigests: digests}, "platform")
	}
	bound := func() int {
		t.Helper()
		var n int
		if err := f.st.db.QueryRow(`SELECT count(*) FROM tenant_pools WHERE tenant_id=?`, tenant).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var conflict *PoolConflict
	// Reviewed one at a time, the loss was never shown.
	if err := save(map[string]string{one: preview(one).ImpactDigest, two: preview(two).ImpactDigest}); !errors.As(err, &conflict) || bound() != 2 {
		t.Fatal(err, bound())
	}
	// Somebody binds another pool while the reviewed edit is open.
	if err := save(nil, TenantPoolInput{PoolID: one}, TenantPoolInput{PoolID: two}, TenantPoolInput{PoolID: late}); err != nil {
		t.Fatal(err)
	}
	reviewed := map[string]string{one: a.ImpactDigest, two: b.ImpactDigest}
	if err := save(reviewed); !errors.As(err, &conflict) || conflict.Impact.PoolID != late || bound() != 3 {
		t.Fatal(err, conflict, bound())
	}
	if err := save(map[string]string{}, TenantPoolInput{PoolID: one}, TenantPoolInput{PoolID: two}); !errors.As(err, &conflict) || bound() != 3 {
		t.Fatal("an edit that removes nothing on screen dropped a new binding", err)
	}
	if err := save(reviewed, TenantPoolInput{PoolID: late}); err != nil || bound() != 1 {
		t.Fatal(err, bound())
	}
}
