package agent

import (
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestOfflineCardNames(t *testing.T) {
	dir := t.TempDir()
	id := "exc_0123456789abcdef4f7a18dc"
	s := LocalSnapshot{Grant: GrantSnapshot{AccountID: id, Email: "one@example.test"}}
	s.useCardNames(dir)
	if s.Grant.Email != "one@example.test" {
		t.Fatal("old record changed")
	}
	state := &store.ExclusiveState{ExclusiveAccounts: []store.ExclusiveCard{{ID: id, Email: "独享账号 18DC-2", HideInfo: true}}}
	if err := rememberCardNames(dir, state); err != nil {
		t.Fatal(err)
	}
	s.useCardNames(dir)
	if s.Grant.Email != "独享账号 18DC-2" {
		t.Fatal("lost the offline name")
	}
	state.ExclusiveAccounts[0].HideInfo = false
	state.ExclusiveAccounts[0].Email = "one@example.test"
	if err := rememberCardNames(dir, state); err != nil {
		t.Fatal(err)
	}
	s.Grant.Email = "one@example.test"
	s.useCardNames(dir)
	if s.Grant.Email != "one@example.test" {
		t.Fatal("still hidden")
	}
}

func TestHiddenLostWindowIsNotPasswordFailure(t *testing.T) {
	for _, no := range []*refusal{{status: 403}, {status: 409, code: "flow_missing"}} {
		s := &cardSignin{private: true, CardSignin: CardSignin{Phase: SigninOpen, HideInfo: true}, refused: true, cancel: func() {}}
		k := &cardKeeper{signin: s}
		if !k.lostWindowLocked(s, no) || s.Phase != SigninFailed || s.Error != errNoSignin.Error() || s.Fault != "" || s.NewID != "" {
			t.Fatal("lost window blamed the account")
		}
	}
}

// A change of visibility between the two lists of one answer shows nowhere.
func TestCardNamesAgree(t *testing.T) {
	const id, name = "exc_0123456789abcdef01234567", "独享账号 4567"
	s := LocalSnapshot{
		ExclusiveState: &store.ExclusiveState{ExclusiveAccounts: []store.ExclusiveCard{{ID: id, Email: name}}},
		CloudGrants: []store.DeviceGrantView{{ID: "g1", AccountID: id, Email: "one@example.test", Label: "one@example.test"},
			{ID: "g2", AccountID: "acc_other", Email: "pool@example.test", Label: "pool"}},
	}
	s.useCardNames(t.TempDir())
	if g := s.CloudGrants[0]; g.Email != name || g.Label != name {
		t.Fatal(g)
	}
	if g := s.CloudGrants[1]; g.Email != "pool@example.test" || g.Label != "pool" {
		t.Fatal(g)
	}
}
