package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func deletionOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func deletionCount(t *testing.T, s *Store, want int, query string, args ...any) {
	t.Helper()
	var n int
	deletionOK(t, s.db.QueryRow(query, args...).Scan(&n))
	if n != want {
		t.Fatalf("got %d, want %d from %s", n, want, query)
	}
}

func deleteForTest(t *testing.T, s *Store, id string) AccountDeletion {
	t.Helper()
	p, err := s.PreviewAccountDeletion(id)
	deletionOK(t, err)
	r, err := s.ConfirmAccountDeletion(id, "platform:test", DeletionInput{ImpactVersion: p.ImpactVersion, Reason: "退役"})
	deletionOK(t, err)
	if r.DeletedAt == "" || r.Replayed || r.ID != id {
		t.Fatal("missing deletion", r)
	}
	return r
}

func TestAccountDeletionPreviewConflictRollbackAndReplay(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	x := f.account("retire", GrantShare)
	pool := f.pool("one", x)
	tenant := f.tenant("removal", TenantPoolInput{PoolID: pool})
	d := f.device(tenant)
	deletionOK(t, s.UseProtocolV2(d))
	g, _, err := s.CreateShareGrant(x, d, "", 60, "platform")
	deletionOK(t, err)
	deletionOK(t, s.RecordGrantPush(g.ID))
	if err = s.DeleteAccount(x, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy active delete: %v", err)
	}
	var hooks atomic.Int32
	s.SetOnGrantActivity(func(e GrantActivityEvent) {
		if e.Action == GrantActivityRevoked {
			hooks.Add(1)
		}
	})
	p, err := s.PreviewAccountDeletion(x)
	deletionOK(t, err)
	if len(p.Users) != 1 || len(p.Users[0].Devices) != 1 || p.Users[0].Devices[0].GrantID != g.ID || !p.Pools[0].NoAvailable || len(p.ImpactVersion) != 64 || p.DeletedAt != "" {
		t.Fatal(p)
	}
	unchanged := func() {
		t.Helper()
		deletionCount(t, s, 1, "SELECT count(*) FROM accounts WHERE id=? AND deleted_at=0 AND length(enc_tokens)>0", x)
		deletionCount(t, s, 1, "SELECT count(*) FROM grants WHERE id=? AND status='active'", g.ID)
		deletionCount(t, s, 1, "SELECT count(*) FROM pool_accounts WHERE account_id=?", x)
		for _, table := range []string{"account_deletions", "token_revocations"} {
			deletionCount(t, s, 0, "SELECT count(*) FROM "+table)
		}
		deletionCount(t, s, 0, "SELECT count(*) FROM audit_logs WHERE action='删除账号'")
		if hooks.Load() != 0 {
			t.Fatal("revocation hook fired without commit")
		}
	}
	unchanged()
	f.now = f.now.Add(15 * time.Second)
	deletionOK(t, s.RecordClientPresence(d, "unconfirmed"))
	deletionOK(t, s.SaveAccountQuota(x, QuotaSnapshot{Allowed: true, PrimaryUsedPercent: 10}))
	next, err := s.PreviewAccountDeletion(x)
	deletionOK(t, err)
	if next.ImpactVersion != p.ImpactVersion || next.Users[0].Devices[0].LastSeenAt == p.Users[0].Devices[0].LastSeenAt {
		t.Fatal("heartbeat or quota affected impact digest")
	}
	d2 := f.device(tenant)
	if _, _, err = s.CreateShareGrant(x, d2, "", 60, "platform"); err != nil {
		t.Fatal(err)
	}
	in := DeletionInput{ImpactVersion: p.ImpactVersion, Reason: "测试内部原因"}
	if _, err = s.ConfirmAccountDeletion(x, "platform:old", in); !errors.Is(err, ErrDeletionChanged) {
		t.Fatal("stale confirmation", err)
	}
	unchanged()
	p, err = s.PreviewAccountDeletion(x)
	deletionOK(t, err)
	in.ImpactVersion = p.ImpactVersion
	_, err = s.db.Exec(`CREATE TRIGGER simulate_failure BEFORE UPDATE OF deleted_at ON accounts BEGIN SELECT RAISE(ABORT,'test-failure'); END`)
	deletionOK(t, err)
	if _, err = s.ConfirmAccountDeletion(x, "platform:test", in); err == nil {
		t.Fatal("expected injected failure")
	}
	unchanged()
	_, err = s.db.Exec("DROP TRIGGER simulate_failure")
	deletionOK(t, err)
	var wg sync.WaitGroup
	var committed atomic.Int32
	for range 5 {
		wg.Go(func() {
			r, e := s.ConfirmAccountDeletion(x, "platform:test", in)
			if e != nil || r.Actor != "platform:test" || r.Reason != in.Reason || r.DeletedAt == "" || r.RevokeStatus != "pending" {
				t.Errorf("confirm: %v %#v", e, r)
			}
			if !r.Replayed {
				committed.Add(1)
			}
		})
	}
	wg.Wait()
	if committed.Load() != 1 || hooks.Load() != 2 {
		t.Fatal("unexpected commit or notification count", committed.Load(), hooks.Load())
	}
	deletionCount(t, s, 1, "SELECT count(*) FROM account_deletions")
	deletionCount(t, s, 1, "SELECT count(*) FROM token_revocations")
	deletionCount(t, s, 1, "SELECT count(*) FROM audit_logs WHERE action='删除账号'")
	deletionCount(t, s, 2, "SELECT count(*) FROM grants WHERE status='revoked' AND return_outcome='account_deleted'")
	deletionCount(t, s, 0, "SELECT count(*) FROM pool_accounts WHERE account_id=?", x)
	if _, err := s.GetAccount(x); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal("account not retired", err)
	}
	if err = s.PreparePush(d, g.ID, g.DeviceSeq, 1); err == nil {
		t.Fatal("queued delivery survived removal")
	}
	v, err := s.CheckContact(d, Contact{Type: "verify", Intent: "resume", GrantID: g.ID, AccountID: x, Mode: GrantShare})
	if err != nil || v.Decision != "revoked" {
		t.Fatal("stale contact", v, err)
	}
	usage, err := s.LookupGrantsForUsage(d, []string{g.ID})
	if err != nil || usage[g.ID].ClosedAt != f.unix(0) {
		t.Fatal("lost historical coverage", usage, err)
	}
	for _, role := range []string{"tenant", "platform"} {
		id := tenant
		if role == "platform" {
			id = ""
		}
		snap := mustSnap(t, s, role, id)
		if len(snap.Accounts) != 0 || len(snap.Grants) != 0 || len(snap.Devices) != 2 {
			t.Fatal("retired account still in inventory", role)
		}
		raw, _ := json.Marshal(snap)
		if role == "tenant" && (bytes.Contains(raw, []byte(in.Reason)) || bytes.Contains(raw, []byte("retire@example.com"))) {
			t.Fatal("admin history visible in customer snapshot")
		}
	}
}

func TestAccountDeletionReadOnlyHistoryAndLateWriters(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	x := f.account("history", GrantShare)
	other, _, _, err := s.UpsertAccount(AccountUpsertInput{Email: "other@example.com", ChatGPTAccountID: "cg-history", ChatGPTUserID: "u-other", Bundle: vault.TokenBundle{RefreshToken: "separate"}})
	deletionOK(t, err)
	pool := f.pool("old", x)
	u := f.tenant("fixed")
	d := f.device(u)
	in := TenantInput{Name: "fixed", Status: "active", MaxDevices: 3, Mode: &TenantModeConfig{AccessMode: AccessSingle, SingleAccountID: x}}
	deletionOK(t, s.UpdateTenant(u, in, "platform"))
	deleteForTest(t, s, x)
	in.Mode.SingleAccountID = ""
	in.Name = "updated"
	deletionOK(t, s.UpdateTenant(u, in, "platform"))
	in.Username, in.Password, in.Name = "newfixed", "password-test", "newfixed"
	if _, err = s.CreateTenant(in, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal("created blank single account", err)
	}
	res, err := s.db.Exec("UPDATE accounts SET mode='idle' WHERE id=?", x)
	deletionOK(t, err)
	if n, err := res.RowsAffected(); err != nil || n != 0 {
		t.Fatal("retired row changed", n, err)
	}
	for _, q := range []string{"DELETE FROM accounts WHERE id=?", "UPDATE tenants SET current_account_id=?", "UPDATE tenants SET single_account_id=?"} {
		if _, err = s.db.Exec(q, x); err == nil {
			t.Fatal("old version could write", q)
		}
	}
	if err = s.UpdatePool(pool, "changed", "", []string{other, x}, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("stale membership accepted", err)
	}
	deletionCount(t, s, 1, "SELECT count(*) FROM pools WHERE id=? AND name='old'", pool)
	deletionCount(t, s, 0, "SELECT count(*) FROM pool_accounts WHERE pool_id=?", pool)
	if _, _, err = s.CreateShareGrant(x, d, "", 30, "platform"); err == nil {
		t.Fatal("new grant accepted")
	}
	if _, _, _, err = s.UpsertAccount(AccountUpsertInput{ReauthAccountID: x, ChatGPTAccountID: "different"}); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal("relogin reported success", err)
	}
	if _, err = s.CommitServerRefresh(x, 1, vault.TokenBundle{RefreshToken: "stale"}, "", "", "", 0, ""); !errors.Is(err, ErrGenerationConflict) {
		t.Fatal("refresh wrote deleted account", err)
	}
	if _, err = s.ApplyAccountHealth(HealthUpdate{AccountID: x, Status: HealthBanned}); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal("health wrote deleted account", err)
	}
	if err = s.SaveAccountQuota(x, QuotaSnapshot{}); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal("quota write did not detect removal", err)
	}
	if _, err = s.MarkTeamLinkedBanned("cg-history", x, "test", ""); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal("workspace response applied", err)
	}
	h, err := s.GetAccountHealth(other)
	if err != nil || h.Status != HealthHealthy {
		t.Fatal("workspace peer changed", h, err)
	}
	deletionCount(t, s, 1, `SELECT count(*) FROM accounts WHERE id=? AND mode='needs_relogin' AND deleted_at<>0 AND refresh_owner='none'
 AND proxy_url='' AND length(enc_tokens)=0 AND chatgpt_account_id='' AND chatgpt_user_id='' AND rt_fingerprint='' AND has_refresh_token=0`, x)
	if _, _, _, err = s.UpsertAccount(AccountUpsertInput{Bundle: vault.TokenBundle{RefreshToken: "rt-history"}}); !errors.Is(err, ErrConflict) {
		t.Fatal("stale import", err)
	}
	if _, err = s.CreateExclusive(ExclusiveInput{Email: "history@example.com", Password: "test1234", TOTPSecret: demoExclusiveSeed, ValidDays: 2}, "platform"); err != nil {
		t.Fatal("retired email still reserved", err)
	}
}

func TestAccountDeletionBudgetSwapAndStandby(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	x, y := f.account("gone", GrantShare), f.account("stay", GrantShare)
	pool := f.pool("many", x, y)
	u := f.tenant("managed", TenantPoolInput{PoolID: pool})
	_, err := s.db.Exec("UPDATE tenants SET access_mode='pool_managed',current_account_id=? WHERE id=?", x, u)
	deletionOK(t, err)
	req := SwapRequest{TenantID: u, OldAccountID: x, TriggerSource: SwapSourcePortal}
	pending, err := s.CreateSwapRequest(req)
	deletionOK(t, err)
	other := f.tenant("standby")
	d := f.device(other)
	deletionOK(t, s.UseProtocolV2(d))
	active, _, err := s.CreateShareGrant(y, d, "", 30, "platform")
	deletionOK(t, err)
	standby, _, err := s.CreateShareGrant(x, d, "", 30, "platform")
	deletionOK(t, err)
	if standby.Status != GrantStatusStandby {
		t.Fatal("expected standby")
	}
	rule := BudgetInput{TenantID: u, Scope: "account", TargetID: x, State: "observe", BudgetPolicy: BudgetPolicy{Mode: "tokens", Period: "week", Tokens: 100}}
	change, err := s.ChangeBudget(rule, "platform")
	deletionOK(t, err)
	r := deleteForTest(t, s, x)
	if len(r.Budgets) != 1 || len(r.PendingRequests) != 1 || r.PendingRequests[0] != pending.ID || r.Pools[0].NoAvailable {
		t.Fatal(r)
	}
	if got, err := s.GetTenantAccess(u); err != nil || got.CurrentAccountID != "" {
		t.Fatal(got, err)
	}
	got, err := s.GetSwapRequest(pending.ID)
	if err != nil || got.Status != SwapFailed || got.ResolutionNote != "原账号已移除" {
		t.Fatal(got, err)
	}
	if _, err = s.CreateSwapRequest(req); !errors.Is(err, ErrCurrentChanged) {
		t.Fatal("stale request", err)
	}
	if _, _, err = s.CommitApprovedSwapTx(pending.ID, y, "", "admin"); !errors.Is(err, ErrConflict) {
		t.Fatal("stale approval", err)
	}
	list, err := s.Budgets(u)
	if err != nil || len(list) != 1 || !list[0].Deleted || list[0].State != "off" || list[0].Version != change.Budget.Version+1 {
		t.Fatal(list, err)
	}
	rule.Version = list[0].Version
	if _, err = s.ChangeBudget(rule, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatal("revived budget", err)
	}
	if g, valid, err := s.CheckActiveGrantValid(d); err != nil || !valid || g.ID != active.ID {
		t.Fatal("standby deletion affected live grant", g, err)
	}
	if ds, err := s.DispatchState(d); err != nil || !ds.Enabled {
		t.Fatal("unrelated login stopped", err)
	}
	tenantView := mustSnap(t, s, "tenant", u)
	if len(tenantView.SwapRequests) != 1 || tenantView.SwapRequests[0].OldAccountLabel != "已移除的账号" {
		t.Fatal(tenantView.SwapRequests)
	}
	adminView := mustSnap(t, s, "platform", "")
	if adminView.SwapRequests[0].OldAccountLabel != "已删除 · gone@example.com" {
		t.Fatal(adminView.SwapRequests)
	}
}

func TestAccountDeletionExclusiveAndDraft(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "owner")
	dev := f.device(u)
	id := f.assign(u, "oldcard", "plus")
	card, err := s.Exclusive(id)
	deletionOK(t, err)
	var path string
	var profile, login []byte
	deletionOK(t, s.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path))
	deletionOK(t, s.db.QueryRow("SELECT enc_profile,enc_tokens FROM exclusive_accounts WHERE id=?", id).Scan(&profile, &login))
	deletionOK(t, s.EnsureExclusiveDeviceGrant(u, dev))
	deletionCount(t, s, 1, "SELECT count(*) FROM accounts WHERE exclusive_id=?", id)
	_, err = s.ExclusiveSecret(u, dev, id, ExclusiveFieldPassword)
	deletionOK(t, err)
	before, err := s.PreviewAccountDeletion(id)
	deletionOK(t, err)
	if before.OwnerID != u || before.PasswordViewedAt == "" || before.ServiceEndsAt == "" || len(before.Users) != 1 || len(before.Users[0].Devices) != 1 {
		t.Fatal(before)
	}
	deletionCount(t, s, 1, "SELECT count(*) FROM exclusive_accounts WHERE id=? AND tenant_id=?", id, u)
	r := deleteForTest(t, s, id)
	if r.RevokeStatus != "pending" {
		t.Fatal(r.RevokeStatus)
	}
	deletionCount(t, s, 0, "SELECT count(*) FROM exclusive_accounts WHERE id=?", id)
	checkDeletionFiles(t, path, profile, login)
	if _, err = s.SaveExclusiveQuota(card, "plus", QuotaSnapshot{}, "", false); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal("stale quota did not report deletion", err)
	}
	if _, err = s.ExclusiveTokens(card); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal("stale maintenance read did not report deletion", err)
	}
	deletionCount(t, s, 1, "SELECT count(*) FROM accounts WHERE id=? AND exclusive_id IS NULL AND deleted_at<>0 AND email='oldcard@example.test'", id)
	if _, err = s.ExclusiveSecret(u, dev, id, ExclusiveFieldCode); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "已移除") {
		t.Fatal("old secret still readable", err)
	}
	if _, err = s.Exclusive(id); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal(err)
	}
	draft, err := s.CreateExclusive(ExclusiveInput{Email: "oldcard@example.test", Password: "new", TOTPSecret: demoExclusiveSeed, ValidDays: 2}, "platform")
	deletionOK(t, err)
	if r := deleteForTest(t, s, draft); r.RevokeStatus != "unavailable" {
		t.Fatal(r)
	}
	deletionCount(t, s, 0, "SELECT count(*) FROM accounts WHERE id=?", draft)
	deletionCount(t, s, 2, "SELECT count(*) FROM account_deletions")
	deletionCount(t, s, 0, "SELECT count(*) FROM pragma_foreign_key_check")
}

func TestDeletionRequiresFreshConsentAfterReauthorization(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	id := f.account("consent", GrantShare)
	initial, err := s.PreviewAccountDeletion(id)
	deletionOK(t, err)
	if !initial.RevokeAvailable {
		t.Fatal("not showing logout option")
	}
	a, b, err := s.GetAccountTokens(id)
	deletionOK(t, err)
	b.RefreshToken = "synthetic-rotation"
	_, err = s.CommitServerRefresh(id, a.Generation, b, a.Email, a.ChatGPTAccountID, a.PlanType, f.unix(9*time.Hour), "")
	deletionOK(t, err)
	rotated, err := s.PreviewAccountDeletion(id)
	deletionOK(t, err)
	if initial.ImpactVersion != rotated.ImpactVersion {
		t.Fatal("routine refresh invalidated preview")
	}
	for _, token := range []string{"simulated-new-consent", "simulated-new-consent-2"} {
		b.RefreshToken = token
		_, _, _, err = s.UpsertAccount(AccountUpsertInput{ReauthAccountID: id, Label: a.Label, Email: a.Email, ChatGPTAccountID: a.ChatGPTAccountID, ChatGPTUserID: a.ChatGPTUserID, PlanType: a.PlanType, ATExpiresAt: f.unix(9 * time.Hour), Bundle: b})
		deletionOK(t, err)
		if _, err = s.ConfirmAccountDeletion(id, "platform", DeletionInput{ImpactVersion: rotated.ImpactVersion}); !errors.Is(err, ErrDeletionChanged) {
			t.Fatal("stale consent accepted", err)
		}
		rotated, err = s.PreviewAccountDeletion(id)
		deletionOK(t, err)
	}
	deletionCount(t, s, 0, "SELECT count(*) FROM token_revocations")
}
