package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func addHealthAccount(t *testing.T, st *Store, label, cg string) string {
	t.Helper()
	id, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: label, ChatGPTAccountID: cg, ChatGPTUserID: "u-" + label,
		Bundle: vault.TokenBundle{AccessToken: "at-" + label, RefreshToken: "rt-" + label, ChatGPTAccountID: cg},
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAccessHealthMigrationDefaultsForLegacyRows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pre-modes.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
CREATE TABLE tenants (id TEXT PRIMARY KEY, name TEXT UNIQUE NOT NULL, key_hash TEXT UNIQUE NOT NULL,
  status TEXT NOT NULL DEFAULT 'active', plan_name TEXT NOT NULL DEFAULT 'Standard', max_devices INTEGER NOT NULL DEFAULT 10,
  max_shared_grants INTEGER NOT NULL DEFAULT 10, max_leases INTEGER NOT NULL DEFAULT 2, expires_at INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
CREATE TABLE pools (id TEXT PRIMARY KEY, name TEXT UNIQUE NOT NULL, description TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL);
INSERT INTO tenants(id,name,key_hash,created_at) VALUES('ten_old','Old','kh',1);
INSERT INTO pools(id,name,created_at) VALUES('pool_old','OldPool',1);`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	v, _ := vault.New(make([]byte, 32))
	st, err := Open(dbPath, v)
	if err != nil {
		t.Fatalf("migration: %v", err)
	}
	defer st.Close()
	ta, err := st.GetTenantAccess("ten_old")
	if err != nil || ta.AccessMode != AccessPoolFree || ta.SwapPolicy != SwapPolicyManual || ta.SwapDailyLimit != 3 ||
		len(ta.SwapAutoTriggers) != 3 || ta.SwapSilentAuto {
		t.Fatalf("legacy tenant defaults: %+v %v", ta, err)
	}
	snap, err := st.BuildSnapshot("platform", "", "", nil)
	if err != nil || len(snap.Pools) != 1 || !snap.Pools[0].ShowActiveUsers || snap.Tenants[0].AccessMode != AccessPoolFree {
		t.Fatalf("legacy snapshot: %+v %v", snap.Pools, err)
	}
	// Reopening is idempotent.
	st.Close()
	st2, err := Open(dbPath, v)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
}

func TestShowActiveUsersNeverLeaksToTenants(t *testing.T) {
	st := openTestStore(t)
	shown := addHealthAccount(t, st, "shown", "cg-1")
	hidden := addHealthAccount(t, st, "hidden", "cg-2")
	pShown, _ := st.CreatePool("shown", "", []string{shown}, "platform")
	pHidden, _ := st.CreatePool("hidden", "", []string{hidden}, "platform")
	if err := st.SetPoolShowActiveUsers(pHidden, false); err != nil {
		t.Fatal(err)
	}
	ten, _ := st.CreateTenant(TenantInput{Name: "T", Username: "tu", Password: "password-123", MaxDevices: 5, PoolIDs: []string{pShown, pHidden}}, "platform")
	other, _ := st.CreateTenant(TenantInput{Name: "O", Username: "ou", Password: "password-123", MaxDevices: 5, PoolIDs: []string{pShown, pHidden}}, "platform")
	for _, tid := range []string{ten, other} {
		d := registerTestDevice(t, st, tid)
		for _, acc := range []string{shown, hidden} {
			if _, _, err := st.CreateShareGrant(acc, d.ID, "", 60, "platform"); err != nil {
				t.Fatal(err)
			}
		}
	}
	snap, err := st.BuildSnapshot("tenant", ten, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range snap.Accounts {
		switch a.ID {
		case shown:
			if !a.ShowActiveUsers || a.ActiveUsers != 2 {
				t.Fatalf("visible pool: %+v", a)
			}
		case hidden:
			if a.ShowActiveUsers || a.ActiveUsers != 0 {
				t.Fatalf("hidden pool leaked active users: %+v", a)
			}
		}
	}
	if a := mustFindAccount(t, mustSnap(t, st, "platform", ""), hidden); !a.ShowActiveUsers || a.ActiveUsers != 0 || a.ActiveGrants != 2 {
		t.Fatalf("standby grants must not count as active users: %+v", a)
	}
}

func TestAuditLogsArePlatformOnly(t *testing.T) {
	st := openTestStore(t)
	acc := addHealthAccount(t, st, "audit", "cg-audit")
	pool, err := st.CreatePool("audit", "", []string{acc}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	ten, err := st.CreateTenant(TenantInput{Name: "AuditT", Username: "audit-u", Password: "password-123", MaxDevices: 5, PoolIDs: []string{pool}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	d := registerTestDevice(t, st, ten)
	if _, _, err := st.CreateShareGrant(acc, d.ID, "", 60, "platform"); err != nil {
		t.Fatal(err)
	}

	platform := mustSnap(t, st, "platform", "")
	tenantRows := 0
	for _, l := range platform.AuditLogs {
		if l.TenantID == ten {
			tenantRows++
		}
	}
	if len(platform.AuditLogs) == 0 || tenantRows == 0 {
		t.Fatalf("platform snapshot must include audit logs (total=%d tenant=%d)", len(platform.AuditLogs), tenantRows)
	}

	tenant := mustSnap(t, st, "tenant", ten)
	if tenant.AuditLogs == nil || len(tenant.AuditLogs) != 0 {
		t.Fatalf("tenant snapshot must carry an empty audit list, got %+v", tenant.AuditLogs)
	}
	raw, err := json.Marshal(tenant)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"auditLogs":[]`) {
		t.Fatalf("tenant JSON must encode auditLogs as []: %s", raw)
	}
}

func mustSnap(t *testing.T, st *Store, role, tenant string) DashboardSnapshot {
	t.Helper()
	snap, err := st.BuildSnapshot(role, tenant, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func mustFindAccount(t *testing.T, snap DashboardSnapshot, id string) AccountSnapshot {
	t.Helper()
	for _, a := range snap.Accounts {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("account %s not in snapshot", id)
	return AccountSnapshot{}
}

func TestTenantModesSnapshotScopeAndValidation(t *testing.T) {
	st := openTestStore(t)
	single := addHealthAccount(t, st, "single", "cg-s")
	pooled := addHealthAccount(t, st, "pooled", "cg-p")
	pool, _ := st.CreatePool("p", "", []string{pooled}, "platform")
	if _, err := st.CreateTenant(TenantInput{Name: "bad", Username: "bad", Password: "password-123",
		Mode: &TenantModeConfig{AccessMode: AccessSingle}}, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("single without an account must fail: %v", err)
	}
	ten, err := st.CreateTenant(TenantInput{Name: "S", Username: "su", Password: "password-123", PoolIDs: []string{pool},
		Mode: &TenantModeConfig{AccessMode: AccessSingle, SingleAccountID: single, SwapAutoTriggers: []string{"banned", "bogus", "banned"}}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	snap := mustSnap(t, st, "tenant", ten)
	if len(snap.Accounts) != 1 || snap.Accounts[0].ID != single || len(snap.Pools) != 0 || snap.Accounts[0].ShowActiveUsers {
		t.Fatalf("single tenant scope: %+v", snap.Accounts)
	}
	ts := snap.Tenants[0]
	if ts.AccessMode != AccessSingle || ts.SingleAccountLabel != TenantAccountName("") || len(ts.SwapAutoTriggers) != 1 {
		t.Fatalf("tenant mode snapshot: %+v", ts.TenantModeSnapshot)
	}
	ids, _ := st.ListTenantVisibleAccountIDs(ten)
	if len(ids) != 1 || ids[0] != single {
		t.Fatalf("visible ids: %v", ids)
	}
	// nil Mode keeps the stored configuration on update.
	if err := st.UpdateTenant(ten, TenantInput{Name: "S2", Status: "active", MaxDevices: 3}, "platform"); err != nil {
		t.Fatal(err)
	}
	if ta, _ := st.GetTenantAccess(ten); ta.AccessMode != AccessSingle || ta.SingleAccountID != single {
		t.Fatalf("nil mode must not reset: %+v", ta)
	}
	// Tenant health wording is sanitized.
	if _, err := st.ApplyAccountHealth(HealthUpdate{AccountID: single, Status: HealthBanned, Code: "deactivated_workspace", Reason: "proxy http://u:p@x"}); err != nil {
		t.Fatal(err)
	}
	a := mustSnap(t, st, "tenant", ten).Accounts[0]
	if a.HealthStatus != HealthBanned || a.HealthReason != "账号异常" || a.HealthCode != "" || a.HealthProbeLevel != "" {
		t.Fatalf("tenant health leak: %+v", a.AccountHealthSnapshot)
	}
	if p := mustFindAccount(t, mustSnap(t, st, "platform", ""), single); p.HealthCode != "deactivated_workspace" {
		t.Fatalf("platform health: %+v", p.AccountHealthSnapshot)
	}
}

func TestPickManagedAccountSkipsUnhealthy(t *testing.T) {
	st := openTestStore(t)
	now := time.Unix(1_900_000_000, 0)
	st.SetClock(func() time.Time { return now })
	ids := map[string]string{}
	for _, l := range []string{"banned", "invalid", "down", "limited", "expired-limit", "busy", "free"} {
		ids[l] = addHealthAccount(t, st, l, "cg-"+l)
	}
	all := []string{}
	for _, id := range ids {
		all = append(all, id)
	}
	pool, _ := st.CreatePool("p", "", all, "platform")
	ten, _ := st.CreateTenant(TenantInput{Name: "M", Username: "mu", Password: "password-123", MaxDevices: 5, PoolIDs: []string{pool},
		Mode: &TenantModeConfig{AccessMode: AccessPoolManaged}}, "platform")
	for l, status := range map[string]string{"banned": HealthBanned, "invalid": HealthAuthInvalid, "down": HealthDowngraded} {
		st.ApplyAccountHealth(HealthUpdate{AccountID: ids[l], Status: status})
	}
	st.ApplyAccountHealth(HealthUpdate{AccountID: ids["limited"], Status: HealthRateLimited, ResetAt: now.Unix() + 600})
	st.ApplyAccountHealth(HealthUpdate{AccountID: ids["expired-limit"], Status: HealthRateLimited, ResetAt: now.Unix() - 1})
	d := registerTestDevice(t, st, ten)
	if _, _, err := st.CreateShareGrant(ids["busy"], d.ID, "", 60, "platform"); err != nil {
		t.Fatal(err)
	}
	got, err := st.PickManagedAccount(ten)
	if err != nil || (got != ids["free"] && got != ids["expired-limit"]) {
		t.Fatalf("picked %s (%v)", got, err)
	}
	if got, err := st.PickManagedAccount(ten, ids["free"], ids["expired-limit"]); err != nil || got != ids["busy"] {
		t.Fatalf("fallback to least busy healthy account: %s %v", got, err)
	}
	if _, err := st.PickManagedAccount(ten, ids["free"], ids["expired-limit"], ids["busy"]); !errors.Is(err, ErrConflict) {
		t.Fatalf("no candidate: %v", err)
	}
	if alt, err := st.FindAlternativeShareAccount(ten, ids["busy"]); err != nil || alt == ids["banned"] || alt == ids["limited"] {
		t.Fatalf("alternative share: %s %v", alt, err)
	}
	if err := st.SetTenantCurrentAccount(ten, "", ids["banned"], "platform"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTenantCurrentAccount(ten, "", ids["free"], "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("CAS must reject a stale expectation: %v", err)
	}
	outside := addHealthAccount(t, st, "outside", "cg-out")
	if err := st.SetTenantCurrentAccount(ten, ids["banned"], outside, "platform"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("current account must belong to the pools: %v", err)
	}
}

func TestSwapRequestLifecycle(t *testing.T) {
	st := openTestStore(t)
	acc := addHealthAccount(t, st, "a", "cg-a")
	ten, _ := st.CreateTenant(TenantInput{Name: "M", Username: "mu", Password: "password-123"}, "platform")
	r, err := st.CreateSwapRequest(SwapRequest{TenantID: ten, OldAccountID: acc, TriggerSource: SwapSourcePortal, Reason: "慢",
		ProbeLevel: "l2_usage", ProbeHealthStatus: HealthHealthy, ProbeDetail: "L2 · healthy"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSwapRequest(SwapRequest{TenantID: ten, TriggerSource: "bogus"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad source: %v", err)
	}
	if p, _ := st.FindPendingSwapRequest(ten); p == nil || p.ID != r.ID {
		t.Fatalf("pending lookup: %+v", p)
	}
	if busy, _ := st.RecentSwapDecision(ten, acc); !busy {
		t.Fatal("pending request must block silent swaps")
	}
	if err := st.ResolveSwapRequest(r.ID, SwapRejected, "", "ok", "platform"); err != nil {
		t.Fatal(err)
	}
	if err := st.ResolveSwapRequest(r.ID, SwapApproved, "", "", "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("double resolve: %v", err)
	}
	if busy, _ := st.RecentSwapDecision(ten, acc); !busy {
		t.Fatal("a recent rejection must block silent swaps for this account")
	}
	if n, _ := st.CountAutoSwaps(ten); n != 0 {
		t.Fatalf("auto swaps: %d", n)
	}
	snap := mustSnap(t, st, "platform", "")
	if len(snap.SwapRequests) != 1 || snap.SwapRequests[0].Status != SwapRejected || snap.SwapRequests[0].OldAccountLabel != "a" {
		t.Fatalf("snapshot swaps: %+v", snap.SwapRequests)
	}
}

func TestTenantViewsShowEmailNotAdminLabel(t *testing.T) {
	st := openTestStore(t)
	const note, email = "admin note ----secret", "user@example.com"
	acc, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: note, Email: email, ChatGPTAccountID: "cg-n", ChatGPTUserID: "u-n", PlanType: "plus",
		Bundle: vault.TokenBundle{AccessToken: "at-n", RefreshToken: "rt-n", ChatGPTAccountID: "cg-n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ten, err := st.CreateTenant(TenantInput{Name: "N", Username: "nu", Password: "password-123", MaxDevices: 2, MaxSharedGrants: 2,
		Mode: &TenantModeConfig{AccessMode: AccessSingle, SingleAccountID: acc}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSwapRequest(SwapRequest{TenantID: ten, OldAccountID: acc, TriggerSource: SwapSourcePortal}); err != nil {
		t.Fatal(err)
	}
	dev := registerTestDevice(t, st, ten)
	if _, _, err := st.CreateShareGrant(acc, dev.ID, "", 60, "platform"); err != nil {
		t.Fatal(err)
	}

	snap := mustSnap(t, st, "tenant", ten)
	if len(snap.Accounts) != 1 || snap.Accounts[0].Label != email || snap.Accounts[0].Email != email {
		t.Fatalf("tenant account: %+v", snap.Accounts)
	}
	if got := snap.Tenants[0].SingleAccountLabel; got != email {
		t.Fatalf("tenant single account label: %q", got)
	}
	if len(snap.Grants) != 1 || snap.Grants[0].AccountLabel != email {
		t.Fatalf("tenant grants: %+v", snap.Grants)
	}
	if len(snap.SwapRequests) != 1 || snap.SwapRequests[0].OldAccountLabel != email {
		t.Fatalf("tenant swap history: %+v", snap.SwapRequests)
	}
	grants, err := st.ListOpenGrantsForDevice(dev.ID)
	if err != nil || len(grants) != 1 || grants[0].Label != email {
		t.Fatalf("device grants: %+v err=%v", grants, err)
	}

	admin := mustSnap(t, st, "platform", "")
	if a := mustFindAccount(t, admin, acc); a.Label != note || a.Email != email {
		t.Fatalf("platform view must keep the admin label: %+v", a)
	}
	if admin.SwapRequests[0].OldAccountLabel != note {
		t.Fatalf("platform swap history: %+v", admin.SwapRequests)
	}
}
