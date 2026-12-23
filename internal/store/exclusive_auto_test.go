package store

import (
	"testing"
	"time"
)

func (f *poolFixture) wantAuto(owner string, want bool) {
	f.t.Helper()
	if u := mustSnap(f.t, f.st, "tenant", owner).Tenants[0]; u.ExclusiveAutoSwitch != want {
		f.t.Fatalf("%s: automatic switching is %t, want %t", u.Name, u.ExclusiveAutoSwitch, want)
	}
}

func TestSecondCardSwitchesAutoOnUnlessChosen(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	// The form for a new user sends the switch as off without a click on it.
	off := false
	u, err := s.CreateTenant(TenantInput{UserKind: UserKindExclusive, Username: "alice", Name: "alice", Password: "example-pass-123", ExclusiveAutoSwitch: &off}, "platform")
	exclusiveOK(t, err)
	f.assign(u, "a1", "plus")
	f.wantAuto(u, false)
	f.assign(u, "a2", "pro")
	f.wantAuto(u, true)
	var count int
	exclusiveOK(t, s.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE tenant_id=? AND action='exclusive.auto_switch_set' AND actor='system'`, u).Scan(&count))
	if count != 1 {
		t.Fatal("the change is not in the audit log", count)
	}
	exclusiveOK(t, s.SetExclusiveAutoSwitch(u, false, "tenant"))
	f.assign(u, "a3", "plus")
	f.wantAuto(u, false)
}

func TestEndedCardIsNoSecondCard(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	u := exclusiveUser(t, s, "bob")
	first := f.assign(u, "b1", "plus")
	f.now = f.now.Add(time.Minute)
	// This is how a failed card leaves its order before the next one arrives.
	tx, err := s.db.Begin()
	exclusiveOK(t, err)
	exclusiveOK(t, detachCardTx(tx, first, s.Now().Unix()))
	exclusiveOK(t, tx.Commit())
	f.assign(u, "b2", "plus")
	f.wantAuto(u, false)
	f.assign(u, "b3", "plus")
	f.wantAuto(u, true)
}

func TestAutoChoiceSurvivesTheChangeToPools(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	for _, tc := range []struct {
		name       string
		turnOff    bool
		wantSecond bool
	}{{"default", false, true}, {"refused", true, false}} {
		u := exclusiveUser(t, s, tc.name)
		f.assign(u, tc.name+"1", "plus")
		f.assign(u, tc.name+"2", "plus")
		if tc.turnOff {
			exclusiveOK(t, s.SetExclusiveAutoSwitch(u, false, "tenant"))
		}
		f.now = f.now.Add(time.Minute)
		_, err := s.db.Exec(`UPDATE exclusive_accounts SET ends_at=? WHERE tenant_id=?`, s.Now().Unix(), u)
		exclusiveOK(t, err)
		for _, kind := range []string{UserKindPool, UserKindExclusive} {
			exclusiveOK(t, s.UpdateTenant(u, TenantInput{Name: tc.name, MaxDevices: 1, UserKind: kind}, "platform"))
			f.wantAuto(u, false)
		}
		f.assign(u, tc.name+"3", "plus")
		f.wantAuto(u, false)
		f.assign(u, tc.name+"4", "plus")
		f.wantAuto(u, tc.wantSecond)
	}
}

func TestAutoDefaultForExistingOwners(t *testing.T) {
	f := newPoolFixture(t)
	s := f.st
	owner := func(name string, cards int) string {
		u := exclusiveUser(t, s, name)
		for i := range cards {
			f.assign(u, name+string(rune('0'+i)), "plus")
		}
		return u
	}
	untouched, refused, enabled, single := owner("untouched", 2), owner("refused", 2), owner("enabled", 1), owner("single", 1)
	lapsed := owner("lapsed", 2)
	// The state that 0.6.0 leaves behind: off unless somebody switched it on.
	_, err := s.db.Exec(`UPDATE tenants SET exclusive_auto_switch=0; DELETE FROM audit_logs WHERE action='exclusive.auto_switch_set'`)
	exclusiveOK(t, err)
	exclusiveOK(t, s.SetExclusiveAutoSwitch(refused, true, "tenant"))
	exclusiveOK(t, s.SetExclusiveAutoSwitch(refused, false, "tenant"))
	exclusiveOK(t, s.SetExclusiveAutoSwitch(enabled, true, "tenant"))
	f.now = f.now.Add(time.Minute)
	_, err = s.db.Exec(`UPDATE exclusive_accounts SET ends_at=? WHERE tenant_id=?`, s.Now().Unix(), lapsed)
	exclusiveOK(t, err)
	_, err = s.db.Exec(`UPDATE tenants SET exclusive_auto_chosen=0`)
	exclusiveOK(t, err)
	tx, err := s.db.Begin()
	exclusiveOK(t, err)
	defer tx.Rollback()
	exclusiveOK(t, s.migrateExclusiveAuto(tx, s.Now().Unix()))
	exclusiveOK(t, tx.Commit())
	check := func() {
		t.Helper()
		f.wantAuto(untouched, true)
		f.wantAuto(refused, false)
		f.wantAuto(enabled, true)
		f.wantAuto(single, false)
		f.wantAuto(lapsed, false)
	}
	check()
	// A later start must not undo what the owner does then.
	exclusiveOK(t, s.SetExclusiveAutoSwitch(untouched, false, "tenant"))
	f.now = f.now.Add(time.Hour)
	exclusiveOK(t, s.initialize())
	f.wantAuto(untouched, false)
	f.assign(refused, "refused-next", "plus")
	f.wantAuto(refused, false)
	f.assign(single, "single-next", "plus")
	f.wantAuto(single, true)
}

// A card that waits in after-sales is no second card.
func TestCardInAftersaleIsNoSecondCard(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d := f.laptop(u)
	f.fund(u, 5000, 0)
	p := f.plus(1000)
	first := f.unseen("one", "plus")
	f.buy(u, p, "")
	f.signIn(u, d, first, "a")
	_, err := f.refuse(u, d, first, "blocked")
	exclusiveOK(t, err)
	f.unseen("two", "plus")
	f.buy(u, p, "")
	auto := func() bool {
		s, err := f.st.ExclusiveState(u, d)
		exclusiveOK(t, err)
		return s.ExclusiveAutoSwitch
	}
	if auto() {
		t.Fatal("counts a card that is out of use")
	}
	exclusiveOK(t, f.st.EditExclusive(first, ExclusiveEdit{}, "platform"))
	f.signIn(u, d, first, "b")
	if !auto() {
		t.Fatal("two cards work")
	}
}
