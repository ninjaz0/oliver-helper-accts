package store

import (
	"errors"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestLoginGuardInsideWriteTransactions(t *testing.T) {
	st := openTestStore(t)
	isAdmin := true
	id, err := st.CreateTenant(TenantInput{Username: "ops", Name: "Ops", Password: "ops-pass-1", IsAdmin: &isAdmin}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err = st.CreateSession("admin", "platform", id, time.Hour); err != nil {
		t.Fatal(err)
	}
	guard := NewLoginGuard("admin", Account{})
	if err = st.CheckLogin(guard, ""); err != nil {
		t.Fatal(err)
	}
	card, in := newExclusiveTest(t, st, "a@example.test")
	in.Login = &guard
	// Keep the session row to verify the role check itself.
	if _, err = st.db.Exec(`UPDATE tenants SET is_admin=0 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err = st.SaveExclusiveLogin(card.ID, 0, in); !errors.Is(err, ErrForbidden) {
		t.Fatal("demotion ignored on exclusive save", err)
	}
	if _, err = st.CreateExclusiveDraft(ExclusiveInput{}, "platform", &guard); !errors.Is(err, ErrForbidden) {
		t.Fatal("draft not fenced", err)
	}
	if _, _, _, err = st.UpsertAccount(in); !errors.Is(err, ErrForbidden) {
		t.Fatal("demotion ignored on pool save", err)
	}
	if _, err = st.db.Exec(`UPDATE tenants SET is_admin=1, status='suspended' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err = st.SaveExclusiveLogin(card.ID, 0, in); !errors.Is(err, ErrForbidden) {
		t.Fatal("suspension ignored", err)
	}
	if err = st.CreateSession("expired", "platform", "", -time.Minute); err != nil {
		t.Fatal(err)
	}
	guard = NewLoginGuard("expired", Account{})
	if _, _, _, err = st.UpsertAccount(in); !errors.Is(err, ErrForbidden) {
		t.Fatal("expired session accepted", err)
	}
	if err = st.CreateSession("tenant", "tenant", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	guard = NewLoginGuard("tenant", Account{})
	if _, _, _, err = st.UpsertAccount(in); !errors.Is(err, ErrForbidden) {
		t.Fatal("tenant session accepted", err)
	}
	if err = st.CreateSession("valid", "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	guard = NewLoginGuard("valid", Account{})
	in.PlanType = ""
	if err = st.SaveExclusiveLogin(card.ID, 0, in); !errors.Is(err, ErrInvalid) {
		t.Fatal("unknown initial plan accepted", err)
	}
	if a := loadExclusiveTest(t, st, card.ID); a.Generation != 0 || a.AccountID != "" {
		t.Fatal("rejected identity saved")
	}
}

func TestLoginGuardPreventsStalePoolReplacement(t *testing.T) {
	st := openTestStore(t)
	if err := st.CreateSession("owner", "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	guard := NewLoginGuard("owner", Account{})
	in := AccountUpsertInput{Login: &guard, Label: "demo", SourceKind: "login", Actor: "platform", Bundle: vault.TokenBundle{AccessToken: "at", RefreshToken: "rt"}}
	id, _, _, err := st.UpsertAccount(in)
	if err != nil {
		t.Fatal(err)
	}
	a, err := st.GetAccount(id)
	if err != nil {
		t.Fatal(err)
	}
	guard = NewLoginGuard("owner", a)
	if _, _, _, err = st.UpsertAccount(in); !errors.Is(err, ErrConflict) {
		t.Fatal("reauth degraded to create", err)
	}
	in.ReauthAccountID = id
	for _, stmt := range []string{`generation=generation+1`, `mode='needs_relogin'`, `refresh_owner='device:other'`, `proxy_url='http://127.0.0.1:1234'`, `label='renamed'`, `max_shared=9`} {
		guard = NewLoginGuard("owner", a)
		if _, err := st.db.Exec("UPDATE accounts SET "+stmt+" WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err = st.UpsertAccount(in); !errors.Is(err, ErrConflict) {
			t.Fatal("stale replacement", stmt, err)
		}
		a, err = st.GetAccount(id)
		if err != nil {
			t.Fatal(err)
		}
	}
	guard = NewLoginGuard("owner", a)
	if err := st.DeleteAccount(id, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = st.UpsertAccount(in); !errors.Is(err, ErrAccountDeleted) {
		t.Fatal("deleted account accepted by LoginGuard", err)
	}
}
