package store

import (
	"database/sql"
	"path/filepath"
	"strings"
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

func TestUpgradeRetiresUnusableRenewalsAtomically(t *testing.T) {
	for name, schema := range map[string]string{"0.6.0": schema060, "55f5a52": schema060Purchases} {
		t.Run(name, func(t *testing.T) {
			path, v := legacyRenewalDB(t, schema, `
INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,paid_at,parent_id,idem)
 VALUES('bad','u','p','renew','exclusive_renew','pro',28,1000,700,200,'queued',130,'o','bad'),
 ('ok','u','p','renew','exclusive_renew','plus',28,1000,900,0,'queued',150,'o','ok'),
 ('orphan','u','p','renew','exclusive_renew','plus',28,1000,800,100,'queued',160,'missing','orphan');
INSERT INTO wallets(tenant_id,cash,bonus) VALUES('u',0,0);
INSERT INTO wallet_entries(tenant_id,kind,cash,bonus,cash_after,bonus_after,ref,actor,at)
 VALUES('u','adjust',2400,300,2400,300,'fund','platform',120),
 ('u','order',-700,-200,1700,100,'bad','system',130),
 ('u','order',-900,0,800,100,'ok','system',150),
 ('u','order',-800,-100,0,0,'orphan','system',160);
UPDATE shop_products SET days=30,listed=1;
CREATE TRIGGER stop_upgrade BEFORE UPDATE OF listed ON shop_products
 BEGIN SELECT RAISE(ABORT,'stop upgrade'); END;`)
			if s, err := Open(path, v); err == nil {
				s.Close()
				t.Fatal("upgrade succeeded despite injected fault")
			} else if !strings.Contains(err.Error(), "stop upgrade") {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", path)
			exclusiveOK(t, err)
			defer db.Close()
			var intact bool
			exclusiveOK(t, db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version)=0
 AND NOT EXISTS(SELECT 1 FROM pragma_table_info('shop_orders') WHERE name='last_card_id')
 AND (SELECT count(*) FROM shop_orders WHERE status='queued')=3
 AND (SELECT count(*) FROM wallet_entries)=4
 AND (SELECT cash=0 AND bonus=0 FROM wallets WHERE tenant_id='u')`).Scan(&intact))
			if !intact {
				t.Fatal("upgrade left partial writes")
			}
			_, err = db.Exec("DROP TRIGGER stop_upgrade")
			exclusiveOK(t, err)
			exclusiveOK(t, db.Close())
			for range 2 {
				s, err := Open(path, v)
				exclusiveOK(t, err)
				f := &shopFixture{poolFixture: &poolFixture{t: t, st: s}}
				if f.order("ok").Status != OrderQueued || f.order("bad").Status != OrderCancelled || f.order("orphan").Status != OrderCancelled {
					s.Close()
					t.Fatal("upgrade kept a renewal without a matching parent")
				}
				f.wallet("u", 1500, 300)
				exclusiveOK(t, s.Close())
			}
		})
	}
}

func TestUpgradeReconcilesPrematureRenewalRebates(t *testing.T) {
	path, v := legacyRenewalDB(t, schema060, `
INSERT INTO tenants(id,name,username,key_hash,created_at) VALUES('host','host','host','hh',100);
UPDATE tenants SET invited_by='host' WHERE id='u';
INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,paid_at,parent_id,idem)
 VALUES('first','u','p','renew','exclusive_renew','plus',28,1000,900,0,'queued',130,'o','first'),
 ('extra','u','p','renew','exclusive_renew','plus',28,1000,900,0,'queued',150,'o','extra');
INSERT INTO rebates(order_id,tenant_id,amount,due_at,status)
 VALUES('first','host',90,160,'pending'),('extra','host',90,170,'paid');
INSERT INTO wallets(tenant_id,cash,bonus) VALUES('host',0,90),('u',0,0);
INSERT INTO wallet_entries(tenant_id,kind,cash,bonus,cash_after,bonus_after,ref,actor,at)
 VALUES('u','adjust',1800,0,1800,0,'fund','platform',120),
 ('u','order',-900,0,900,0,'first','system',130),
 ('u','order',-900,0,0,0,'extra','system',150),
 ('host','rebate',0,90,0,90,'extra','system',170);`)
	s, err := Open(path, v)
	exclusiveOK(t, err)
	defer s.Close()
	f := &shopFixture{poolFixture: &poolFixture{t: t, st: s}}
	exclusiveOK(t, s.ShopPass())
	f.wallet("u", 900, 0)
	f.wallet("host", 0, 0)
	first := f.order("first")
	tx, err := s.db.Begin()
	exclusiveOK(t, err)
	defer tx.Rollback()
	exclusiveOK(t, s.completePurchaseTx(tx, first, 1000))
	exclusiveOK(t, tx.Commit())
	var due int64
	exclusiveOK(t, s.db.QueryRow("SELECT due_at FROM rebates WHERE order_id='first' AND status='pending'").Scan(&due))
	if due != 1000+7*86400 {
		t.Fatal(due)
	}
	exclusiveOK(t, s.ShopPass())
	exclusiveOK(t, s.ShopPass())
	f.wallet("host", 0, 90)
}
