package store

import (
	"database/sql"
	_ "embed"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Made with the code of the tag v0.6.0, and with that of 55f5a52 on the main
// branch, which is what ran last before 0.7.0.
var (
	//go:embed testdata/schema-0.6.0.sql
	schema060 string
	//go:embed testdata/schema-55f5a52.sql
	schema060Purchases string
)

// columns lists what each table of a database has. The order may differ.
func columns(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	rows, err := db.Query(`SELECT m.name,c.name,c.type,c."notnull",COALESCE(c.dflt_value,''),c.pk FROM sqlite_master m, pragma_table_info(m.name) c WHERE m.type='table' ORDER BY m.name,c.name`)
	exclusiveOK(t, err)
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var table, name, kind, preset string
		var required, key int
		exclusiveOK(t, rows.Scan(&table, &name, &kind, &required, &preset, &key))
		out[table] = append(out[table], fmt.Sprintf("%s %s required=%d default=%q key=%d", name, kind, required, preset, key))
	}
	exclusiveOK(t, rows.Err())
	return out
}

// objects lists the tables, indexes and triggers.
func objects(t *testing.T, db *sql.DB) (out []string) {
	t.Helper()
	rows, err := db.Query(`SELECT type||' '||name FROM sqlite_master ORDER BY 1`)
	exclusiveOK(t, err)
	defer rows.Close()
	for rows.Next() {
		var name string
		exclusiveOK(t, rows.Scan(&name))
		out = append(out, name)
	}
	exclusiveOK(t, rows.Err())
	return out
}

// 0.7.0 adds columns for several features: who is an insider, sign-ins on
// computers, faults and the quota checks of cards, releases of the client. In
// whatever order they come, the result is what a new server has.
func TestUpgradeFrom060(t *testing.T) {
	if !strings.Contains(schema060Purchases, "topup_purchases") {
		t.Fatal("the wrong schema")
	}
	for name, schema := range map[string]string{"v0.6.0": schema060, "55f5a52": schema060Purchases} {
		t.Run(name, func(t *testing.T) { upgradeFrom(t, schema) })
	}
}

func upgradeFrom(t *testing.T, schema string) {
	v, err := vault.New(make([]byte, 32))
	exclusiveOK(t, err)
	check, err := v.KeyCheckToken()
	exclusiveOK(t, err)
	path := filepath.Join(t.TempDir(), "accts.db")
	raw, err := sql.Open("sqlite", path)
	exclusiveOK(t, err)
	for _, q := range []string{schema,
		`INSERT INTO meta(key,value) VALUES('tenant_pool_expiry_migrated_v1','1')`,
		`INSERT INTO tenants(id,name,username,key_hash,user_kind,exclusive_auto_switch,created_at) VALUES('u','小王','wang','h','exclusive',1,100)`,
		`INSERT INTO devices(id,tenant_id,name,os,created_at) VALUES('d','u','Mac','darwin',100)`,
		`INSERT INTO exclusive_accounts(id,email,enc_profile,plan_type,tenant_id,created_at,ends_at) VALUES('x','one@example.test',x'00','plus','u',100,9999999999)`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%v in %.80s", err, q)
		}
	}
	_, err = raw.Exec(`INSERT INTO meta(key,value) VALUES('vault_key_check',?)`, check)
	exclusiveOK(t, err)
	exclusiveOK(t, raw.Close())

	fresh, err := Open(filepath.Join(t.TempDir(), "fresh.db"), v)
	exclusiveOK(t, err)
	defer fresh.Close()
	want := columns(t, fresh.db)
	if want["exclusive_signins"] == nil {
		t.Fatal("the test does not see the new tables")
	}
	for range 2 { // the second start finds nothing to do
		s, err := Open(path, v)
		exclusiveOK(t, err)
		got := columns(t, s.db)
		for _, table := range slices.Sorted(maps.Keys(want)) {
			if !slices.Equal(got[table], want[table]) {
				t.Errorf("%s:\n got %q\nwant %q", table, got[table], want[table])
			}
		}
		if got, want := objects(t, s.db), objects(t, fresh.db); !slices.Equal(got, want) {
			t.Errorf("objects:\n got %q\nwant %q", got, want)
		}
		var name, email, owner string
		var insider, signsIn bool
		var due, turn int64
		exclusiveOK(t, s.db.QueryRow(`SELECT t.name,t.insider,d.client_login,x.email,x.tenant_id,x.quota_due_at,x.signin_turn FROM tenants t JOIN devices d ON d.tenant_id=t.id JOIN exclusive_accounts x ON x.tenant_id=t.id`).
			Scan(&name, &insider, &signsIn, &email, &owner, &due, &turn))
		if name != "小王" || email != "one@example.test" || owner != "u" || insider || signsIn || due != 0 || turn != 0 {
			t.Fatal("changed something", name, email, owner, insider, signsIn, due, turn)
		}
		if set, err := s.ClientLoginSettings(); err != nil || set.Mode != ClientLoginOff {
			t.Fatal(set, err)
		}
		if c, err := s.ClientUpdates(); err != nil || c.All != 0 || c.Test != 0 {
			t.Fatal(c, err)
		}
		exclusiveOK(t, s.Close())
	}
}
