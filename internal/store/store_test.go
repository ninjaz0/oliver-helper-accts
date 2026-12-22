package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	key := make([]byte, 32)
	rand.Read(key)
	v, err := vault.New(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := Open(filepath.Join(t.TempDir(), "test.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestSingleRefreshOwnerAndModeExclusivity(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	// Create pool & tenant
	poolID, err := st.CreatePool("主力池", "测试池", nil, "platform")
	if err != nil {
		t.Fatal(err)
	}
	tenantID, err := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456",
		Name: "测试客户", PlanName: "Pro", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1, PoolIDs: []string{poolID},
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}

	// Onboard account
	accID, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "主号-01", Email: "u1@example.com", ChatGPTAccountID: "cg-1", PlanType: "plus",
		MaxShared: 2, ATExpiresAt: now.Add(4 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: "at-1", RefreshToken: "rt-1", IDToken: "id-1", ChatGPTAccountID: "cg-1"},
		Actor:  "platform",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdatePool(poolID, "主力池", "测试池", []string{accID}, "platform"); err != nil {
		t.Fatal(err)
	}

	// Register two devices
	code1, _, err := st.CreateEnrollmentCode(tenantID, "d1", "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev1, _, err := st.RegisterDevice(code1, "Mac-1", "darwin", "arm64", "mbp1", AppInfo{}, "fp-1")
	if err != nil {
		t.Fatal(err)
	}
	code2, _, err := st.CreateEnrollmentCode(tenantID, "d2", "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev2, _, err := st.RegisterDevice(code2, "Win-2", "windows", "amd64", "pc2", AppInfo{}, "fp-2")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Grant Mode A share to dev1 -> account becomes SHARED.
	g1, acc, err := st.CreateShareGrant(accID, dev1.ID, tenantID, 60, "tenant:"+tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if acc.Mode != ModeShared || acc.RefreshOwner != RefreshOwnerServer {
		t.Fatalf("expected shared/server, got %s/%s", acc.Mode, acc.RefreshOwner)
	}

	// Mode B lease must be REJECTED while SHARED (exclusivity invariant).
	if _, _, err := st.ValidateGrantPreconditions(accID, dev2.ID, GrantLease, "", 60); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict for lease while shared, got %v", err)
	}

	// Release g1 -> account returns to IDLE.
	status, _, err := st.ReleaseGrant(g1.ID, "", false, "platform")
	if err != nil || status != GrantStatusRevoked {
		t.Fatalf("release share failed: status=%s err=%v", status, err)
	}
	acc, _ = st.GetAccount(accID)
	if acc.Mode != ModeIdle {
		t.Fatalf("expected idle after last share released, got %s", acc.Mode)
	}
	// Mode B requires the account itself to be configured for leases.
	setTestDispatchMode(t, st, accID, GrantLease)

	// 2. Grant Mode B lease to dev1 (after simulated pre-lease rotation).
	fresh := vault.TokenBundle{AccessToken: "at-2", RefreshToken: "rt-2", IDToken: "id-2", ChatGPTAccountID: "cg-1"}
	lease, acc, err := st.CreateLeaseGrant(accID, dev1.ID, tenantID, 120, acc.Generation, fresh, now.Add(6*time.Hour).Unix(), "platform")
	if err != nil {
		t.Fatal(err)
	}
	if acc.Mode != ModeLeased || acc.RefreshOwner != DeviceOwner(dev1.ID) || acc.Generation != 2 {
		t.Fatalf("unexpected leased state: mode=%s owner=%s gen=%d", acc.Mode, acc.RefreshOwner, acc.Generation)
	}

	// Server refresh MUST be rejected while leased (single refresh owner invariant!).
	if _, err := st.CommitServerRefresh(accID, acc.Generation, fresh, "", "", "", now.Unix(), ""); !errors.Is(err, ErrGenerationConflict) {
		t.Fatalf("server refresh must fail while leased, got %v", err)
	}

	// Mode A share must be rejected while leased.
	if _, _, err := st.ValidateGrantPreconditions(accID, dev2.ID, GrantShare, "", 60); !errors.Is(err, ErrConflict) {
		t.Fatalf("share must fail while leased, got %v", err)
	}

	// 3. Device uploads rotated RT with gen=3 -> accepted; stale gen=2 -> ignored.
	rotated := vault.TokenBundle{AccessToken: "at-3", RefreshToken: "rt-3", IDToken: "id-3", ChatGPTAccountID: "cg-1"}
	accepted, err := st.AcceptLeaseTokenUpload(lease.ID, accID, dev1.ID, 3, rotated, "cg-1", "", now.Add(8*time.Hour).Unix())
	if err != nil || !accepted {
		t.Fatalf("expected gen=3 upload accepted, got accepted=%v err=%v", accepted, err)
	}
	staleAccepted, err := st.AcceptLeaseTokenUpload(lease.ID, accID, dev1.ID, 2, fresh, "cg-1", "", now.Add(6*time.Hour).Unix())
	if !errors.Is(err, ErrConflict) || staleAccepted {
		t.Fatalf("expected stale gen=2 rejected, got accepted=%v err=%v", staleAccepted, err)
	}

	// Wrong device upload must be rejected.
	wrongAccepted, err := st.AcceptLeaseTokenUpload(lease.ID, accID, dev2.ID, 99, rotated, "cg-1", "", now.Add(8*time.Hour).Unix())
	if !errors.Is(err, ErrForbidden) || wrongAccepted {
		t.Fatalf("expected wrong device upload rejected, got accepted=%v err=%v", wrongAccepted, err)
	}

	// 4. Graceful lease return transfers refresh_owner back to server and restores IDLE.
	finalBundle := vault.TokenBundle{AccessToken: "at-4", RefreshToken: "rt-4", IDToken: "id-4", ChatGPTAccountID: "cg-1"}
	if err := st.CompleteLeaseReturn(lease.ID, accID, dev1.ID, 4, &finalBundle, now.Add(10*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	acc, tok, err := st.GetAccountTokens(accID)
	if err != nil {
		t.Fatal(err)
	}
	if acc.Mode != ModeIdle || acc.RefreshOwner != RefreshOwnerServer || acc.Generation != 4 || tok.RefreshToken != "rt-4" {
		t.Fatalf("unexpected post-return state: mode=%s owner=%s gen=%d rt=%s", acc.Mode, acc.RefreshOwner, acc.Generation, tok.RefreshToken)
	}
}

func TestRevokedCertCannotReEnrollAndCertRenew(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	tenID, err := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456", Name: "CertTenant", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	c1, _, err := st.CreateEnrollmentCode(tenID, "", "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev, _, err := st.RegisterDevice(c1, "DevA", "darwin", "arm64", "h1", AppInfo{}, "fp-original")
	if err != nil {
		t.Fatal(err)
	}

	// Renew cert -> old fingerprint retired into revoked_certs, new fingerprint active.
	if err := st.RenewDeviceCert(dev.ID, "fp-original", "fp-renewed"); err != nil {
		t.Fatalf("RenewDeviceCert failed: %v", err)
	}
	if _, err := st.LookupActiveDeviceByCert("fp-original"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old cert should no longer be active, got %v", err)
	}
	if got, err := st.LookupActiveDeviceByCert("fp-renewed"); err != nil || got.ID != dev.ID {
		t.Fatalf("new cert should resolve device, got %+v err=%v", got, err)
	}

	// Revoke device permanently -> neither old nor renewed cert can re-enroll.
	if _, err := st.RevokeDevice(dev.ID, "", "lost laptop", "platform"); err != nil {
		t.Fatal(err)
	}
	for _, fp := range []string{"fp-original", "fp-renewed"} {
		c2, _, err := st.CreateEnrollmentCode(tenID, "", "platform")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.RegisterDevice(c2, "ReEnroll", "darwin", "arm64", "h2", AppInfo{}, fp); !errors.Is(err, ErrForbidden) {
			t.Fatalf("revoked fingerprint %s must be blocked from re-enroll, got %v", fp, err)
		}
	}
}

func TestTenantSuspensionAndKeyVersionRaceWithoutTenantExpiry(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	poolID, err := st.CreatePool("LifePool", "", nil, "platform")
	if err != nil {
		t.Fatal(err)
	}
	tenID, err := st.CreateTenant(TenantInput{
		Name: "LifeTenant", Username: "life", Password: "life-pass-1",
		MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1,
		Pools: []TenantPoolInput{{PoolID: poolID, ExpiresAt: now.Add(2 * time.Hour).Unix()}},
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, kv1, _, err := st.LookupTenantByCredentials("life", "life-pass-1")
	if err != nil || kv1 != 1 {
		t.Fatalf("expected kv=1, got %d err=%v", kv1, err)
	}
	if err := st.CreateTenantSession("sess-before-change", tenID, kv1, time.Hour); err != nil {
		t.Fatal(err)
	}

	// Change password before CreateTenantSession commits -> stale kv1 MUST be rejected,
	// and every existing browser session is revoked immediately.
	if err := st.UpdateTenant(tenID, TenantInput{
		Name: "LifeTenant", Password: "life-pass-2", Status: "active", PlanName: "Pro",
		MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1,
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTenantSession("sess-stale", tenID, kv1, time.Hour); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "登录密码已变更") {
		t.Fatalf("expected ErrForbidden for stale key version, got %v", err)
	}
	if _, _, _, err := st.LookupSession("sess-before-change"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("password change must revoke existing sessions, got %v", err)
	}
	if _, _, _, _, _, err := st.LookupTenantByCredentials("life", "life-pass-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old password must no longer authenticate, got %v", err)
	}
	if _, _, _, kv, _, err := st.LookupTenantByCredentials("life", "life-pass-2"); err != nil || kv != 2 {
		t.Fatalf("new password must authenticate with kv=2, got kv=%d err=%v", kv, err)
	}

	// Valid kv2 creates session; suspending tenant immediately invalidates lookup!
	if err := st.CreateTenantSession("sess-ok", tenID, 2, time.Hour); err != nil {
		t.Fatal(err)
	}
	if role, tid, _, err := st.LookupSession("sess-ok"); err != nil || role != "tenant" || tid != tenID {
		t.Fatalf("expected valid tenant session, got %s/%s err=%v", role, tid, err)
	}
	if err := st.UpdateTenant(tenID, TenantInput{
		Name: "LifeTenant", Status: "suspended", PlanName: "Pro", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1,
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.LookupSession("sess-ok"); err == nil {
		t.Fatal("expected suspended tenant session to fail lookup")
	}

	if err := st.CreateTenantSession("sess-suspended", tenID, 2, time.Hour); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "暂停") {
		t.Fatalf("suspended tenant must not get a session, got %v", err)
	}

	// Re-activate, create session, then advance clock past the only pool's expiry:
	// the tenant account itself never expires, so the session stays valid.
	if err := st.UpdateTenant(tenID, TenantInput{
		Name: "LifeTenant", Status: "active", PlanName: "Pro", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1,
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTenantSession("sess-exp", tenID, 2, 12*time.Hour); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Hour)
	if role, tid, _, err := st.LookupSession("sess-exp"); err != nil || role != "tenant" || tid != tenID {
		t.Fatalf("tenant session must survive pool expiry, got %s/%s err=%v", role, tid, err)
	}
	if err := st.CreateTenantSession("sess-after-pool-expiry", tenID, 2, time.Hour); err != nil {
		t.Fatalf("login must still work after every pool expired: %v", err)
	}
	var tenantExp int64
	if err := st.db.QueryRow(`SELECT expires_at FROM tenants WHERE id=?`, tenID).Scan(&tenantExp); err != nil || tenantExp != 0 {
		t.Fatalf("tenants.expires_at must stay 0, got %d err=%v", tenantExp, err)
	}
}

func TestRotateShareGrantAtomicPreservesExpiryAndProtectsLease(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	poolID, _ := st.CreatePool("P1", "", nil, "platform")
	tenID, _ := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456",
		Name: "RotTenant", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1, PoolIDs: []string{poolID},
	}, "platform")
	acc1, _, _, _ := st.UpsertAccount(AccountUpsertInput{
		Label: "Acc1", Email: "a1@example.com", ChatGPTAccountID: "cg1", PlanType: "plus",
		MaxShared: 5, ATExpiresAt: now.Add(6 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: "at1", RefreshToken: "rt1", IDToken: "id1", ChatGPTAccountID: "cg1"},
		Actor:  "platform",
	})
	acc2, _, _, _ := st.UpsertAccount(AccountUpsertInput{
		Label: "Acc2", Email: "a2@example.com", ChatGPTAccountID: "cg2", PlanType: "plus",
		MaxShared: 5, ATExpiresAt: now.Add(6 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: "at2", RefreshToken: "rt2", IDToken: "id2", ChatGPTAccountID: "cg2"},
		Actor:  "platform",
	})
	// Initially put ONLY acc1 in pool -> rotate must fail WITHOUT revoking original share!
	_ = st.UpdatePool(poolID, "P1", "", []string{acc1}, "platform")

	c1, _, _ := st.CreateEnrollmentCode(tenID, "", "platform")
	dev1, _, _ := st.RegisterDevice(c1, "Dev1", "darwin", "arm64", "h1", AppInfo{}, "fp-rot-1")

	g1, _, err := st.CreateShareGrant(acc1, dev1.ID, tenID, 30, "tenant:"+tenID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RotateShareGrant(g1.ID, "", tenID, "tenant:"+tenID); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict when no alternative in pool, got %v", err)
	}
	// Original grant MUST still be active!
	stillActive, err := st.GetActiveGrantForDevice(dev1.ID)
	if err != nil || stillActive == nil || stillActive.ID != g1.ID {
		t.Fatalf("failed rotate mutated original grant: %+v err=%v", stillActive, err)
	}

	// Add acc2 to pool, advance 25 minutes (only 5m left!) -> rotate must preserve exact original EndsAt!
	_ = st.UpdatePool(poolID, "P1", "", []string{acc1, acc2}, "platform")
	now = now.Add(25 * time.Minute)
	g2, _, err := st.RotateShareGrant(g1.ID, "", tenID, "tenant:"+tenID)
	if err != nil {
		t.Fatalf("RotateShareGrant failed: %v", err)
	}
	if g2.AccountID != acc2 || g2.EndsAt != g1.EndsAt {
		t.Fatalf("expected account=%s endsAt=%d, got account=%s endsAt=%d", acc2, g1.EndsAt, g2.AccountID, g2.EndsAt)
	}

	// Release g2, issue Mode B lease on acc1, verify RotateShareGrant rejects WITHOUT mutating lease!
	_, _, _ = st.ReleaseGrant(g2.ID, "", false, "platform")
	setTestDispatchMode(t, st, acc1, GrantLease)
	a1, _ := st.GetAccount(acc1)
	lease, _, err := st.CreateLeaseGrant(acc1, dev1.ID, tenID, 60, a1.Generation, vault.TokenBundle{AccessToken: "at1b", RefreshToken: "rt1b", IDToken: "id1", ChatGPTAccountID: "cg1"}, now.Add(4*time.Hour).Unix(), "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RotateShareGrant(lease.ID, acc2, "", "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict rotating lease, got %v", err)
	}
	leaseAfter, _ := st.GetActiveGrantForDevice(dev1.ID)
	if leaseAfter == nil || leaseAfter.Status != GrantStatusActive {
		t.Fatalf("rotate mutated lease status: %+v", leaseAfter)
	}
}

func TestExistingDBWithWrongMasterKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	key := make([]byte, 32)
	right, _ := vault.New(key)
	key[0]++
	wrong, _ := vault.New(key)
	open := func() *Store {
		t.Helper()
		st, err := Open(path, right)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	rejectWrong := func() {
		t.Helper()
		if bad, err := Open(path, wrong); !errors.Is(err, vault.ErrMasterKeyMismatch) {
			if bad != nil {
				bad.Close()
			}
			t.Fatalf("expected key mismatch, got %v", err)
		}
	}
	st := open()
	st.Close()
	rejectWrong()
	st = open()
	in := AccountUpsertInput{Bundle: vault.TokenBundle{RefreshToken: "legacy"}}
	_, _, _, err := st.UpsertAccount(in)
	if err != nil {
		t.Fatal(err)
	}
	// Recreate a pre-fingerprint database, including removal of the newer
	// exclusive-account guards that reference the column being dropped.
	if _, err := st.db.Exec(`DELETE FROM meta;
		DROP TRIGGER accounts_exclusive_insert; DROP TRIGGER accounts_exclusive_update;
		DROP TRIGGER account_revoking_insert; DROP TRIGGER account_revoking_update;
		DROP TRIGGER grants_exclusive_owner; DROP TRIGGER grants_exclusive_owner_update;
		DROP TABLE exclusive_accounts;
		DROP INDEX idx_accounts_rt_fingerprint; ALTER TABLE accounts DROP COLUMN rt_fingerprint`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	rejectWrong()
	st = open()
	defer st.Close()
	if _, _, _, err := st.UpsertAccount(in); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy fingerprint was not migrated: %v", err)
	}
	var guards int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name IN ('accounts_exclusive_insert','accounts_exclusive_update')`).Scan(&guards); err != nil || guards != 2 {
		t.Fatalf("exclusive guards not installed during upgrade: %d, %v", guards, err)
	}
	if _, err := st.db.Exec(`DELETE FROM accounts`); err != nil {
		t.Fatal(err)
	}
	rejectWrong()
}

func TestDuplicateRefreshTokenImportRejected(t *testing.T) {
	st := openTestStore(t)
	in := AccountUpsertInput{ChatGPTAccountID: "a", ChatGPTUserID: "u", MaxShared: 9, Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt"}}
	id, _, _, err := st.UpsertAccount(in)
	if err != nil {
		t.Fatal(err)
	}
	other := in
	other.ChatGPTAccountID = "b"
	if _, _, _, err := st.UpsertAccount(other); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate RT: %v", err)
	}
	other.Bundle.RefreshToken = "rt2"
	second, _, _, err := st.UpsertAccount(other)
	if err != nil {
		t.Fatal(err)
	}
	other.Bundle.RefreshToken = "rt3"
	if _, _, _, err := st.UpsertAccount(other); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate identity: %v", err)
	}
	other.ReauthAccountID = id
	if _, _, _, err := st.UpsertAccount(other); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign reauth: %v", err)
	}
	other.ChatGPTAccountID, other.Bundle.RefreshToken = "a", "rt2"
	if _, _, _, err := st.UpsertAccount(other); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign RT: %v", err)
	}
	in.ReauthAccountID, in.MaxShared, in.SetMaxShared = id, 5, true
	if _, prev, _, err := st.UpsertAccount(in); err != nil || prev != "" {
		t.Fatalf("same RT returned for revocation or reauth failed: %v", err)
	}
	if acc, _ := st.GetAccount(id); acc.MaxShared != 5 {
		t.Fatalf("explicit maxShared ignored: %d", acc.MaxShared)
	}
	if _, err := st.CommitServerRefresh(second, 1, in.Bundle, "", "", "", 0, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("server refresh collision: %v", err)
	}
	for range 2 {
		if _, _, _, err := st.UpsertAccount(AccountUpsertInput{Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: vault.PlaceholderRefreshToken}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStaleRefreshErrorCannotOverwriteRelogin(t *testing.T) {
	st := openTestStore(t)
	in := AccountUpsertInput{Bundle: vault.TokenBundle{RefreshToken: "old"}}
	id, _, _, err := st.UpsertAccount(in)
	if err != nil {
		t.Fatal(err)
	}
	in.ReauthAccountID, in.Bundle.RefreshToken = id, "latest"
	if _, _, _, err := st.UpsertAccount(in); err != nil {
		t.Fatal(err)
	}
	for _, update := range []func(string, int64, string) error{st.MarkAccountNeedsRelogin, st.RecordAccountTransientError} {
		if err := update(id, 1, "invalid_grant"); !errors.Is(err, ErrGenerationConflict) {
			t.Fatalf("stale update: %v", err)
		}
	}
	acc, _ := st.GetAccount(id)
	if acc.Mode != ModeIdle || acc.LastError != "" || acc.Generation != 2 {
		t.Fatalf("new login affected: %s %q gen=%d", acc.Mode, acc.LastError, acc.Generation)
	}
	if err := st.RecordAccountTransientError(id, 2, "https://u:secret@proxy.local refresh_token=secret"); err != nil {
		t.Fatal(err)
	}
	if acc, _ := st.GetAccount(id); strings.Contains(acc.LastError, "secret") {
		t.Fatal("stored diagnostic exposes secrets")
	}
}

func registerTestDevice(t *testing.T, st *Store, tenant string) Device {
	t.Helper()
	code, _, err := st.CreateEnrollmentCode(tenant, "", "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev, _, err := st.RegisterDevice(code, "test", "", "", "", AppInfo{}, NewID("fp"))
	if err != nil {
		t.Fatal(err)
	}
	return dev
}

// setTestDispatchMode switches an account with no open grants between Mode A and Mode B.
func setTestDispatchMode(t *testing.T, st *Store, accountID, mode string) {
	t.Helper()
	acc, err := st.GetAccount(accountID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateAccountMetaWithMode(accountID, acc.Label, acc.ProxyURL, mode, acc.MaxShared, nil, "platform"); err != nil {
		t.Fatalf("switch %s to %s: %v", accountID, mode, err)
	}
}

func makeLease(t *testing.T, st *Store) (Grant, Account, vault.TokenBundle) {
	t.Helper()
	tenant, err := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456", Name: NewID("tenant"), MaxLeases: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev := registerTestDevice(t, st, tenant)
	bundle := vault.TokenBundle{AccessToken: "opaque", RefreshToken: NewID("rt"), ChatGPTAccountID: NewID("cg")}
	id, _, _, err := st.UpsertAccount(AccountUpsertInput{ChatGPTUserID: "user", Bundle: bundle, ProxyURL: "https://login:password@proxy.test:8080", DispatchMode: GrantLease})
	if err != nil {
		t.Fatal(err)
	}
	bundle.RefreshToken = NewID("rotated")
	g, acc, err := st.CreateLeaseGrant(id, dev.ID, "", 60, 1, bundle, 0, "platform")
	if err != nil {
		t.Fatal(err)
	}
	return g, acc, bundle
}

func TestTwoPhaseLeaseReturnAndWipeFalseRejected(t *testing.T) {
	st := openTestStore(t)
	g, a, b := makeLease(t, st)
	if err := st.RecordGrantAck(g.ID, g.DeviceID, a.Generation); err != nil {
		t.Fatal(err)
	}
	confirm := func(gen int64, wiped bool) error {
		return st.ConfirmLeaseReturnWipe(g.ID, a.ID, g.DeviceID, gen, wiped)
	}
	if err := confirm(a.Generation, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("confirmed before upload: %v", err)
	}
	if err := st.CompleteLeaseReturn(g.ID, a.ID, g.DeviceID, a.Generation, nil, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("empty legacy return: %v", err)
	}
	b.RefreshToken = "final"
	stage := func(gen int64) int64 {
		t.Helper()
		next, err := st.StageLeaseReturnUpload(g.ID, a.ID, g.DeviceID, gen, b, a.ChatGPTAccountID, "user", 0)
		if err != nil || next != gen {
			t.Fatalf("stage: %d %v", next, err)
		}
		return next
	}
	final := stage(a.Generation + 1)
	stage(final)
	if err := confirm(final, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("wiped=false: %v", err)
	}
	if err := confirm(final-1, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale ack: %v", err)
	}
	active, err := st.GetActiveGrantForDevice(g.DeviceID)
	if err != nil || active == nil || active.Status != GrantStatusReturning {
		t.Fatalf("grant: %+v %v", active, err)
	}
	cur, tok, err := st.GetAccountTokens(a.ID)
	if err != nil || tok.RefreshToken != "final" || cur.Generation != final || cur.RefreshOwner != DeviceOwner(g.DeviceID) {
		t.Fatalf("unconfirmed handoff: %s %d %v", cur.RefreshOwner, cur.Generation, err)
	}
	b.RefreshToken = "newer"
	if ok, err := st.AcceptLeaseTokenUpload(g.ID, a.ID, g.DeviceID, final+1, b, a.ChatGPTAccountID, "user", 0); err != nil || !ok {
		t.Fatal(err)
	}
	if err := confirm(final, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("staged generation superseded: %v", err)
	}
	if err := confirm(stage(final+1), true); err != nil {
		t.Fatal(err)
	}
	cur, tok, err = st.GetAccountTokens(a.ID)
	if err != nil || cur.Mode != ModeIdle || cur.RefreshOwner != RefreshOwnerServer || tok.RefreshToken != "newer" {
		t.Fatalf("bad final state: %s %s %v", cur.Mode, cur.RefreshOwner, err)
	}
}

func TestUploadRejectsForeignAccountIdentityAndMismatchedGrant(t *testing.T) {
	st := openTestStore(t)
	g, a, b := makeLease(t, st)
	upload := func(grant string, gen int64, bundle vault.TokenBundle) (bool, error) {
		return st.AcceptLeaseTokenUpload(grant, a.ID, g.DeviceID, gen, bundle, a.ChatGPTAccountID, "user", 0)
	}
	if ok, err := upload(g.ID, a.Generation, b); err != nil || ok {
		t.Fatalf("idempotent upload: %v %v", ok, err)
	}
	b.RefreshToken = "different"
	for _, gen := range []int64{a.Generation, a.Generation + 1001} {
		if _, err := upload(g.ID, gen, b); !errors.Is(err, ErrConflict) {
			t.Fatalf("generation %d: %v", gen, err)
		}
	}
	if _, err := upload("old", a.Generation+1, b); !errors.Is(err, ErrForbidden) {
		t.Fatalf("old grant: %v", err)
	}
	for _, ids := range [][2]string{{"foreign", "user"}, {a.ChatGPTAccountID, "personal"}, {"", ""}} {
		payload, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]string{"chatgpt_account_id": ids[0], "chatgpt_user_id": ids[1]}})
		b.AccessToken = "header." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
		if _, err := upload(g.ID, a.Generation+1, b); !errors.Is(err, ErrForbidden) {
			t.Fatalf("foreign JWT: %v", err)
		}
		if _, err := st.StageLeaseReturnUpload(g.ID, a.ID, g.DeviceID, a.Generation+1, b, a.ChatGPTAccountID, "user", 0); !errors.Is(err, ErrForbidden) {
			t.Fatalf("foreign final JWT: %v", err)
		}
		if err := st.CompleteLeaseReturn(g.ID, a.ID, g.DeviceID, a.Generation+1, &b, 0); !errors.Is(err, ErrForbidden) {
			t.Fatalf("foreign legacy JWT: %v", err)
		}
	}
	if cur, _ := st.GetAccount(a.ID); cur.Generation != a.Generation || cur.RefreshOwner != a.RefreshOwner {
		t.Fatal("bad upload mutated account")
	}
}

func TestTenantSnapshotWhitelistsPoolsAndRedactsForeignOwner(t *testing.T) {
	st := openTestStore(t)
	g, a, _ := makeLease(t, st)
	p1, err := st.CreatePool("visible", "", []string{a.ID}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := st.CreatePool("private", "", []string{a.ID}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	tenant, err := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456", Name: "other", PoolIDs: []string{p1}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE accounts SET last_error='private diagnostic'`); err != nil {
		t.Fatal(err)
	}
	snap, err := st.BuildSnapshot("tenant", tenant, "", nil)
	if err != nil || len(snap.Accounts) != 1 {
		t.Fatalf("snapshot: %v", err)
	}
	view := snap.Accounts[0]
	if len(view.PoolIDs) != 1 || view.PoolIDs[0] != p1 || view.RefreshOwner != "leased_other" || view.ProxyURL != "" || view.LastError != "" || view.ActiveGrants != 0 {
		t.Fatalf("tenant snapshot: %+v", view)
	}
	raw, _ := json.Marshal(snap)
	for _, value := range []string{g.DeviceID, p2, "password", "private diagnostic"} {
		if strings.Contains(string(raw), value) {
			t.Fatalf("cross-tenant leak: %s", value)
		}
	}
	snap, err = st.BuildSnapshot("platform", "", "", nil)
	if err != nil || snap.Accounts[0].ProxyURL != "https://proxy.test:8080" {
		t.Fatalf("platform proxy: %v", err)
	}
	if err := st.UpdateAccountMeta(a.ID, "edit", snap.Accounts[0].ProxyURL, 2, nil, "platform"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := st.GetAccount(a.ID); cur.ProxyURL != a.ProxyURL {
		t.Fatal("proxy credentials lost during edit")
	}
}

func TestConcurrentTenantGrantsHaveNoABCap(t *testing.T) {
	st := openTestStore(t)
	for _, kind := range []string{GrantShare, GrantLease} {
		// MaxSharedGrants and MaxLeases default to 0 and must not cap Mode A or Mode B grants.
		tenant, err := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456", Name: kind, MaxDevices: 12}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		results := make(chan error, 12)
		for i := range 12 {
			dev := registerTestDevice(t, st, tenant)
			id, _, _, err := st.UpsertAccount(AccountUpsertInput{Label: fmt.Sprint(i), DispatchMode: kind, Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: NewID("rt")}})
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				<-start
				var err error
				if kind == GrantShare {
					_, _, err = st.CreateShareGrant(id, dev.ID, "", 60, "platform")
				} else {
					_, _, err = st.CreateLeaseGrant(id, dev.ID, "", 60, 1, vault.TokenBundle{AccessToken: "at", RefreshToken: NewID("new")}, 0, "platform")
				}
				results <- err
			}()
		}
		close(start)
		success := 0
		for range 12 {
			if err := <-results; err == nil {
				success++
			} else {
				t.Fatalf("unexpected %s grant error: %v", kind, err)
			}
		}
		if success != 12 {
			t.Fatalf("%s grants admitted: %d, want 12", kind, success)
		}
	}
}

func TestSharedAccountUnlimitedAndActiveUsersCount(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	accID, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "共享大号", Email: "shared@example.com", ChatGPTAccountID: "cg-shared",
		DispatchMode: GrantShare, SetDispatchMode: true,
		ATExpiresAt: now.Add(4 * time.Hour).Unix(),
		Bundle:      vault.TokenBundle{AccessToken: "at-s", RefreshToken: "rt-s", ChatGPTAccountID: "cg-shared"},
		Actor:       "platform",
	})
	if err != nil {
		t.Fatal(err)
	}
	acc2ID, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "共享备号", Email: "shared2@example.com", ChatGPTAccountID: "cg-shared-2",
		DispatchMode: GrantShare, SetDispatchMode: true, MaxShared: 1, SetMaxShared: true,
		ATExpiresAt: now.Add(4 * time.Hour).Unix(),
		Bundle:      vault.TokenBundle{AccessToken: "at-s2", RefreshToken: "rt-s2", ChatGPTAccountID: "cg-shared-2"},
		Actor:       "platform",
	})
	if err != nil {
		t.Fatal(err)
	}
	poolID, err := st.CreatePool("共享池", "", []string{accID, acc2ID}, "platform")
	if err != nil {
		t.Fatal(err)
	}

	// Updating account metadata with omitted maxShared (0) must succeed.
	if err := st.UpdateAccountMetaWithMode(accID, "共享大号-改", "", GrantShare, 0, []string{poolID}, "platform"); err != nil {
		t.Fatalf("UpdateAccountMetaWithMode with maxShared=0 failed: %v", err)
	}

	// 3 distinct tenants, 7 devices total (> legacy default max_shared=5), with MaxSharedGrants=0.
	t1, err := st.CreateTenant(TenantInput{Username: "u1", Password: "password-123456", Name: "用户一", MaxDevices: 5, PoolIDs: []string{poolID}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	t2, err := st.CreateTenant(TenantInput{Username: "u2", Password: "password-123456", Name: "用户二", MaxDevices: 5, PoolIDs: []string{poolID}}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	t3, err := st.CreateTenant(TenantInput{Username: "u3", Password: "password-123456", Name: "用户三", MaxDevices: 5, PoolIDs: []string{poolID}}, "platform")
	if err != nil {
		t.Fatal(err)
	}

	var t3Grants []string
	var t1Dev1 string
	for _, tc := range []struct {
		tid   string
		count int
	}{{t1, 2}, {t2, 3}, {t3, 2}} {
		for i := range tc.count {
			dev := registerTestDevice(t, st, tc.tid)
			if tc.tid == t1 && i == 0 {
				t1Dev1 = dev.ID
			}
			if _, _, err := st.ValidateGrantPreconditions(accID, dev.ID, GrantShare, tc.tid, 120); err != nil {
				t.Fatalf("ValidateGrantPreconditions failed for %s dev %d: %v", tc.tid, i, err)
			}
			g, _, err := st.CreateShareGrant(accID, dev.ID, tc.tid, 120, "tenant:"+tc.tid)
			if err != nil {
				t.Fatalf("CreateShareGrant failed for %s dev %d: %v", tc.tid, i, err)
			}
			if tc.tid == t3 {
				t3Grants = append(t3Grants, g.ID)
			}
		}
	}

	// Verify platform snapshot reports 7 grants and 3 distinct concurrent users.
	pSnap, err := st.BuildSnapshot("platform", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var gotPlatform *AccountSnapshot
	for i := range pSnap.Accounts {
		if pSnap.Accounts[i].ID == accID {
			gotPlatform = &pSnap.Accounts[i]
			break
		}
	}
	if gotPlatform == nil || gotPlatform.ActiveGrants != 7 || gotPlatform.ActiveUsers != 3 {
		t.Fatalf("platform snapshot want activeGrants=7 activeUsers=3, got %+v", gotPlatform)
	}

	// Verify tenant snapshot reports own grants (2) and global concurrent users (3).
	tSnap, err := st.BuildSnapshot("tenant", t1, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var gotTenant *AccountSnapshot
	for i := range tSnap.Accounts {
		if tSnap.Accounts[i].ID == accID {
			gotTenant = &tSnap.Accounts[i]
			break
		}
	}
	if gotTenant == nil || gotTenant.ActiveGrants != 2 || gotTenant.ActiveUsers != 3 {
		t.Fatalf("tenant snapshot want activeGrants=2 activeUsers=3, got %+v", gotTenant)
	}

	// Also verify RotateShareGrant onto acc2 (which has legacy max_shared=1) works even when acc2 already has 1 grant.
	d2 := registerTestDevice(t, st, t2)
	if _, _, err := st.CreateShareGrant(acc2ID, d2.ID, t2, 120, "platform"); err != nil {
		t.Fatalf("seed acc2 grant failed: %v", err)
	}
	gExtra, _, err := st.CreateShareGrant(acc2ID, t1Dev1, t1, 120, "platform")
	if err != nil {
		t.Fatalf("second grant on max_shared=1 account failed: %v", err)
	}
	if _, _, err := st.ReleaseGrant(gExtra.ID, t1, false, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RotateShareGrant(t3Grants[0], acc2ID, t3, "platform"); err != nil {
		t.Fatalf("RotateShareGrant onto max_shared=1 account with active grant failed: %v", err)
	}

	// Release remaining t3 grant on accID -> accID now has 5 grants across 2 users (t1 & t2).
	if _, _, err := st.ReleaseGrant(t3Grants[1], t3, false, "platform"); err != nil {
		t.Fatal(err)
	}
	pSnap, err = st.BuildSnapshot("platform", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range pSnap.Accounts {
		if pSnap.Accounts[i].ID == accID {
			if pSnap.Accounts[i].ActiveGrants != 5 || pSnap.Accounts[i].ActiveUsers != 2 {
				t.Fatalf("after t3 release want activeGrants=5 activeUsers=2, got %+v", pSnap.Accounts[i])
			}
		}
	}
}

func TestExpirySeparatesLostReturningAndUndelivered(t *testing.T) {
	st := openTestStore(t)
	now := time.Now()
	st.SetClock(func() time.Time { return now })
	_, never, _ := makeLease(t, st)
	lost, la, _ := makeLease(t, st)
	ret, ra, _ := makeLease(t, st)
	if err := st.RecordGrantAck(lost.ID, lost.DeviceID, la.Generation); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordGrantAck(ret.ID, ret.DeviceID, ra.Generation); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if err := st.TouchDeviceHeartbeat(ret.DeviceID, nil); err != nil {
		t.Fatal(err)
	}
	shares, returns, losses, err := st.ExpireGrants(3600)
	if err != nil || len(shares) != 0 || len(returns) != 1 || returns[0].ID != ret.ID || len(losses) != 1 || losses[0].ID != lost.ID {
		t.Fatalf("buckets %v %v %v %v", shares, returns, losses, err)
	}
	if acc, _ := st.GetAccount(never.ID); acc.Mode != ModeIdle || acc.RefreshOwner != RefreshOwnerServer {
		t.Fatal("undelivered lease quarantined")
	}
	if acc, _ := st.GetAccount(la.ID); acc.Mode != ModeLeaseLost || acc.RefreshOwner != RefreshOwnerNone {
		t.Fatal("delivered lost lease was reclaimed")
	}
}

func TestMultiGrantStandbySwitchingAndLeaseProtection(t *testing.T) {
	st := openTestStore(t)
	now := time.Now().UTC()
	st.SetClock(func() time.Time { return now })

	tenantID, err := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456",
		Name: "MultiAcct", MaxDevices: 5, MaxSharedGrants: 3, MaxLeases: 1,
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev := registerTestDevice(t, st, tenantID)

	acc1, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "Plus-1", Email: "p1@example.com", ChatGPTAccountID: "cg-1", ChatGPTUserID: "u-1", PlanType: "plus",
		Bundle: vault.TokenBundle{AccessToken: "at-1", RefreshToken: "rt-1", ChatGPTAccountID: "cg-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	acc2, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "Team-2", Email: "t2@example.com", ChatGPTAccountID: "cg-2", ChatGPTUserID: "u-2", PlanType: "team",
		Bundle: vault.TokenBundle{AccessToken: "at-2", RefreshToken: "rt-2", ChatGPTAccountID: "cg-2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	acc3, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "Lease-3", Email: "l3@example.com", ChatGPTAccountID: "cg-3", ChatGPTUserID: "u-3", PlanType: "pro",
		DispatchMode: GrantLease,
		Bundle:       vault.TokenBundle{AccessToken: "at-3", RefreshToken: "rt-3", ChatGPTAccountID: "cg-3"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// First share grant becomes active; second share grant on same device joins as standby.
	g1, _, err := st.CreateShareGrant(acc1, dev.ID, "", 60, "platform")
	if err != nil || g1.Status != GrantStatusActive {
		t.Fatalf("g1 expected active, got %+v err=%v", g1, err)
	}
	g2, _, err := st.CreateShareGrant(acc2, dev.ID, "", 60, "platform")
	if err != nil || g2.Status != GrantStatusStandby {
		t.Fatalf("g2 expected standby, got %+v err=%v", g2, err)
	}
	// Duplicate assignment of the same account to the same device is rejected.
	if _, _, err := st.CreateShareGrant(acc2, dev.ID, "", 60, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected duplicate grant conflict, got %v", err)
	}

	// Standby share still keeps acc2 in ModeShared so Mode B cannot steal it.
	if a2, _ := st.GetAccount(acc2); a2.Mode != ModeShared {
		t.Fatalf("expected acc2 shared while standby, got %s", a2.Mode)
	}
	if _, _, err := st.ValidateGrantPreconditions(acc2, registerTestDevice(t, st, tenantID).ID, GrantLease, "", 30); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected lease blocked on standby-shared account, got %v", err)
	}

	// Switch active from g1 -> g2.
	activated, prevID, err := st.SwitchActiveGrant(dev.ID, g2.ID)
	if err != nil || activated == nil || activated.ID != g2.ID || prevID != g1.ID {
		t.Fatalf("switch g1->g2 failed: activated=%+v prev=%s err=%v", activated, prevID, err)
	}
	list, err := st.ListOpenGrantsForDevice(dev.ID)
	if err != nil || len(list) != 2 || list[0].ID != g2.ID || list[0].Status != GrantStatusActive || list[1].ID != g1.ID || list[1].Status != GrantStatusStandby {
		t.Fatalf("unexpected open grants list: %+v err=%v", list, err)
	}

	// Pause active share (targetGrantID="") for switching to personal local login.
	activated, prevID, err = st.SwitchActiveGrant(dev.ID, "")
	if err != nil || activated != nil || prevID != g2.ID {
		t.Fatalf("pause share failed: activated=%+v prev=%s err=%v", activated, prevID, err)
	}
	if active, err := st.GetActiveGrantForDevice(dev.ID); err != nil || active != nil {
		t.Fatalf("expected no active grant when paused, got %+v err=%v", active, err)
	}

	// Issuing a Mode B lease while share grants are standby succeeds, and switching off an active lease is blocked!
	lease, _, err := st.CreateLeaseGrant(acc3, dev.ID, "", 60, 1, vault.TokenBundle{AccessToken: "at-3b", RefreshToken: "rt-3b", ChatGPTAccountID: "cg-3"}, now.Add(4*time.Hour).Unix(), "platform")
	if err != nil || lease.Status != GrantStatusActive {
		t.Fatalf("lease alongside standby shares failed: %+v err=%v", lease, err)
	}
	if _, _, err := st.SwitchActiveGrant(dev.ID, g1.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected switch off active lease rejected, got %v", err)
	}
	if _, _, err := st.SwitchActiveGrant(dev.ID, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected pause off active lease rejected, got %v", err)
	}

	// Complete lease return, then switch back to g1.
	if err := st.CompleteLeaseReturn(lease.ID, acc3, dev.ID, 2, nil, 0); err != nil {
		t.Fatal(err)
	}
	activated, _, err = st.SwitchActiveGrant(dev.ID, g1.ID)
	if err != nil || activated == nil || activated.ID != g1.ID {
		t.Fatalf("switch to g1 after lease return failed: %+v err=%v", activated, err)
	}

	// Release standby g2: reports PreviousStatus == standby and returns acc2 to idle.
	status, released, err := st.ReleaseGrant(g2.ID, "", false, "platform")
	if err != nil || status != GrantStatusRevoked || released.PreviousStatus != GrantStatusStandby {
		t.Fatalf("release standby failed: status=%s prev=%s err=%v", status, released.PreviousStatus, err)
	}
	if a2, _ := st.GetAccount(acc2); a2.Mode != ModeIdle {
		t.Fatalf("expected acc2 idle after standby release, got %s", a2.Mode)
	}
}

func TestLegacySchemaMigrationAndPasswordLogin(t *testing.T) {
	// 1. Create a pre-v1.2 SQLite database with the old grants CHECK constraint (no 'standby')
	// and without tenants.username/password_hash or devices.token_hash/grant_seq.
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.db")
	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	legacyDDL := `
CREATE TABLE tenants (
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    key_hash TEXT UNIQUE NOT NULL,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','suspended')),
    plan_name TEXT NOT NULL DEFAULT 'Standard',
    max_devices INTEGER NOT NULL DEFAULT 10,
    max_shared_grants INTEGER NOT NULL DEFAULT 10,
    max_leases INTEGER NOT NULL DEFAULT 2,
    expires_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    email TEXT NOT NULL DEFAULT '',
    chatgpt_account_id TEXT NOT NULL DEFAULT '',
    chatgpt_user_id TEXT NOT NULL DEFAULT '',
    org_id TEXT NOT NULL DEFAULT '',
    plan_type TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL DEFAULT 'idle',
    refresh_owner TEXT NOT NULL DEFAULT 'server',
    generation INTEGER NOT NULL DEFAULT 1,
    proxy_url TEXT NOT NULL DEFAULT '',
    has_refresh_token INTEGER NOT NULL DEFAULT 0,
    max_shared INTEGER NOT NULL DEFAULT 5,
    at_expires_at INTEGER NOT NULL DEFAULT 0,
    last_refresh_at INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    quota_json TEXT NOT NULL DEFAULT '',
    quota_updated_at INTEGER NOT NULL DEFAULT 0,
    enc_tokens BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE devices (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    os TEXT NOT NULL DEFAULT '',
    arch TEXT NOT NULL DEFAULT '',
    hostname TEXT NOT NULL DEFAULT '',
    app_info_json TEXT NOT NULL DEFAULT '{}',
    cert_fingerprint TEXT UNIQUE,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','revoked')),
    last_seen_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
CREATE TABLE grants (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK(kind IN ('share','lease')),
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','returning','revoked','expired')),
    starts_at INTEGER NOT NULL,
    ends_at INTEGER NOT NULL,
    last_ack_generation INTEGER NOT NULL DEFAULT 0,
    last_push_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
`
	if _, err := rawDB.Exec(legacyDDL); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	key := make([]byte, 32)
	v, _ := vault.New(key)
	enc, _ := v.Encrypt("acc_old", vault.TokenBundle{AccessToken: "at-old", RefreshToken: "rt-old"})
	if _, err := rawDB.Exec(`INSERT INTO tenants(id,name,key_hash,created_at) VALUES('ten_old','OldCo','kh_old',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`INSERT INTO accounts(id,label,mode,has_refresh_token,enc_tokens,created_at,updated_at) VALUES('acc_old','OldAcc','shared',1,?,?,?)`, enc, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`INSERT INTO devices(id,tenant_id,name,cert_fingerprint,created_at) VALUES('dev_old','ten_old','OldMac','fp_old',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`INSERT INTO grants(id,tenant_id,account_id,device_id,kind,status,starts_at,ends_at,created_at) VALUES('grt_old','ten_old','acc_old','dev_old','share','active',?,?,?)`, now, now+3600, now); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	// 2. Open with Store.Open -> migrates atomically preserving legacy rows & enabling standby + password login.
	st, err := Open(dbPath, v)
	if err != nil {
		t.Fatalf("legacy migration failed: %v", err)
	}
	defer st.Close()

	acc2, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "NewAcc", Email: "new@example.com", ChatGPTAccountID: "cg-new", ChatGPTUserID: "u-new",
		Bundle: vault.TokenBundle{AccessToken: "at-new", RefreshToken: "rt-new", ChatGPTAccountID: "cg-new"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gStandby, _, err := st.CreateShareGrant(acc2, "dev_old", "", 60, "platform")
	if err != nil || gStandby.Status != GrantStatusStandby {
		t.Fatalf("standby on migrated DB failed: %+v %v", gStandby, err)
	}

	// 3. Username + password login & logout device quota release.
	tID, err := st.CreateTenant(TenantInput{
		Name: "NevasUser", Username: "oliver@nevas.dev", Password: "super-password-123",
		MaxDevices: 1, MaxSharedGrants: 2, MaxLeases: 1,
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev, tName, rawTok, err := st.LoginDevice("OLIVER@nevas.dev", "super-password-123", "Oliver Mac", "darwin", "arm64", "macmini", AppInfo{})
	if err != nil || tName != "NevasUser" || rawTok == "" || dev.TenantID != tID {
		t.Fatalf("LoginDevice failed: dev=%+v tName=%q err=%v", dev, tName, err)
	}
	if _, err := st.LookupActiveDeviceByTokenHash(HashSHA256(rawTok)); err != nil {
		t.Fatalf("LookupActiveDeviceByTokenHash failed: %v", err)
	}
	// MaxDevices == 1 blocks second login until logout.
	if _, _, _, err := st.LoginDevice("oliver@nevas.dev", "super-password-123", "Mac 2", "darwin", "arm64", "mac2", AppInfo{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected max_devices conflict, got %v", err)
	}
	if err := st.LogoutDevice(dev.ID); err != nil {
		t.Fatalf("LogoutDevice failed: %v", err)
	}
	if _, err := st.LookupActiveDeviceByTokenHash(HashSHA256(rawTok)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected revoked token rejected after logout, got %v", err)
	}
	// After logout, device slot is freed and login succeeds again.
	if _, _, _, err := st.LoginDevice("oliver@nevas.dev", "super-password-123", "Mac 2", "darwin", "arm64", "mac2", AppInfo{}); err != nil {
		t.Fatalf("login after logout failed: %v", err)
	}
}

func TestDispatchedLeaseWithoutAckIsNotReclaimedAsUndelivered(t *testing.T) {
	st := openTestStore(t)
	now := time.Now()
	st.SetClock(func() time.Time { return now })
	g, acc, _ := makeLease(t, st)
	// Simulate real RT pushed onto wire (last_push_at > 0) but ACK lost (last_ack_generation == 0).
	if err := st.RecordGrantPush(g.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	_, returns, losses, err := st.ExpireGrants(3600)
	if err != nil || len(returns) != 0 || len(losses) != 1 || losses[0].ID != g.ID {
		t.Fatalf("expected dispatched un-acked lease marked lost, got returns=%v losses=%v err=%v", returns, losses, err)
	}
	if cur, _ := st.GetAccount(acc.ID); cur.Mode != ModeLeaseLost || cur.RefreshOwner != RefreshOwnerNone {
		t.Fatalf("dispatched un-acked lease must not reclaim refresh_owner to server: %+v", cur)
	}
}

func TestAccountDispatchModeEnforcementAndSwitching(t *testing.T) {
	st := openTestStore(t)
	now := time.Now()
	st.SetClock(func() time.Time { return now })

	tID, err := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456",
		Name: "DispatchCo", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 5,
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := st.CreateEnrollmentCode(tID, "dev", "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev, _, err := st.RegisterDevice(code, "Mac", "darwin", "arm64", "mac", AppInfo{}, "fp_disp_1")
	if err != nil {
		t.Fatal(err)
	}

	accA, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "ModeA", Email: "a@example.com", ChatGPTAccountID: "cgA", ChatGPTUserID: "uA",
		DispatchMode: GrantShare, SetDispatchMode: true, MaxShared: 3,
		Bundle: vault.TokenBundle{AccessToken: "atA", RefreshToken: "rtA", ChatGPTAccountID: "cgA"},
	})
	if err != nil {
		t.Fatal(err)
	}
	accB, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "ModeB", Email: "b@example.com", ChatGPTAccountID: "cgB", ChatGPTUserID: "uB",
		DispatchMode: GrantLease, SetDispatchMode: true, MaxShared: 5,
		Bundle: vault.TokenBundle{AccessToken: "atB", RefreshToken: "rtB", ChatGPTAccountID: "cgB"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotB, err := st.GetAccount(accB)
	if err != nil || gotB.DispatchMode != GrantLease || gotB.MaxShared != 1 {
		t.Fatalf("expected lease dispatch_mode with max_shared=1, got %+v err=%v", gotB, err)
	}

	// Mode A account rejects lease grant; Mode B account rejects share grant.
	if _, _, err := st.ValidateGrantPreconditions(accA, dev.ID, GrantLease, "", 60); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict issuing lease on Mode A account, got %v", err)
	}
	if _, _, err := st.CreateLeaseGrant(accA, dev.ID, "", 60, 1, vault.TokenBundle{AccessToken: "atA2", RefreshToken: "rtA2", ChatGPTAccountID: "cgA"}, now.Add(time.Hour).Unix(), "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict creating lease on Mode A account, got %v", err)
	}
	if _, _, err := st.CreateShareGrant(accB, dev.ID, "", 60, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict creating share on Mode B account, got %v", err)
	}

	// Share grant succeeds on Mode A; switching dispatch_mode while grant is active is rejected.
	gA, _, err := st.CreateShareGrant(accA, dev.ID, "", 60, "platform")
	if err != nil {
		t.Fatalf("CreateShareGrant on Mode A failed: %v", err)
	}
	if err := st.UpdateAccountMetaWithMode(accA, "ModeA", "", GrantLease, 1, nil, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict changing dispatch_mode with active grant, got %v", err)
	}

	// Auto-rotation must never pick a Mode B account even if in the same pool.
	poolID, err := st.CreatePool("Mixed", "", []string{accA, accB}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTenant(tID, TenantInput{Name: "DispatchCo", Status: "active", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 5, PoolIDs: []string{poolID}}, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RotateShareGrant(gA.ID, "", "", "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected RotateShareGrant to skip Mode B account, got %v", err)
	}

	// After releasing the grant, switching Mode A -> Mode B succeeds.
	if _, _, err := st.ReleaseGrant(gA.ID, "", false, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateAccountMetaWithMode(accA, "ModeA", "", GrantLease, 1, nil, "platform"); err != nil {
		t.Fatalf("expected dispatch_mode switch after release to succeed, got %v", err)
	}
	if updated, _ := st.GetAccount(accA); updated.DispatchMode != GrantLease {
		t.Fatalf("expected updated dispatch_mode=lease, got %+v", updated)
	}
}

// legacyDispatchDB builds a pre-strict SQLite file holding one idle, one shared,
// one leased and one lease_lost account. withColumn=true keeps an empty
// dispatch_mode (the old "both A and B" value); false omits the column like
// pre-v1.2 builds.
func legacyDispatchDB(t *testing.T, v *vault.Vault, withColumn bool) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "legacy-dispatch.db")
	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	dispatchCol := ""
	if withColumn {
		dispatchCol = `dispatch_mode TEXT NOT NULL DEFAULT '' CHECK(dispatch_mode IN ('','share','lease')),`
	}
	ddl := `
CREATE TABLE tenants (
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    key_hash TEXT UNIQUE NOT NULL,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','suspended')),
    plan_name TEXT NOT NULL DEFAULT 'Standard',
    max_devices INTEGER NOT NULL DEFAULT 10,
    max_shared_grants INTEGER NOT NULL DEFAULT 10,
    max_leases INTEGER NOT NULL DEFAULT 2,
    expires_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    email TEXT NOT NULL DEFAULT '',
    chatgpt_account_id TEXT NOT NULL DEFAULT '',
    chatgpt_user_id TEXT NOT NULL DEFAULT '',
    org_id TEXT NOT NULL DEFAULT '',
    plan_type TEXT NOT NULL DEFAULT '',
    ` + dispatchCol + `
    mode TEXT NOT NULL DEFAULT 'idle',
    refresh_owner TEXT NOT NULL DEFAULT 'server',
    generation INTEGER NOT NULL DEFAULT 1,
    proxy_url TEXT NOT NULL DEFAULT '',
    has_refresh_token INTEGER NOT NULL DEFAULT 0,
    max_shared INTEGER NOT NULL DEFAULT 5,
    at_expires_at INTEGER NOT NULL DEFAULT 0,
    last_refresh_at INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    quota_json TEXT NOT NULL DEFAULT '',
    quota_updated_at INTEGER NOT NULL DEFAULT 0,
    enc_tokens BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE devices (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    os TEXT NOT NULL DEFAULT '',
    arch TEXT NOT NULL DEFAULT '',
    hostname TEXT NOT NULL DEFAULT '',
    app_info_json TEXT NOT NULL DEFAULT '{}',
    cert_fingerprint TEXT UNIQUE,
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','revoked')),
    last_seen_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
CREATE TABLE grants (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK(kind IN ('share','lease')),
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','returning','revoked','expired')),
    starts_at INTEGER NOT NULL,
    ends_at INTEGER NOT NULL,
    last_ack_generation INTEGER NOT NULL DEFAULT 0,
    last_push_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
`
	if _, err := rawDB.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if _, err := rawDB.Exec(`INSERT INTO tenants(id,name,key_hash,created_at) VALUES('ten_l','LegacyCo','kh_l',?)`, now); err != nil {
		t.Fatal(err)
	}
	for _, dev := range []string{"dev_share", "dev_lease"} {
		if _, err := rawDB.Exec(`INSERT INTO devices(id,tenant_id,name,cert_fingerprint,created_at) VALUES(?,'ten_l',?,?,?)`, dev, dev, "fp_"+dev, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct{ id, mode, owner string }{
		{"acc_idle", ModeIdle, RefreshOwnerServer},
		{"acc_shared", ModeShared, RefreshOwnerServer},
		{"acc_leased", ModeLeased, DeviceOwner("dev_lease")},
		{"acc_lost", ModeLeaseLost, RefreshOwnerNone},
	} {
		enc, err := v.Encrypt(row.id, vault.TokenBundle{AccessToken: "at-" + row.id, RefreshToken: "rt-" + row.id})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec(`INSERT INTO accounts(id,label,mode,refresh_owner,has_refresh_token,enc_tokens,created_at,updated_at) VALUES(?,?,?,?,1,?,?,?)`,
			row.id, row.id, row.mode, row.owner, enc, now, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, g := range []struct{ id, acc, dev, kind string }{
		{"grt_share", "acc_shared", "dev_share", GrantShare},
		{"grt_lease", "acc_leased", "dev_lease", GrantLease},
	} {
		if _, err := rawDB.Exec(`INSERT INTO grants(id,tenant_id,account_id,device_id,kind,status,starts_at,ends_at,created_at) VALUES(?,'ten_l',?,?,?,'active',?,?,?)`,
			g.id, g.acc, g.dev, g.kind, now, now+3600, now); err != nil {
			t.Fatal(err)
		}
	}
	return dbPath
}

func TestLegacyDispatchModeBackfill(t *testing.T) {
	want := map[string]string{
		"acc_idle":   GrantShare,
		"acc_shared": GrantShare,
		"acc_leased": GrantLease,
		"acc_lost":   GrantLease,
	}
	for _, withColumn := range []bool{true, false} {
		t.Run(fmt.Sprintf("withColumn=%v", withColumn), func(t *testing.T) {
			v, _ := vault.New(make([]byte, 32))
			dbPath := legacyDispatchDB(t, v, withColumn)
			check := func(st *Store) {
				t.Helper()
				for id, mode := range want {
					acc, err := st.GetAccount(id)
					if err != nil || acc.DispatchMode != mode {
						t.Fatalf("%s: want dispatch_mode=%q, got %q err=%v", id, mode, acc.DispatchMode, err)
					}
				}
			}
			st, err := Open(dbPath, v)
			if err != nil {
				t.Fatalf("open legacy db: %v", err)
			}
			check(st)
			// Backfill is idempotent across restarts.
			st.Close()
			st, err = Open(dbPath, v)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			check(st)

			if !withColumn {
				return
			}
			// Old tables still allow '' in their CHECK; the write path must never
			// keep it, and must classify a stray '' by its open grants.
			if _, err := st.db.Exec(`UPDATE accounts SET dispatch_mode='' WHERE id IN ('acc_shared','acc_leased')`); err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateAccountMetaWithMode("acc_shared", "acc_shared", "", "", 5, nil, "platform"); err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateAccountMetaWithMode("acc_leased", "acc_leased", "", GrantLease, 1, nil, "platform"); err != nil {
				t.Fatalf("explicit lease matching the open lease must be allowed: %v", err)
			}
			check(st)
		})
	}
}

func TestStrictDispatchModeEnforcement(t *testing.T) {
	st := openTestStore(t)
	now := time.Now()
	st.SetClock(func() time.Time { return now })

	poolID, err := st.CreatePool("Strict", "", nil, "platform")
	if err != nil {
		t.Fatal(err)
	}
	tID, err := st.CreateTenant(TenantInput{Username: NewID("u"), Password: "password-123456",
		Name: "StrictCo", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 5, PoolIDs: []string{poolID},
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev := registerTestDevice(t, st, tID)
	dev2 := registerTestDevice(t, st, tID)

	// Empty DispatchMode on create persists as Mode A, never ''.
	accDefault, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "Default", ChatGPTAccountID: "cg-def", ChatGPTUserID: "u-def",
		Bundle: vault.TokenBundle{AccessToken: "at-def", RefreshToken: "rt-def", ChatGPTAccountID: "cg-def"},
	})
	if err != nil {
		t.Fatal(err)
	}
	accLease, _, _, err := st.UpsertAccount(AccountUpsertInput{
		Label: "Lease", ChatGPTAccountID: "cg-lease", ChatGPTUserID: "u-lease", DispatchMode: GrantLease,
		Bundle: vault.TokenBundle{AccessToken: "at-lease", RefreshToken: "rt-lease", ChatGPTAccountID: "cg-lease"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetAccount(accDefault); got.DispatchMode != GrantShare {
		t.Fatalf("empty dispatch mode must default to share, got %q", got.DispatchMode)
	}
	if err := st.UpdatePool(poolID, "Strict", "", []string{accDefault, accLease}, "platform"); err != nil {
		t.Fatal(err)
	}

	// Re-auth without a dispatch mode keeps the stored mode.
	if _, _, _, err := st.UpsertAccount(AccountUpsertInput{
		ReauthAccountID: accLease, ChatGPTAccountID: "cg-lease", ChatGPTUserID: "u-lease",
		Bundle: vault.TokenBundle{AccessToken: "at-lease2", RefreshToken: "rt-lease2", ChatGPTAccountID: "cg-lease"},
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetAccount(accLease); got.DispatchMode != GrantLease || got.MaxShared != 1 {
		t.Fatalf("re-auth must keep lease mode, got %q max=%d", got.DispatchMode, got.MaxShared)
	}

	// Mode A account: share works, lease is refused even when idle.
	if _, _, err := st.ValidateGrantPreconditions(accDefault, dev.ID, GrantLease, "", 60); !errors.Is(err, ErrConflict) {
		t.Fatalf("lease on Mode A account: %v", err)
	}
	if _, _, err := st.CreateLeaseGrant(accDefault, dev.ID, "", 60, 1, vault.TokenBundle{AccessToken: "x", RefreshToken: "rt-def-2", ChatGPTAccountID: "cg-def"}, 0, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("CreateLeaseGrant on Mode A account: %v", err)
	}
	if _, _, err := st.ValidateGrantPreconditions(accDefault, dev.ID, GrantShare, "", 60); err != nil {
		t.Fatalf("share preconditions on Mode A account: %v", err)
	}
	gShare, _, err := st.CreateShareGrant(accDefault, dev.ID, "", 60, "platform")
	if err != nil {
		t.Fatalf("share on Mode A account: %v", err)
	}

	// Mode B account: every Mode A path refuses it.
	if _, _, err := st.ValidateGrantPreconditions(accLease, dev2.ID, GrantShare, "", 60); !errors.Is(err, ErrConflict) {
		t.Fatalf("share preconditions on Mode B account: %v", err)
	}
	if _, _, err := st.CreateShareGrant(accLease, dev2.ID, "", 60, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("CreateShareGrant on Mode B account: %v", err)
	}
	if _, _, err := st.RotateShareGrant(gShare.ID, accLease, "", "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("RotateShareGrant onto Mode B account: %v", err)
	}
	if _, _, err := st.RotateShareGrant(gShare.ID, "", "", "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("auto-rotation must not pick the Mode B account: %v", err)
	}
	if alt, err := st.FindAlternativeShareAccount(tID, accDefault); !errors.Is(err, ErrConflict) || alt != "" {
		t.Fatalf("FindAlternativeShareAccount returned Mode B account %q err=%v", alt, err)
	}
	if g, _ := st.GetActiveGrantForDevice(dev.ID); g == nil || g.ID != gShare.ID || g.AccountID != accDefault {
		t.Fatalf("rejected rotation mutated the share grant: %+v", g)
	}

	// Mode B account still leases normally.
	if _, _, err := st.ValidateGrantPreconditions(accLease, dev2.ID, GrantLease, "", 60); err != nil {
		t.Fatalf("lease preconditions on Mode B account: %v", err)
	}
	cur, _ := st.GetAccount(accLease)
	if _, _, err := st.CreateLeaseGrant(accLease, dev2.ID, "", 60, cur.Generation, vault.TokenBundle{AccessToken: "at-lease3", RefreshToken: "rt-lease3", ChatGPTAccountID: "cg-lease"}, 0, "platform"); err != nil {
		t.Fatalf("lease on Mode B account: %v", err)
	}
}

func TestCreateTenantRequiresCredentialsAndDisablesLegacyKey(t *testing.T) {
	st := openTestStore(t)
	for _, in := range []TenantInput{
		{Name: "NoUser", Password: "password-123456"},
		{Name: "NoPass", Username: "nopass"},
		{Name: "Neither"},
	} {
		if _, err := st.CreateTenant(in, "platform"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("CreateTenant(%+v) expected ErrInvalid, got %v", in, err)
		}
	}

	id1, err := st.CreateTenant(TenantInput{Name: "KeyA", Username: "key-a", Password: "password-a1"}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.CreateTenant(TenantInput{Name: "KeyB", Username: "key-b", Password: "password-b1"}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	var h1, h2 string
	if err := st.db.QueryRow(`SELECT key_hash FROM tenants WHERE id = ?`, id1).Scan(&h1); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRow(`SELECT key_hash FROM tenants WHERE id = ?`, id2).Scan(&h2); err != nil {
		t.Fatal(err)
	}
	if h1 == "" || h2 == "" || h1 == h2 {
		t.Fatalf("expected unique non-empty placeholder key hashes, got %q / %q", h1, h2)
	}

	// A configured login account can never be cleared.
	if err := st.UpdateTenant(id1, TenantInput{Name: "KeyA", Username: "", Status: "active", MaxDevices: 10}, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, _, err := st.LookupTenantByCredentials("key-a", "password-a1"); err != nil {
		t.Fatalf("username must survive an empty update, got %v", err)
	}

	// Legacy rows created before username/password were mandatory must name an
	// account before a password can be set.
	if _, err := st.db.Exec(`INSERT INTO tenants(id, name, username, password_hash, key_hash, status, plan_name, max_devices, max_shared_grants, max_leases, expires_at, created_at)
		VALUES('ten_legacy', 'Legacy', '', '', ?, 'active', 'Standard', 10, 0, 0, 0, 0)`, HashSHA256("legacy-key")); err != nil {
		t.Fatal(err)
	}
	err = st.UpdateTenant("ten_legacy", TenantInput{Name: "Legacy", Password: "password-l1", Status: "active", MaxDevices: 10}, "platform")
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "登录账号") {
		t.Fatalf("legacy tenant password without username expected ErrInvalid, got %v", err)
	}
	if err := st.UpdateTenant("ten_legacy", TenantInput{Name: "Legacy", Username: "legacy", Password: "password-l1", Status: "active", MaxDevices: 10}, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, _, err := st.LookupTenantByCredentials("legacy", "password-l1"); err != nil {
		t.Fatalf("legacy tenant should log in after configuring credentials, got %v", err)
	}
}
