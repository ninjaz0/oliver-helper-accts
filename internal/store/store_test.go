package store

import (
	"crypto/rand"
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
	tenantID, _, err := st.CreateTenant(TenantInput{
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

	tenID, _, err := st.CreateTenant(TenantInput{Name: "CertTenant", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1}, "platform")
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

func TestTenantSuspensionExpiryAndKeyVersionRace(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	tenID, rawKey, err := st.CreateTenant(TenantInput{
		Name: "LifeTenant", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1,
		ExpiresAt: now.Add(2 * time.Hour).Unix(),
	}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, _, kv1, err := st.LookupTenantByKeyHash(HashSHA256(rawKey))
	if err != nil || kv1 != 1 {
		t.Fatalf("expected kv=1, got %d err=%v", kv1, err)
	}

	// Rotate key before CreateTenantSession commits -> stale kv1 MUST be rejected!
	if _, err := st.RotateTenantKey(tenID, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTenantSession("sess-stale", tenID, kv1, time.Hour); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for stale key version, got %v", err)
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
		ExpiresAt: now.Add(2 * time.Hour).Unix(),
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.LookupSession("sess-ok"); err == nil {
		t.Fatal("expected suspended tenant session to fail lookup")
	}

	// Re-activate, create session, then advance clock past tenant expiry -> must reject!
	if err := st.UpdateTenant(tenID, TenantInput{
		Name: "LifeTenant", Status: "active", PlanName: "Pro", MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1,
		ExpiresAt: now.Add(2 * time.Hour).Unix(),
	}, "platform"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTenantSession("sess-exp", tenID, 2, 12*time.Hour); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Hour)
	if _, _, _, err := st.LookupSession("sess-exp"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected expired tenant session rejected with ErrForbidden, got %v", err)
	}
}

func TestRotateShareGrantAtomicPreservesExpiryAndProtectsLease(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	poolID, _ := st.CreatePool("P1", "", nil, "platform")
	tenID, _, _ := st.CreateTenant(TenantInput{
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
	if _, err := st.db.Exec(`DELETE FROM meta; DROP INDEX idx_accounts_rt_fingerprint; ALTER TABLE accounts DROP COLUMN rt_fingerprint`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	rejectWrong()
	st = open()
	defer st.Close()
	if _, _, _, err := st.UpsertAccount(in); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy fingerprint was not migrated: %v", err)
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

func makeLease(t *testing.T, st *Store) (Grant, Account, vault.TokenBundle) {
	t.Helper()
	tenant, _, err := st.CreateTenant(TenantInput{Name: NewID("tenant"), MaxLeases: 1}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	dev := registerTestDevice(t, st, tenant)
	bundle := vault.TokenBundle{AccessToken: "opaque", RefreshToken: NewID("rt"), ChatGPTAccountID: NewID("cg")}
	id, _, _, err := st.UpsertAccount(AccountUpsertInput{ChatGPTUserID: "user", Bundle: bundle, ProxyURL: "https://login:password@proxy.test:8080"})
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
	tenant, _, err := st.CreateTenant(TenantInput{Name: "other", PoolIDs: []string{p1}}, "platform")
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

func TestConcurrentTenantGrantQuota(t *testing.T) {
	st := openTestStore(t)
	for _, kind := range []string{GrantShare, GrantLease} {
		tenant, _, err := st.CreateTenant(TenantInput{Name: kind, MaxDevices: 12, MaxSharedGrants: 2, MaxLeases: 2}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		results := make(chan error, 12)
		for i := range 12 {
			dev := registerTestDevice(t, st, tenant)
			id, _, _, err := st.UpsertAccount(AccountUpsertInput{Label: fmt.Sprint(i), Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: NewID("rt")}})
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
			} else if !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
		}
		if success != 2 {
			t.Fatalf("%s grants admitted: %d", kind, success)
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
