package store

import (
	"bytes"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const directPurchaseRevision = "55f5a52cba675c92a3fd0851cb42c02e48af35a4"

func TestUpgradeV060(t *testing.T) {
	for _, ref := range []string{directPurchaseRevision, "v0.6.0"} {
		t.Run(ref, func(t *testing.T) {
			if runtime.GOOS == "windows" || exec.Command("git", "rev-parse", "--verify", ref+"^{commit}").Run() != nil {
				t.Skip("requires bash and git history for " + ref)
			}
			testUpgradeV060(t, ref)
		})
	}
}

func testUpgradeV060(t *testing.T, ref string) {
	direct := ref == directPurchaseRevision
	dir := t.TempDir()
	seed := exec.Command("bash", "internal/store/testdata/v060.sh", dir, ref)
	seed.Dir = "../.."
	if out, err := seed.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	path := filepath.Join(dir, "accts.db")
	usagePath := filepath.Join(dir, "usage.db")
	backup := t.TempDir()
	for _, name := range []string{"accts.db", "usage.db"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		exclusiveOK(t, err)
		exclusiveOK(t, os.WriteFile(filepath.Join(backup, name), data, 0600))
	}
	v, _ := vault.New(make([]byte, 32))
	purchases := func(db *sql.DB) string {
		t.Helper()
		var rows string
		exclusiveOK(t, db.QueryRow(`SELECT json_group_array(json_array(b.topup_no,b.product_id,b.parent_id,b.name,b.price,b.status,b.order_id,b.reason,
			u.tenant_id,u.provider,u.amount,u.status,u.provider_no,u.created_at,u.paid_at,u.checked_at,u.next_check_at,u.checks,u.problem,u.idem)
			ORDER BY b.topup_no) FROM topup_purchases b JOIN topups u ON u.no=b.topup_no`).Scan(&rows))
		return rows
	}
	wantPurchases := "[]"
	if direct {
		original, err := sql.Open("sqlite", filepath.Join(backup, "accts.db"))
		exclusiveOK(t, err)
		wantPurchases = purchases(original)
		for _, tc := range []struct{ ddl, field string }{
			{"ALTER TABLE topup_purchases DROP COLUMN reason", "topup_purchases.reason"},
			{"CREATE TABLE exclusive_logins(id TEXT PRIMARY KEY)", "exclusive_logins.id"},
			{"ALTER TABLE grants ADD COLUMN rental INTEGER", "grants.rental"},
		} {
			t.Run(tc.field, func(t *testing.T) {
				broken := filepath.Join(t.TempDir(), "broken.db")
				_, err := original.Exec("VACUUM INTO ?", broken)
				exclusiveOK(t, err)
				rejectLayout(t, broken, tc.ddl, tc.field)
			})
		}
		exclusiveOK(t, original.Close())
	}
	bad, _ := vault.New(bytes.Repeat([]byte{1}, 32))
	if s, err := Open(path, bad); !errors.Is(err, vault.ErrMasterKeyMismatch) {
		if s != nil {
			s.Close()
		}
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	exclusiveOK(t, err)
	defer db.Close()
	var installation, profile, audits string
	read := func(db *sql.DB) (string, string, string) {
		t.Helper()
		var id, p, a string
		exclusiveOK(t, db.QueryRow("SELECT value FROM meta WHERE key='installation_id'").Scan(&id))
		exclusiveOK(t, db.QueryRow("SELECT hex(enc_profile) FROM exclusive_accounts").Scan(&p))
		exclusiveOK(t, db.QueryRow("SELECT group_concat(id ORDER BY id) FROM audit_logs WHERE actor<>'upgrade-0.7.0'").Scan(&a))
		return id, p, a
	}
	installation, profile, audits = read(db)
	check := func(db *sql.DB, query string, want int) {
		t.Helper()
		var got int
		if err := db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: got %d want %d (%v)", query, got, want, err)
		}
	}
	if direct {
		if purchases(db) != wantPurchases {
			t.Fatal("failed upgrade changed direct purchases")
		}
	} else {
		check(db, "SELECT count(*) FROM sqlite_schema WHERE name='topup_purchases'", 0)
	}
	check(db, "PRAGMA user_version", 0)
	check(db, "SELECT count(*) FROM grants WHERE kind='lease' AND status='active'", 1)
	check(db, "SELECT count(*) FROM grants WHERE kind='lease' AND status='returning'", 1)
	exclusiveOK(t, db.Close())
	for pass := range 2 {
		s, err := Open(path, v)
		exclusiveOK(t, err)
		defer s.Close()
		id, p, a := read(s.db)
		if installation != id || profile != p || audits != a {
			t.Fatal("installation, profile or audit history changed")
		}
		user, _, _, _, _, err := s.LookupTenantByCredentials("fixture", "correct horse fixture")
		exclusiveOK(t, err)
		(&shopFixture{poolFixture: &poolFixture{t: t, st: s}}).wallet(user, 3300, 0)
		check(s.db, "PRAGMA foreign_keys", 1)
		check(s.db, "PRAGMA user_version", schemaVersion)
		check(s.db, "SELECT count(*) FROM pragma_table_info('tenants') WHERE name IN ('key_hash','expires_at','exclusive_current_id')", 0)
		check(s.db, "SELECT count(*) FROM pragma_foreign_key_check", 0)
		check(s.db, "SELECT count(*) FROM topups WHERE status='paid' AND provider_no='fixture' AND amount=5000", 1)
		if purchases(s.db) != wantPurchases {
			t.Fatal("direct purchase or payment changed")
		}
		if direct {
			check(s.db, "SELECT count(*) FROM wallet_entries", 6)
			check(s.db, "SELECT count(*) FROM topup_purchases", 3)
			check(s.db, "SELECT count(*) FROM topup_purchases p JOIN shop_orders o ON p.order_id=o.id WHERE p.status='placed' AND o.cash=1000", 1)
			check(s.db, "SELECT count(*) FROM topup_purchases WHERE status='failed' AND reason<>''", 1)
			check(s.db, "SELECT count(*) FROM topup_purchases WHERE status='waiting'", 1)
		} else {
			check(s.db, "SELECT count(*) FROM wallet_entries", 2)
		}
		check(s.db, "SELECT count(*) FROM shop_orders o JOIN exclusive_accounts x ON x.id=o.card_id AND x.tenant_id=o.tenant_id WHERE o.cash=1700 AND o.status='active' AND x.verified_at=x.authorized_at AND x.verified_at>0", 1)
		check(s.db, "SELECT count(*) FROM grants WHERE kind='share' AND status='active' AND rental=0", 1)
		check(s.db, "SELECT count(*) FROM grants WHERE kind='lease' AND status='revoked' AND closed_at>0", 2)
		check(s.db, "SELECT count(*) FROM audit_logs WHERE actor='upgrade-0.7.0' AND target_type='grant'", 2)
		// Only the desktop client goes on.
		check(s.db, "SELECT count(*) FROM devices WHERE status='active'", 1)
		check(s.db, "SELECT count(*) FROM grants g JOIN devices d ON d.id=g.device_id WHERE g.status='active' AND d.token_hash<>''", 1)
		check(s.db, "SELECT count(*) FROM accounts WHERE mode='shared'", 1)
		check(s.db, "SELECT count(*) FROM grants WHERE kind='share' AND status='revoked' AND closed_at>0", 2)
		check(s.db, "SELECT count(*) FROM audit_logs WHERE action='停用命令行设备' AND target_id IN (SELECT id FROM devices WHERE status='revoked')", 4)
		snap, err := s.BuildSnapshot("platform", "", nil)
		exclusiveOK(t, err)
		lost := 0
		for _, a := range snap.Accounts {
			if a.Mode == ModeLeaseLost {
				lost++
			}
		}
		if lost != 2 {
			t.Fatalf("accounts requiring login: %d", lost)
		}
		ledger, err := usagestore.Open(usagePath, s.InstallationID(), v.UsageDedupKeyCheck, usagestore.Config{})
		exclusiveOK(t, err)
		if ledger.KeyVersion() != 1 {
			t.Error("usage key changed")
		}
		exclusiveOK(t, ledger.Close())
		usage, err := sql.Open("sqlite", usagePath)
		exclusiveOK(t, err)
		check(usage, "SELECT count(*) FROM usage_hourly WHERE event_count=2 AND inp=11 AND outp=17", 1)
		exclusiveOK(t, usage.Close())
		if direct && pass == 1 {
			// Resume normal settlement only after both startup checks.
			buyer, _, _, _, _, err := s.LookupTenantByCredentials("buyer", "correct horse buyer")
			exclusiveOK(t, err)
			f := &shopFixture{poolFixture: &poolFixture{t: t, st: s}}
			f.wallet(buyer, 1200, 0)
			for range 2 {
				exclusiveOK(t, s.SettlePurchases())
				f.wallet(buyer, 0, 0)
				check(s.db, "SELECT count(*) FROM topup_purchases WHERE status='placed'", 2)
				check(s.db, "SELECT count(*) FROM topup_purchases WHERE status='failed'", 1)
				check(s.db, "SELECT count(*) FROM shop_orders", 3)
				check(s.db, "SELECT count(*) FROM wallet_entries", 7)
			}
		}
		exclusiveOK(t, s.Close())
	}
	// If an old binary is accidentally run against the upgraded fixture, the
	// next startup must explain how to recover without changing the file.
	reopen := exec.Command("go", "test", "-count=1", "-run", "^TestOpenUpgradedV060$", "./internal/store")
	reopen.Dir = filepath.Join(dir, "source")
	reopen.Env = append(os.Environ(), "ACCTS_FIXTURE_DIR="+dir)
	if out, err := reopen.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	rejectLayout(t, path, "", "这个数据库被旧版服务端打开过，请恢复备份")

	// The pre-upgrade backup is the supported rollback path.
	restore := exec.Command("go", "test", "-count=1", "-run", "^TestRestoreV060$", "./internal/store")
	restore.Dir = filepath.Join(dir, "source")
	restore.Env = append(os.Environ(), "ACCTS_FIXTURE_DIR="+backup)
	if out, err := restore.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	restored, err := sql.Open("sqlite", filepath.Join(backup, "accts.db"))
	exclusiveOK(t, err)
	defer restored.Close()
	check(restored, "PRAGMA user_version", 0)
	id, p, a := read(restored)
	if installation != id || profile != p || audits != a {
		t.Fatal("installation, profile or audit history changed on restore")
	}
	if direct {
		if purchases(restored) != wantPurchases {
			t.Fatal("direct purchase changed on restore")
		}
	} else {
		check(restored, "SELECT count(*) FROM sqlite_schema WHERE name='topup_purchases'", 0)
	}
}

func TestRejectUnsupportedDatabaseWithoutChanges(t *testing.T) {
	for _, ddl := range []string{"CREATE TABLE tenants(id TEXT PRIMARY KEY); INSERT INTO tenants VALUES('keep')", "PRAGMA user_version=999", "PRAGMA user_version=700; CREATE TABLE tenants(id TEXT PRIMARY KEY)"} {
		path := filepath.Join(t.TempDir(), "unsupported.db")
		rejectLayout(t, path, ddl, "0.6.0")
	}
}

func rejectLayout(t *testing.T, path, ddl, field string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	exclusiveOK(t, err)
	_, err = db.Exec(ddl)
	exclusiveOK(t, err)
	exclusiveOK(t, db.Close())
	before, err := os.ReadFile(path)
	exclusiveOK(t, err)
	v, _ := vault.New(make([]byte, 32))
	s, err := Open(path, v)
	if s != nil {
		s.Close()
	}
	if !errors.Is(err, ErrUnsupportedSchema) || !strings.Contains(err.Error(), field) {
		t.Fatalf("%s: %v", ddl, err)
	}
	after, err := os.ReadFile(path)
	exclusiveOK(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("refused database was modified")
	}
}

// Made with the code of the tag v0.6.0, and with that of 55f5a52 on the main
// branch, which is what ran last before 0.7.0.
var (
	//go:embed testdata/schema-0.6.0.sql
	schema060 string
	//go:embed testdata/schema-55f5a52.sql
	schema060Purchases string
)

// schemaColumns lists what each table of a database has. The order may differ.
func schemaColumns(t *testing.T, db *sql.DB) map[string][]string {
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
		`INSERT INTO meta(key,value) VALUES('installation_id','0123456789abcdef0123456789abcdef')`,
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
	want := schemaColumns(t, fresh.db)
	if want["exclusive_signins"] == nil || want["client_devices"] == nil || want["client_refused"] == nil {
		t.Fatal("the test does not see the new tables")
	}
	for range 2 { // the second start finds nothing to do
		s, err := Open(path, v)
		exclusiveOK(t, err)
		got := schemaColumns(t, s.db)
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
