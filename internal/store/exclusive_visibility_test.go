package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestExclusiveVisibilityOnlyChangesPresentation(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d, other := f.laptop(u), f.laptop(u)
	id := f.unseen("cedar", "plus")
	f.fund(u, 5000, 0)
	o := f.buy(u, f.plus(1000), "")
	f.signIn(u, d, id, "one")
	begun := f.begin(u, other, id)
	_, err := f.st.ExclusiveSecret(u, d, id, "password")
	exclusiveOK(t, err)
	before := f.dump("audit_logs", "exclusive_accounts", "exclusive_aliases")
	original := loadExclusiveTest(t, f.st, id)
	hide := true
	exclusiveOK(t, f.st.EditExclusive(id, ExclusiveEdit{HideInfo: &hide}, "platform"))
	if !slices.Equal(before, f.dump("audit_logs", "exclusive_accounts", "exclusive_aliases")) {
		t.Fatal("unrelated data changed")
	}
	after := loadExclusiveTest(t, f.st, id)
	if !after.HideInfo || original.VerifiedAt != after.VerifiedAt || original.EndsAt != after.EndsAt || original.LoginNote != after.LoginNote || original.Generation != after.Generation {
		t.Fatal("changed service")
	}
	f.audited(id, "exclusive.edit", "已修改账号信息显示设置")
	if _, err = f.st.SigninBegan(other, id, begun); err != nil {
		t.Fatal(err)
	}
	if _, err = f.st.ExclusiveSigninSecret(u, d, id, "password", begun); !errors.Is(err, ErrForbidden) {
		t.Fatal("accepted another device's flow")
	}
	if _, err = f.st.ExclusiveSecret(u, d, id, "password"); !errors.Is(err, ErrForbidden) {
		t.Fatal("password exposed")
	}
	name := ExclusiveAlias(id)
	admin, err := f.st.BuildSnapshot("platform", "", nil)
	exclusiveOK(t, err)
	if a := admin.ExclusiveAccounts[0]; a.Email != original.Email || !a.PasswordViewed || a.DisplayName != name {
		t.Fatal("admin lost lookup or reminder")
	}
	mine, err := f.st.BuildSnapshot("tenant", u, nil)
	exclusiveOK(t, err)
	device, err := f.st.ExclusiveState(u, d)
	exclusiveOK(t, err)
	grants, err := f.st.ListOpenGrantsForDevice(d)
	exclusiveOK(t, err)
	delivered, _, err := f.st.DeliveryTokens(id, u, d)
	exclusiveOK(t, err)
	shop, err := f.st.ClientShop(u)
	exclusiveOK(t, err)
	if len(grants) != 1 || grants[0].Email != name || grants[0].Label != name || delivered.Email != name || shop.Orders[0].CardEmail != name {
		t.Fatal("display names disagree")
	}
	for where, value := range map[string]any{"portal": mine, "device": device, "grants": grants, "stream": delivered, "store": shop} {
		b, err := json.Marshal(value)
		exclusiveOK(t, err)
		if !strings.Contains(string(b), name) || strings.Contains(string(b), original.Email) || strings.Contains(string(b), "passwordViewed") {
			t.Errorf("bad projection in %s", where)
		}
	}
	readOrder := func() {
		orders, _, err := f.st.Orders(u, "", 0, 20)
		exclusiveOK(t, err)
		if len(orders) != 1 || orders[0].ID != o.ID || orders[0].CardEmail != name {
			t.Fatal("order did not keep its display name")
		}
	}
	readOrder()
	p, err := f.st.PreviewAccountDeletion(id)
	exclusiveOK(t, err)
	_, err = f.st.ConfirmAccountDeletion(id, "platform", DeletionInput{ImpactVersion: p.ImpactVersion, OrderAction: "none"})
	exclusiveOK(t, err)
	readOrder()
}

func TestExclusiveVisibilityMigration(t *testing.T) {
	key, err := vault.New(make([]byte, 32))
	exclusiveOK(t, err)
	path := filepath.Join(t.TempDir(), "accts.db")
	open := func() *poolFixture {
		s, err := Open(path, key)
		exclusiveOK(t, err)
		return &poolFixture{t: t, st: s, now: time.Now()}
	}
	f := open()
	id := f.unseen("before", "plus")
	_, err = f.st.db.Exec("ALTER TABLE exclusive_accounts DROP COLUMN hide_info")
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.Close())
	f = open()
	if loadExclusiveTest(t, f.st, id).HideInfo {
		t.Fatal("existing card hidden")
	}
	hidden, err := f.st.CreateExclusive(ExclusiveInput{Email: "after@example.test", Password: demoExclusivePassword, TOTPSecret: demoExclusiveSeed, Plan: "plus", HideInfo: true}, "platform")
	exclusiveOK(t, err)
	// The previous server names the columns it writes.
	_, err = f.st.db.Exec("UPDATE exclusive_accounts SET note='test' WHERE id=?", hidden)
	exclusiveOK(t, err)
	_, err = f.st.db.Exec("DROP TABLE exclusive_aliases")
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.Close())
	f = open()
	defer f.st.Close()
	var ordinal int
	exclusiveOK(t, f.st.db.QueryRow("SELECT ordinal FROM exclusive_aliases WHERE card_id=?", hidden).Scan(&ordinal))
	if ordinal != 1 || !loadExclusiveTest(t, f.st, hidden).HideInfo || f.noteOf(hidden) != "test" {
		t.Fatal("setting lost on reopening")
	}
}

func TestHiddenFourDigitName(t *testing.T) {
	if got := ExclusiveAlias("exc_0123456789abcdef4f7a18dc"); got != "独享账号 18DC" {
		t.Fatal(got)
	}
}

func TestHiddenNameCollision(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d := f.laptop(u)
	f.fund(u, 5000, 0)
	product := f.plus(1000)
	names := map[string]string{"exc_0000000000000000000018dc": "独享账号 18DC", "exc_1111111111111111111118dc": "独享账号 18DC-2"}
	hide := func(id string, value bool) {
		t.Helper()
		exclusiveOK(t, f.st.EditExclusive(id, ExclusiveEdit{HideInfo: &value}, "platform"))
	}
	for i, label := range []string{"zero", "one"} {
		id := "exc_" + strings.Repeat(string(rune('0'+i)), 20) + "18dc"
		old := f.unseen(label, "plus")
		sealed, err := f.st.vault.SealExclusiveProfile(id, label+"@example.test", vault.ExclusiveProfile{Password: demoExclusivePassword, TOTPSecret: demoExclusiveSeed})
		exclusiveOK(t, err)
		_, err = f.st.db.Exec("UPDATE exclusive_accounts SET id=?, enc_profile=? WHERE id=?", id, sealed, old)
		exclusiveOK(t, err)
		f.buy(u, product, "")
		f.signIn(u, d, id, label)
		hide(id, true)
	}
	check := func() {
		t.Helper()
		admin, err := f.st.BuildSnapshot("platform", "", nil)
		exclusiveOK(t, err)
		customer, err := f.st.ExclusiveState(u, d)
		exclusiveOK(t, err)
		orders, _, err := f.st.Orders(u, "", 0, 20)
		exclusiveOK(t, err)
		if len(admin.ExclusiveAccounts) != 2 || len(customer.ExclusiveAccounts) != 2 || len(orders) != 2 {
			t.Fatal("missing cards")
		}
		for _, a := range admin.ExclusiveAccounts {
			if names[a.ID] != a.DisplayName {
				t.Fatalf("admin: %q", a.DisplayName)
			}
		}
		for _, a := range customer.ExclusiveAccounts {
			if names[a.ID] != a.Email {
				t.Fatalf("owner: %q", a.Email)
			}
		}
		for _, o := range orders {
			if names[o.CardID] != o.CardEmail {
				t.Fatalf("order: %q", o.CardEmail)
			}
		}
		grants, err := f.st.ListOpenGrantsForDevice(d)
		exclusiveOK(t, err)
		if len(grants) != 1 || names[grants[0].AccountID] != grants[0].Email {
			t.Fatal("wrong current card")
		}
	}
	check()
	for id := range names {
		hide(id, false)
		hide(id, true)
	}
	check()
}
