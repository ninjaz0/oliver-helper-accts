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

// The inviter has spent the rebate of a payment that goes back. What the
// balance does not cover is owed, and later rebates settle it.
func TestUpgradeRemembersASpentRebate(t *testing.T) {
	path, v := legacyRenewalDB(t, schema060, `
INSERT INTO tenants(id,name,username,key_hash,created_at) VALUES('host','host','host','hh',100);
UPDATE tenants SET invited_by='host' WHERE id='u';
INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,paid_at,parent_id,idem)
 VALUES('extra','u','p','renew','exclusive_renew','plus',28,1000,900,0,'queued',150,'missing','extra');
INSERT INTO rebates(order_id,tenant_id,amount,due_at,status) VALUES('extra','host',90,170,'paid');
INSERT INTO wallets(tenant_id,cash,bonus) VALUES('host',0,30),('u',0,0);
INSERT INTO wallet_entries(tenant_id,kind,cash,bonus,cash_after,bonus_after,ref,actor,at)
 VALUES('u','adjust',900,0,900,0,'fund','platform',120),('u','order',-900,0,0,0,'extra','system',150),
 ('host','rebate',0,90,0,90,'extra','system',170),('host','order',0,-60,0,30,'spent','system',180);`)
	for range 2 {
		s, err := Open(path, v)
		exclusiveOK(t, err)
		f := &shopFixture{poolFixture: &poolFixture{t: t, st: s}}
		f.wallet("u", 900, 0)
		f.wallet("host", 0, 0)
		if w, err := s.Wallet("host"); err != nil || w.Owed != 60 {
			t.Fatal(w.Owed, err)
		}
		exclusiveOK(t, s.Close())
	}
}

// Nothing in a shop without damage changes, down to the last column: renewals
// of the old kind, rebates in every state, open and settled payments.
func TestUpgradeLeavesASoundShopAlone(t *testing.T) {
	path, v := legacyRenewalDB(t, schema060Purchases, `
INSERT INTO tenants(id,name,username,key_hash,created_at) VALUES('host','host','host','hh',100);
UPDATE tenants SET invited_by='host' WHERE id='u';
INSERT INTO shop_products(id,name,price,effect,plan,days,listed,created_at,updated_at) VALUES('n','new',1000,'exclusive','plus',28,1,100,100),('m','help',50,'manual','',0,1,100,100);
INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,refunded_cash,status,parent_id,card_id,paid_at,started_at,ends_at,paused_at,closed_at,idem) VALUES
 ('a','u','n','new','exclusive','plus',28,1000,1000,0,0,'active','','exc_a',300,300,9999999999,0,0,'a'),
 ('ra','u','p','renew','exclusive_renew','plus',28,1000,900,0,0,'ended','a','exc_a',310,5000,9999999999,0,310,'ra'),
 ('b','u','n','new','exclusive','plus',30,1000,900,100,0,'aftersale','','exc_b',320,320,9999999999,400,0,'b'),
 ('q','u','n','new','exclusive','plus',28,1000,1000,0,0,'queued','','',330,0,0,0,0,'q'),
 ('c','u','n','new','exclusive','plus',28,1000,1000,0,1000,'cancelled','','',340,0,0,0,350,'c'),
 ('h','u','m','help','manual','',0,1000,50,0,0,'queued','','',360,0,0,0,0,'h');
INSERT INTO shop_order_events(order_id,status,actor,note,at) VALUES('a','active','system','x',300),('ra','ended','system','y',310);
INSERT INTO rebates(order_id,tenant_id,amount,due_at,status) VALUES('a','host',100,900,'paid'),('ra','host',90,9999999999,'pending'),('b','host',90,9999999999,'pending');
INSERT INTO topups(no,tenant_id,provider,amount,status,provider_no,created_at,paid_at,next_check_at,idem) VALUES
 ('open','u','zpay',900,'pending','',400,0,460,'open'),('late','u','zpay',900,'expired','',400,0,460,'late'),
 ('paid','u','zpay',900,'paid','z1',400,410,0,'paid'),('done','u','zpay',900,'paid','z2',290,295,0,'done'),('back','u','zpay',500,'refunded','z3',290,295,0,'back');
INSERT INTO topup_purchases(topup_no,product_id,parent_id,name,price,status,order_id,reason) VALUES
 ('open','p','a','renew',900,'waiting','',''),('late','p','a','renew',900,'waiting','',''),('paid','p','a','renew',900,'waiting','',''),
 ('done','p','a','renew',900,'placed','ra',''),('back','n','','new',1000,'failed','','sold out');
INSERT INTO wallets(tenant_id,cash,bonus,owed) VALUES('u',900,0,0),('host',0,100,7);
INSERT INTO wallet_entries(tenant_id,kind,cash,bonus,cash_after,bonus_after,ref,actor,at) VALUES
 ('u','topup',900,0,900,0,'paid','system',410),('host','rebate',0,100,0,100,'a','system',900);
INSERT INTO shop_settings(key,value) VALUES('rebate_bp',1200);
INSERT INTO price_groups(id,name,created_at) VALUES('g','old',100);
INSERT INTO group_prices(group_id,product_id,price) VALUES('g','p',800);`)
	tables := []string{"shop_products", "shop_orders", "shop_order_events", "rebates", "topups", "topup_purchases", "wallets", "wallet_entries", "shop_settings", "price_groups", "group_prices", "invite_codes"}
	columns := map[string]string{}
	read := func(db *sql.DB) string {
		t.Helper()
		var all strings.Builder
		for _, table := range tables {
			if columns[table] == "" {
				var list string
				exclusiveOK(t, db.QueryRow(`SELECT group_concat(name) FROM pragma_table_info(?)`, table).Scan(&list))
				columns[table] = list
			}
			var rows sql.NullString
			exclusiveOK(t, db.QueryRow(`SELECT group_concat(r,char(10)) FROM (SELECT json_array(`+columns[table]+`) r FROM `+table+` ORDER BY rowid)`).Scan(&rows))
			all.WriteString(table + "\n" + rows.String + "\n")
		}
		return all.String()
	}
	db, err := sql.Open("sqlite", path)
	exclusiveOK(t, err)
	want := read(db)
	exclusiveOK(t, db.Close())
	for range 2 {
		s, err := Open(path, v)
		exclusiveOK(t, err)
		if got := read(s.db); got != want {
			t.Fatalf("before\n%s\nafter\n%s", want, got)
		}
		exclusiveOK(t, s.Close())
	}
}
