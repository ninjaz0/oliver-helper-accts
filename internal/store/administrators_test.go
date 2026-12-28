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
		if err := s.ChangeAdministrator(a, action, "admin:"+a); !errors.Is(err, ErrConflict) {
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
	if err != nil || len(snap.Tenants) != 2 || !snap.Tenants[0].Staff || !snap.Tenants[1].Staff || snap.Summary.TotalTenants != 0 {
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

func TestAdministratorCountsAndDemotion(t *testing.T) {
	s := openTestStore(t)
	readyAdministrator(t, s, "staff")
	now := s.Now().Unix()
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("INSERT INTO pools(id,name,created_at) VALUES('one','one',0),('two','two',0),('old','old',0)")
	run("INSERT INTO accounts(id,label,enc_tokens,created_at,updated_at,deleted_at) VALUES('a','a',x'00',1,1,0),('b','b',x'00',1,1,0)")
	run("INSERT INTO pool_accounts VALUES('one','a'),('two','a'),('old','b')")
	for _, c := range []struct {
		name              string
		accounts, devices int
		active            bool
	}{
		{"blank", 0, 0, false}, {"computer", 0, 1, true}, {"stock", 1, 0, true}, {"past", 0, 0, false}, {"blocked", 0, 1, false}, {"private", 1, 0, true},
	} {
		id, _, err := s.CreateAdministrator(c.name, c.name, "platform")
		if err != nil {
			t.Fatal(err)
		}
		switch c.name {
		case "computer", "blocked":
			run("INSERT INTO devices(id,tenant_id,name,created_at) VALUES(?,?,?,1)", c.name, id, c.name)
			if c.name == "blocked" {
				run("UPDATE tenants SET status='suspended' WHERE id=?", id)
			}
		case "stock":
			run("INSERT INTO tenant_pools VALUES(?1,'one',0),(?1,'two',0),(?1,'old',?2)", id, now-1)
		case "private", "past":
			end := now + 3600
			if c.name == "past" {
				end = now - 1
				run("INSERT INTO devices(id,tenant_id,name,status,created_at) VALUES('gone',?,'gone','revoked',1)", id)
			}
			run("INSERT INTO exclusive_accounts(id,email,enc_profile,created_at,ends_at,tenant_id) VALUES(?1,?1,x'00',1,?2,?3)", c.name, end, id)
		}
		list, err := s.Administrators()
		if err != nil || len(list) != 2 {
			t.Fatal(list, err)
		}
		for _, a := range list {
			if a.ID == id && (a.Accounts != c.accounts || a.Devices != c.devices) {
				t.Fatal(c.name, a)
			}
		}
		if err := s.ChangeAdministrator(id, "revoke", "platform_key"); err != nil {
			t.Fatal(err)
		}
		var active, dedicated, admin bool
		if err := s.db.QueryRow("SELECT status='active',dedicated,is_admin FROM tenants JOIN administrator_directory ON tenant_id=id WHERE id=?", id).Scan(&active, &dedicated, &admin); err != nil || active != c.active || dedicated != (c.accounts+c.devices == 0) || admin {
			t.Fatal(c.name, err, active, dedicated, admin)
		}
	}
}

func TestAdministratorRemovalSessions(t *testing.T) {
	s := openTestStore(t)
	id := readyAdministrator(t, s, "primary")
	m, err := s.LoginMethods(id)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CreateAdminTenantSession("other", id, m.Version, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err = s.AddPasskey(id, "primary", "more", "another", []byte("fiction"), 0); err != nil {
		t.Fatal(err)
	}
	if err = s.EditPasskey(id, "primary", "more", "", true); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = s.LookupSession("other"); !errors.Is(err, ErrNotFound) {
		t.Fatal("other session retained")
	}
	if _, _, _, err = s.LookupSession("primary"); err != nil {
		t.Fatal(err)
	}
}
func TestAdministratorBalanceAndRegrant(t *testing.T) {
	s := openTestStore(t)
	readyAdministrator(t, s, "staff")
	for _, name := range []string{"retired", "funded"} {
		id, _, err := s.CreateAdministrator(name, name, "platform_key")
		if err != nil {
			t.Fatal(err)
		}
		if name == "funded" {
			if _, err = s.AdjustWallet(id, 100, 0, "sample", "sample", "platform_key"); err != nil {
				t.Fatal(err)
			}
		}
		if err = s.ChangeAdministrator(id, "revoke", "platform_key"); err != nil {
			t.Fatal(err)
		}
		var active bool
		if err = s.db.QueryRow("SELECT status='active' FROM tenants WHERE id=?", id).Scan(&active); err != nil || active != (name == "funded") {
			t.Fatal(name, err, active)
		}
		if err = s.ChangeAdministrator(id, "grant", "platform_key"); err != nil {
			t.Errorf("%s regrant: %v", name, err)
		}
	}
}
