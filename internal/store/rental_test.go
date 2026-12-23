package store

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func (f *poolFixture) rent(account, device string) Grant {
	f.t.Helper()
	g, acc, err := f.st.CreateRentalGrantTerm(account, device, "", GrantTerm{Minutes: 600}, "platform")
	if err != nil {
		f.t.Fatal(err)
	}
	if g.Kind != GrantShare || !g.Rental || g.Status != GrantStatusActive || acc.Mode != ModeShared || acc.RefreshOwner != RefreshOwnerServer {
		f.t.Fatalf("rental: %+v account: %+v", g, acc)
	}
	return g
}

func (f *poolFixture) wantFree(account string) {
	f.t.Helper()
	acc, err := f.st.GetAccount(account)
	if err != nil || acc.Mode != ModeIdle || acc.RefreshOwner != RefreshOwnerServer {
		f.t.Fatalf("account is not free: %+v %v", acc, err)
	}
}

func TestRentalHasItsAccountToItself(t *testing.T) {
	f := newPoolFixture(t)
	acc := f.account("solo", GrantLease)
	var devices []string
	for _, name := range []string{"one", "two", "three", "four"} {
		devices = append(devices, f.device(f.tenant(name)))
	}
	var wg sync.WaitGroup
	won := make(chan Grant, len(devices))
	for _, d := range devices {
		wg.Go(func() {
			g, _, err := f.st.CreateRentalGrantTerm(acc, d, "", GrantTerm{Minutes: 60}, "platform")
			if err == nil {
				won <- g
			} else if !errors.Is(err, ErrConflict) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(won)
	g, ok := <-won
	if !ok || len(won) != 0 {
		t.Fatalf("one computer should have the account, %d more do", len(won))
	}
	for _, d := range devices {
		if _, _, err := f.st.CreateShareGrant(acc, d, "", 60, "platform"); !errors.Is(err, ErrConflict) {
			t.Fatalf("shared a rented account: %v", err)
		}
	}
	list, err := f.st.ListOpenGrantsForDevice(g.DeviceID)
	if err != nil || len(list) != 1 || list[0].Kind != GrantShare || !list[0].Rental {
		t.Fatal(list, err)
	}
	snap, err := f.st.BuildSnapshot("platform", "", "", nil)
	if err != nil || snap.Summary.LeasedAccounts != 1 || snap.Summary.SharedAccounts != 0 || len(snap.Grants) != 1 || !snap.Grants[0].Rental {
		t.Fatalf("%+v %+v %v", snap.Summary, snap.Grants, err)
	}
	for _, ts := range snap.Tenants {
		if ts.ActiveShared != 0 || ts.ActiveLeases != 0 && ts.ID != g.TenantID || ts.ActiveLeases != 1 && ts.ID == g.TenantID {
			t.Fatalf("%+v", ts)
		}
	}
	used, err := f.st.LookupGrantsForUsage(g.DeviceID, []string{g.ID})
	if err != nil || used[g.ID].Kind != GrantLease {
		t.Fatal(used, err)
	}
}

// Whatever ends the use of a rental frees its account in the same transaction.
func TestRentalEndsWithItsUse(t *testing.T) {
	for name, end := range map[string]func(*Store, Grant) error{
		"stop":         func(s *Store, g Grant) error { return s.StopDispatch(g.DeviceID) },
		"stop request": func(s *Store, g Grant) error { _, _, err := s.SwitchActiveGrant(g.DeviceID, "", "stop"); return err },
		"own login":    func(s *Store, g Grant) error { _, _, err := s.SwitchActiveGrant(g.DeviceID, ""); return err },
		"release": func(s *Store, g Grant) error {
			_, _, err := s.ReleaseGrant(g.ID, "", false, DeviceOwner(g.DeviceID))
			return err
		},
		"sign out": func(s *Store, g Grant) error { return s.LogoutDevice(g.DeviceID) },
		"revoke": func(s *Store, g Grant) error {
			_, err := s.RevokeDevice(g.DeviceID, "", "test", "platform")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPoolFixture(t)
			var events []GrantActivityEvent
			f.st.SetOnGrantActivity(func(ev GrantActivityEvent) { events = append(events, ev) })
			acc := f.account("solo", GrantLease)
			g := f.rent(acc, f.device(f.tenant("user")))
			if err := end(f.st, g); err != nil {
				t.Fatal(err)
			}
			f.wantFree(acc)
			if status, _, _, _ := f.grantRow(g.ID); status != GrantStatusRevoked {
				t.Fatal(status)
			}
			if len(events) != 2 || events[0].Action != GrantActivityActivated || events[1].Action != GrantActivityRevoked {
				t.Fatalf("%+v", events)
			}
			f.rent(acc, f.device(f.tenant("next")))
		})
	}
}

func TestRentalAndShareOnOneComputer(t *testing.T) {
	f := newPoolFixture(t)
	solo, other, shared := f.account("solo", GrantLease), f.account("other", GrantLease), f.account("shared", GrantShare)
	dev := f.device(f.tenant("user"))
	share, _, err := f.st.CreateShareGrant(shared, dev, "", 600, "platform")
	if err != nil {
		t.Fatal(err)
	}
	g := f.rent(solo, dev)
	if status, _, _, _ := f.grantRow(share.ID); status != GrantStatusStandby || g.DemotedGrantID != share.ID {
		t.Fatal("the rental has to become the account in use", status, g.DemotedGrantID)
	}
	if _, _, err := f.st.CreateRentalGrantTerm(other, dev, "", GrantTerm{Minutes: 60}, "platform"); DenialCode(err) != "occupied" {
		t.Fatalf("rented a second account to one computer: %v", err)
	}
	if _, _, err := f.st.RotateShareGrant(g.ID, shared, "", "platform"); !errors.Is(err, ErrConflict) {
		t.Fatalf("rotated a rental: %v", err)
	}
	got, _, err := f.st.SwitchActiveGrant(dev, share.ID)
	if err != nil || got == nil || got.ID != share.ID {
		t.Fatal(got, err)
	}
	f.wantFree(solo)
}

func TestRentalSurvivesAnOfflineComputerUntilItEnds(t *testing.T) {
	f := newPoolFixture(t)
	acc := f.account("solo", GrantLease)
	dev := f.device(f.tenant("user"))
	g, _, err := f.st.CreateRentalGrantTerm(acc, dev, "", GrantTerm{Minutes: 5 * 1440}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.PreparePush(dev, g.ID, g.DeviceSeq, 1); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(4 * 24 * time.Hour)
	if shares, returning, lost, err := f.st.ExpireGrants(7200); err != nil || len(shares)+len(returning)+len(lost) != 0 {
		t.Fatal("an offline computer lost its account", shares, returning, lost, err)
	}
	f.now = f.now.Add(24 * time.Hour)
	shares, returning, lost, err := f.st.ExpireGrants(7200)
	if err != nil || len(shares) != 1 || shares[0].ID != g.ID || len(returning)+len(lost) != 0 {
		t.Fatal(shares, returning, lost, err)
	}
	f.wantFree(acc)
}

// Personal budgets measure shared accounts only, as they did with leases.
func TestRentalIsOutsidePersonalBudgets(t *testing.T) {
	f := newPoolFixture(t)
	solo, shared := f.account("solo", GrantLease), f.account("shared", GrantShare)
	pool := f.pool("p", solo, shared)
	tenant := f.tenant("user", TenantPoolInput{PoolID: pool})
	dev, dev2 := f.device(tenant), f.device(tenant)
	g := f.rent(solo, dev)
	share, _, err := f.st.CreateShareGrant(shared, dev2, "", 600, "platform")
	if err != nil {
		t.Fatal(err)
	}
	now := f.now.Unix()
	if _, err := f.st.db.Exec(`INSERT INTO budget_rules(id,tenant_id,scope,target_id,state,version,policy,start_ms,end_at,cap,spent,checked_at)
 VALUES('bud',?,'pool',?,'enforce',1,'{}',?,?,1,1,?)`, tenant, pool, (now-60)*1000, now+86400, now); err != nil {
		t.Fatal(err)
	}
	if err := f.st.PreparePush(dev, g.ID, g.DeviceSeq, 1); err != nil {
		t.Fatalf("a used-up budget stopped a rental: %v", err)
	}
	tx, err := f.st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.st.stopBudgetsTx(tx, true); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		t.Fatal(err)
	}
	if status, _, _, _ := f.grantRow(share.ID); status != GrantStatusRevoked {
		t.Fatal("the shared account is still in use", status)
	}
	if status, _, _, _ := f.grantRow(g.ID); status != GrantStatusActive {
		t.Fatal("the budget ended a rental", status)
	}
}

func TestRentalRequiresAnIdleRentableAccount(t *testing.T) {
	f := newPoolFixture(t)
	dev := f.device(f.tenant("user"))
	shared := f.account("shared", GrantShare)
	if _, _, err := f.st.CreateRentalGrantTerm(shared, dev, "", GrantTerm{Minutes: 60}, "platform"); DenialCode(err) != "mode_mismatch" {
		t.Fatal(err)
	}
	// A computer that still holds an old lease returns it first.
	old, solo := f.account("old", GrantLease), f.account("solo", GrantLease)
	acc, _ := f.st.GetAccount(old)
	if _, _, err := f.st.CreateLeaseGrant(old, dev, "", 60, acc.Generation, vault.TokenBundle{AccessToken: "at", RefreshToken: "rt-next"}, f.unix(time.Hour), "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.CreateRentalGrantTerm(solo, dev, "", GrantTerm{Minutes: 60}, "platform"); DenialCode(err) != "occupied" {
		t.Fatal(err)
	}
	if _, _, err := f.st.CreateRentalGrantTerm(old, f.device(f.tenant("next")), "", GrantTerm{Minutes: 60}, "platform"); DenialCode(err) != "occupied" {
		t.Fatal(err)
	}
}

func TestGrantsFromOlderServersAreNotRentals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	v, _ := vault.New(make([]byte, 32))
	st, err := Open(path, v)
	if err != nil {
		t.Fatal(err)
	}
	f := &poolFixture{t: t, st: st, now: time.Now()}
	shared, solo := f.account("shared", GrantShare), f.account("solo", GrantLease)
	dev := f.device(f.tenant("user"))
	share, _, err := st.CreateShareGrant(shared, dev, "", 600, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DROP INDEX idx_grants_rental; ALTER TABLE grants DROP COLUMN rental`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = Open(path, v); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f.st = st
	g, _, err := st.CheckActiveGrantValid(dev)
	if err != nil || g == nil || g.ID != share.ID || g.Rental {
		t.Fatal(g, err)
	}
	f.rent(solo, dev)
}
