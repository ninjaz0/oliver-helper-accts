package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func legacyRenewalDB(t *testing.T, schema, seed string) (string, *vault.Vault) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy.db")
	v, err := vault.New(make([]byte, 32))
	exclusiveOK(t, err)
	db, err := sql.Open("sqlite", path)
	exclusiveOK(t, err)
	defer db.Close()
	_, err = db.Exec(schema + `
INSERT INTO meta(key,value) VALUES('installation_id','0123456789abcdef0123456789abcdef');
INSERT INTO tenants(id,name,username,key_hash,user_kind,created_at) VALUES('u','alice','alice','h','exclusive',100);
INSERT INTO shop_products(id,name,price,effect,plan,days,created_at,updated_at) VALUES('p','renew',900,'exclusive_renew','plus',28,100,100);
INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,paid_at,ends_at,closed_at,idem)
 VALUES('o','u','p','base','exclusive','plus',28,1000,900,0,'ended',110,200,200,'base');
` + seed)
	exclusiveOK(t, err)
	return path, v
}

func TestUpgradeDoesNotReviveRefundedPurchases(t *testing.T) {
	path, v := legacyRenewalDB(t, schema060Purchases, `
INSERT INTO topups(no,tenant_id,provider,amount,status,created_at,paid_at,next_check_at,idem)
 VALUES('t','u','zpay',900,'refunding',150,160,0,'t');
INSERT INTO topup_purchases(topup_no,product_id,parent_id,name,price) VALUES('t','p','o','renew',900);
INSERT INTO wallet_entries(tenant_id,kind,cash,bonus,cash_after,bonus_after,ref,actor,at)
 VALUES('u','topup',900,0,900,0,'t','system',160),('u','topup_refund',-900,0,0,0,'t','platform',170);`)
	s, err := Open(path, v)
	exclusiveOK(t, err)
	defer s.Close()
	f := &shopFixture{poolFixture: &poolFixture{t: t, st: s}}
	exclusiveOK(t, s.FinishTopupRefund("t", false, "refused", "platform"))
	exclusiveOK(t, s.SettlePurchases())
	if got := f.purchase(Topup{No: "t"}); got.Status != PurchaseFailed || got.Reason == "" {
		t.Fatalf("purchase revived: %+v", got)
	}
	f.wallet("u", 900, 0)
}
