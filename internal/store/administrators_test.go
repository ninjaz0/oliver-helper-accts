package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func readyAdministrator(t *testing.T, s *Store, name string) string {
	t.Helper()
	id, temp, err := s.CreateAdministrator(name, name, "platform_key")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CreateAdminTenantSession(name, id, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err = s.DescribeSession(name, "local", "test", RestrictPassword, false); err != nil {
		t.Fatal(err)
	}
	if err = s.ChangePassword(id, name, temp, "permanent-password"); err != nil {
		t.Fatal(err)
	}
	if err = s.AddPasskey(id, name, "key-"+name, name, []byte("fake"), 0); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAdministratorGuards(t *testing.T) {
	s := openTestStore(t)
	a := readyAdministrator(t, s, "alice")
	for _, action := range []string{"reset", "suspend", "revoke"} {
		if err := s.ChangeAdministrator(a, action, "platform_key"); !errors.Is(err, ErrConflict) {
			t.Fatal(action, err)
		}
	}
	b := readyAdministrator(t, s, "bob")
	for _, action := range []string{"suspend", "revoke"} {
		if err := s.ChangeAdministrator(a, action, "admin:"+a); !errors.Is(err, ErrConflict) {
			t.Fatal(action, err)
		}
	}
	var wg sync.WaitGroup
	outcomes := make(chan error, 2)
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		wg.Go(func() { outcomes <- s.ChangeAdministrator(pair[0], "suspend", "admin:"+pair[1]) })
	}
	wg.Wait()
	one, two := <-outcomes, <-outcomes
	if one == nil {
		one, two = two, one
	}
	if two != nil || !errors.Is(one, ErrConflict) {
		t.Fatalf("mutual suspend: %v %v", one, two)
	}
	list, err := s.Administrators()
	if err != nil || len(list) != 2 || list[0].Status == list[1].Status {
		t.Fatal(list, err)
	}
	for _, adm := range list {
		if adm.Status == "active" {
			continue
		}
		if _, _, _, err = s.LookupSession(adm.Username); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		for _, action := range []string{"restore", "reset", "revoke"} {
			if err = s.ChangeAdministrator(adm.ID, action, "platform_key"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = s.PasskeyOwner("key-" + adm.Username); err == nil {
			t.Fatal("reset retained key")
		}
	}
	snap, err := s.BuildSnapshot("platform", "", func(string) bool { return false })
	if err != nil || len(snap.Tenants) != 0 || snap.Summary.TotalTenants != 0 {
		t.Fatal(err, snap.Tenants)
	}
}

func TestAdministratorPasskeys(t *testing.T) {
	s := openTestStore(t)
	a := readyAdministrator(t, s, "alice")
	b := readyAdministrator(t, s, "bob")
	if err := s.EditPasskey(a, "alice", "key-alice", "", true); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := s.EditPasskey(a, "alice", "key-bob", "other", false); err == nil {
		t.Fatal("cross-account rename")
	}
	if err := s.AddPasskey(b, "alice", "another", "", []byte("wrong"), 0); err == nil {
		t.Fatal("cross-account enrollment")
	}
	for i := 1; i <= 10; i++ {
		err := s.AddPasskey(a, "alice", fmt.Sprint(i), "", []byte{1}, 0)
		if (i == 10) != errors.Is(err, ErrConflict) || i < 10 && err != nil {
			t.Fatal(i, err)
		}
	}
	o, err := s.PasskeyOwner("key-alice")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []uint32{0, 0, 2, 3} {
		if err = s.UsePasskey(o, "key-alice", n); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []uint32{3, 2, 0} {
		if err = s.UsePasskey(o, "key-alice", n); !errors.Is(err, ErrForbidden) {
			t.Fatal(n, err)
		}
	}
	alerts, err := s.Alerts(10)
	if err != nil || len(alerts) != 1 || alerts[0].Kind != "passkey_counter" || alerts[0].Count != 3 {
		t.Fatal(alerts, err)
	}
	if err = s.EditPasskey(a, "alice", "key-alice", "", true); err != nil {
		t.Fatal(err)
	}
	if s.UsePasskey(o, "key-alice", 4) == nil {
		t.Fatal("deleted key still accepted")
	}
}

// Recreate the preceding layout by leaving out only this feature's tables.
// Existing identities and sessions must survive both installation and reopen.
func TestAdministratorSchemaUpgrade(t *testing.T) {
	s := openTestStore(t)
	var path string
	if err := s.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	admin := true
	id, err := s.CreateTenant(TenantInput{Name: "Existing", Username: "existing", Password: "example-password", IsAdmin: &admin}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CreateAdminTenantSession("original", id, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err = s.CreateSession("emergency", "platform", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("DROP TABLE administrator_passkeys; DROP TABLE administrator_directory"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		next, err := Open(path, s.vault)
		if err != nil {
			t.Fatal(err)
		}
		for cookie, want := range map[string]string{"original": id, "emergency": ""} {
			role, got, _, err := next.LookupSession(cookie)
			if err != nil || role != "platform" || got != want {
				t.Fatal(role, got, err)
			}
		}
		if rows, err := next.Administrators(); err != nil || len(rows) != 1 || rows[0].ID != id {
			t.Fatal(rows, err)
		}
		if err = next.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
