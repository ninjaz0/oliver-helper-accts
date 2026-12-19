package store

import (
	"crypto/rand"
	"errors"
	"path/filepath"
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
	accepted, err := st.AcceptLeaseTokenUpload(lease.ID, accID, dev1.ID, 3, rotated, now.Add(8*time.Hour).Unix())
	if err != nil || !accepted {
		t.Fatalf("expected gen=3 upload accepted, got accepted=%v err=%v", accepted, err)
	}
	staleAccepted, err := st.AcceptLeaseTokenUpload(lease.ID, accID, dev1.ID, 2, fresh, now.Add(6*time.Hour).Unix())
	if err != nil || staleAccepted {
		t.Fatalf("expected stale gen=2 rejected, got accepted=%v err=%v", staleAccepted, err)
	}

	// Wrong device upload must be rejected.
	wrongAccepted, err := st.AcceptLeaseTokenUpload(lease.ID, accID, dev2.ID, 99, rotated, now.Add(8*time.Hour).Unix())
	if err != nil || wrongAccepted {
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
