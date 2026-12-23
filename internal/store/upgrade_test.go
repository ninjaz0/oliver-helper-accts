package store

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestUpgradeV060(t *testing.T) {
	if runtime.GOOS == "windows" || exec.Command("git", "rev-parse", "--verify", "refs/tags/v0.6.0^{commit}").Run() != nil {
		t.Skip("requires bash and the v0.6.0 tag")
	}
	dir := t.TempDir()
	seed := exec.Command("bash", "internal/store/testdata/v060.sh", dir)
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
	check(db, "PRAGMA user_version", 0)
	check(db, "SELECT count(*) FROM grants WHERE kind='lease' AND status='active'", 1)
	check(db, "SELECT count(*) FROM grants WHERE kind='lease' AND status='returning'", 1)
	exclusiveOK(t, db.Close())
	for range 2 {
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
		check(s.db, "SELECT count(*) FROM wallet_entries", 2)
		check(s.db, "SELECT count(*) FROM shop_orders o JOIN exclusive_accounts x ON x.id=o.card_id AND x.tenant_id=o.tenant_id WHERE o.cash=1700 AND o.status='active' AND x.verified_at=x.authorized_at AND x.verified_at>0", 1)
		check(s.db, "SELECT count(*) FROM grants WHERE kind='share' AND status='active' AND rental=0", 1)
		check(s.db, "SELECT count(*) FROM grants WHERE kind='lease' AND status='revoked' AND closed_at>0", 2)
		check(s.db, "SELECT count(*) FROM audit_logs WHERE actor='upgrade-0.7.0'", 2)
		snap, err := s.BuildSnapshot("platform", "", "", nil)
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
		exclusiveOK(t, s.Close())
	}
	// Old binaries must see only the pre-upgrade backup.
	restore := exec.Command("go", "test", "-count=1", "-run", "^TestRestoreV060$", "./internal/store")
	restore.Dir = filepath.Join(dir, "source")
	restore.Env = append(os.Environ(), "ACCTS_FIXTURE_DIR="+backup)
	if out, err := restore.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestRejectUnsupportedDatabaseWithoutChanges(t *testing.T) {
	for _, ddl := range []string{"CREATE TABLE tenants(id TEXT PRIMARY KEY); INSERT INTO tenants VALUES('keep')", "PRAGMA user_version=999", "PRAGMA user_version=700; CREATE TABLE tenants(id TEXT PRIMARY KEY)"} {
		path := filepath.Join(t.TempDir(), "unsupported.db")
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
		if err == nil || !strings.Contains(err.Error(), "0.6.0") {
			t.Fatalf("%s: %v", ddl, err)
		}
		after, err := os.ReadFile(path)
		exclusiveOK(t, err)
		if !bytes.Equal(before, after) {
			t.Fatal("refused database was modified")
		}
	}
}
