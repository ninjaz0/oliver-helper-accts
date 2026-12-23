// Compiled against both 0.6.0 server revisions by TestUpgradeV060.
package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/usagestore"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestSeedV060(t *testing.T) {
	dir := os.Getenv("ACCTS_FIXTURE_DIR")
	if dir == "" {
		t.Fatal("missing fixture directory")
	}
	v, _ := vault.New(make([]byte, 32))
	s, err := Open(filepath.Join(dir, "accts.db"), v)
	exclusiveOK(t, err)
	defer s.Close()
	f := &shopFixture{poolFixture: &poolFixture{t: t, st: s, now: time.Now()}}
	user := f.user("fixture", "")
	payment, err := s.CreateTopup(user, "zpay", 5000, "test")
	exclusiveOK(t, err)
	_, err = s.CreditTopup(Payment{No: payment.No, Provider: "zpay", ProviderNo: "fixture", Amount: 5000})
	exclusiveOK(t, err)
	f.readyCard("stock", "plus")
	order := f.buy(user, f.plus(1700), "")
	if order.Status != OrderActive {
		t.Fatal(order.Status)
	}
	f.wallet(user, 3300, 0)
	makeLease(t, s)
	g, _, _ := makeLease(t, s)
	_, _, err = s.ReleaseGrant(g.ID, "", false, "platform")
	exclusiveOK(t, err)
	// Two computers with the command line client, and a desktop client that
	// shares an account with one of them.
	_, err = s.CreateTenant(TenantInput{Name: "desktop", Username: "desktop", Password: "password-123456", MaxDevices: 5, MaxSharedGrants: 5}, "platform")
	exclusiveOK(t, err)
	desktop, _, _, err := s.LoginDevice("desktop", "password-123456", "desktop", "darwin", "arm64", "h", AppInfo{})
	exclusiveOK(t, err)
	shared := f.account("shared", GrantShare)
	for dev, account := range map[string]string{
		desktop.ID: shared, f.device(f.tenant("shared")): shared, f.device(f.tenant("alone")): f.account("alone", GrantShare),
	} {
		_, _, err = s.CreateShareGrant(account, dev, "", 60, "platform")
		exclusiveOK(t, err)
	}
	path := filepath.Join(dir, "usage.db")
	ledger, err := usagestore.Open(path, s.InstallationID(), v.UsageDedupKeyCheck, usagestore.Config{})
	exclusiveOK(t, err)
	exclusiveOK(t, ledger.Close())
	db, err := sql.Open("sqlite", path)
	exclusiveOK(t, err)
	defer db.Close()
	_, err = db.Exec("INSERT INTO usage_hourly(tenant_id,hour_utc,account_id,device_id,model,quality,event_count,inp,outp) VALUES(?,1,'fixture','fixture','test',1,2,11,17)", user)
	exclusiveOK(t, err)
}

func TestRestoreV060(t *testing.T) {
	dir := os.Getenv("ACCTS_FIXTURE_DIR")
	if dir == "" {
		t.Fatal("missing fixture directory")
	}
	v, _ := vault.New(make([]byte, 32))
	s, err := Open(filepath.Join(dir, "accts.db"), v)
	exclusiveOK(t, err)
	defer s.Close()
	u, _, _, _, _, err := s.LookupTenantByCredentials("fixture", "correct horse fixture")
	exclusiveOK(t, err)
	(&shopFixture{poolFixture: &poolFixture{t: t, st: s}}).wallet(u, 3300, 0)
	var open int
	exclusiveOK(t, s.db.QueryRow("SELECT count(*) FROM grants WHERE kind='lease' AND status IN ('active','returning')").Scan(&open))
	if open != 2 {
		t.Fatal("incorrect restore", open)
	}
	ledger, err := usagestore.Open(filepath.Join(dir, "usage.db"), s.InstallationID(), v.UsageDedupKeyCheck, usagestore.Config{})
	exclusiveOK(t, err)
	if ledger.KeyVersion() != 1 {
		t.Fatal("usage key changed")
	}
	exclusiveOK(t, ledger.Close())
}

// Exercise what the 0.6.0 initializer actually does to a disposable upgraded copy.
func TestOpenUpgradedV060(t *testing.T) {
	dir := os.Getenv("ACCTS_FIXTURE_DIR")
	if dir == "" {
		t.Fatal("missing fixture directory")
	}
	v, _ := vault.New(make([]byte, 32))
	s, err := Open(filepath.Join(dir, "accts.db"), v)
	exclusiveOK(t, err)
	exclusiveOK(t, s.Close())
}
