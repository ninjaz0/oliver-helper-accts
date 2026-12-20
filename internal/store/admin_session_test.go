package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestAdminTenantSessionLifecycle(t *testing.T) {
	st := openTestStore(t)
	yes, no := true, false
	adminID, err := st.CreateTenant(TenantInput{Name: "Ops", Username: "ops", Password: "ops-pass-1", IsAdmin: &yes}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	userID, err := st.CreateTenant(TenantInput{Name: "User", Username: "user", Password: "user-pass-1"}, "platform")
	if err != nil {
		t.Fatal(err)
	}

	_, _, _, kv, isAdmin, err := st.LookupTenantByCredentials("ops", "ops-pass-1")
	if err != nil || !isAdmin {
		t.Fatalf("admin credentials: admin=%v err=%v", isAdmin, err)
	}
	if _, _, _, _, isAdmin, _ := st.LookupTenantByCredentials("user", "user-pass-1"); isAdmin {
		t.Fatal("regular tenant must not be admin")
	}

	// Only is_admin tenants can open a platform session.
	if err := st.CreateAdminTenantSession("s-user", userID, 1, time.Hour); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-admin platform session must be refused, got %v", err)
	}
	if err := st.CreateAdminTenantSession("s-admin", adminID, kv, time.Hour); err != nil {
		t.Fatal(err)
	}
	role, tid, name, err := st.LookupSession("s-admin")
	if err != nil || role != "platform" || tid != adminID || name != "Ops" {
		t.Fatalf("admin session lookup: %s %s %s %v", role, tid, name, err)
	}

	// A stray platform session row linked to a non-admin tenant is never honored.
	if err := st.CreateSession("s-forged", "platform", userID, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.LookupSession("s-forged"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("platform session for non-admin tenant must be rejected, got %v", err)
	}

	// Updates without IsAdmin keep the flag and the session.
	if err := st.UpdateTenant(adminID, TenantInput{Name: "Ops", Username: "ops", MaxDevices: 5}, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.LookupSession("s-admin"); err != nil {
		t.Fatalf("unrelated update must keep admin session: %v", err)
	}
	// Revoking admin deletes every session of the tenant.
	if err := st.UpdateTenant(adminID, TenantInput{Name: "Ops", Username: "ops", MaxDevices: 5, IsAdmin: &no}, "platform"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.LookupSession("s-admin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("demotion must delete admin sessions, got %v", err)
	}
}

func TestIsAdminColumnMigratesLegacyTenants(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	v, _ := vault.New(make([]byte, 32))
	st, err := Open(path, v)
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.CreateTenant(TenantInput{Name: "Legacy", Username: "legacy", Password: "legacy-pass-1"}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Simulate a pre-is_admin database.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE tenants DROP COLUMN is_admin`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err = Open(path, v)
	if err != nil {
		t.Fatalf("reopen legacy db: %v", err)
	}
	defer st.Close()
	if _, _, _, _, isAdmin, err := st.LookupTenantByCredentials("legacy", "legacy-pass-1"); err != nil || isAdmin {
		t.Fatalf("migrated tenant: admin=%v err=%v (id=%s)", isAdmin, err, id)
	}
}
