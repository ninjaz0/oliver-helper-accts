package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func (f *shopFixture) discontinue(p Product) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.DeleteProduct(p.ID, p.Version, "platform"))
}

// kept reports whether the row of a product is still in the database.
func (f *shopFixture) kept(p Product) (yes bool) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_products WHERE id=?)`, p.ID).Scan(&yes))
	return yes
}

// gone makes sure that nobody is offered a product and nobody can buy it.
func (f *shopFixture) gone(user string, p Product, parent string) {
	f.t.Helper()
	every, err := f.st.Products(true)
	exclusiveOK(f.t, err)
	mine, err := f.st.ProductsFor(user)
	exclusiveOK(f.t, err)
	client, err := f.st.ClientShop(user)
	exclusiveOK(f.t, err)
	for _, x := range slices.Concat(every, mine, client.Products) {
		if x.ID == p.ID {
			f.t.Fatal("still offered")
		}
	}
	if _, err = f.st.PlaceOrder(user, OrderRequest{ProductID: p.ID, ParentID: parent, Price: p.Price, Idem: newIdem()}); !errors.Is(err, ErrNotFound) {
		f.t.Fatal("bought from the balance:", err)
	}
	if _, err = f.payFor(user, p, parent, p.Price); !errors.Is(err, ErrNotFound) && DenialCode(err) != "balance_enough" {
		f.t.Fatal("a payment for it:", err)
	}
}

// rows reads the whole database except some tables, one line per row.
func (f *shopFixture) rows(skip ...string) (out []string) {
	f.t.Helper()
	for table, cols := range schemaColumns(f.t, f.st.db) {
		if slices.Contains(skip, table) {
			continue
		}
		var parts []string
		for _, c := range cols {
			name, _, _ := strings.Cut(c, " ")
			parts = append(parts, `quote("`+name+`")`)
		}
		rows, err := f.st.db.Query(fmt.Sprintf(`SELECT %s FROM "%s"`, strings.Join(parts, `||','||`), table))
		exclusiveOK(f.t, err)
		for rows.Next() {
			var row string
			exclusiveOK(f.t, rows.Scan(&row))
			out = append(out, table+": "+row)
		}
		exclusiveOK(f.t, errors.Join(rows.Err(), rows.Close()))
	}
	slices.Sort(out)
	return out
}

func TestDeletedProductThatNobodyBought(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	p, other := f.product(Product{Effect: EffectManual, Price: 100}), f.plus(1000)
	group := f.group("老用户", map[string]int64{p.ID: 50, other.ID: 900}, u)
	list, err := f.st.PriceGroups()
	exclusiveOK(t, err)
	opened := list[0] // in a dialog, from before

	p.Name = "改过"
	_, err = f.st.SaveProduct(p, false, "platform")
	exclusiveOK(t, err)
	before := f.rows()
	wantCode(t, f.st.DeleteProduct(p.ID, p.Version, "platform"), "product_changed")
	if !slices.Equal(before, f.rows()) {
		t.Fatal("a refused deletion changed something")
	}
	p.Version++
	before = f.rows("shop_products", "group_prices", "audit_logs")
	f.discontinue(p)
	if !slices.Equal(before, f.rows("shop_products", "group_prices", "audit_logs")) {
		t.Fatal("the deletion changed something else")
	}
	if f.kept(p) {
		t.Fatal("the row is still there")
	}
	f.gone(u, p, "")
	if list, err = f.st.PriceGroups(); err != nil || len(list) != 1 || list[0].Members != 1 || len(list[0].Prices) != 1 || list[0].Prices[other.ID] != 900 {
		t.Fatal(list, err)
	}
	if price, special := f.price(u, other.ID); price != 900 || !special {
		t.Fatal(price, special)
	}
	var detail string
	exclusiveOK(t, f.st.db.QueryRow(`SELECT detail FROM audit_logs WHERE action='shop.product_delete' AND target_id=?`, p.ID).Scan(&detail))
	if detail != "改过 · 100 分" {
		t.Fatal(detail)
	}

	// Pages from before, and a second click.
	before = f.rows()
	wantCode(t, f.st.DeleteProduct(p.ID, p.Version, "platform"), "product_deleted")
	wantCode(t, f.st.DeleteProduct(p.ID, p.Version+1, "platform"), "product_deleted")
	wantCode(t, f.st.DeleteProduct("prd_none", 1, "platform"), "product_deleted")
	_, err = f.st.SaveProduct(p, true, "platform")
	wantCode(t, err, "product_deleted")
	if _, err = f.st.SavePriceGroup(opened, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if !slices.Equal(before, f.rows()) {
		t.Fatal("an old page changed something")
	}
	delete(opened.Prices, p.ID)
	if id, err := f.st.SavePriceGroup(opened, "platform"); err != nil || id != group {
		t.Fatal(id, err)
	}
}

// Every kind of order goes on as if nothing had happened.
func TestDeletedProductKeepsItsOrders(t *testing.T) {
	f := newShop(t)
	inviter := f.user("inviter", "")
	f.fund(inviter, 1000, 0)
	manual := f.product(Product{Effect: EffectManual, Price: 1000, RebateBP: 1000})
	exclusiveOK(t, f.st.CompleteOrder(f.buy(inviter, manual, "").ID, "", "platform"))
	invite, err := f.st.Invite(inviter)
	exclusiveOK(t, err)
	u := f.user("alice", invite.Code)
	d := f.device(u)
	f.fund(u, 10000, 0)
	one := f.readyCard("one", "plus").ID
	p := f.product(Product{Effect: EffectExclusive, Plan: "plus", Price: 1000, RebateBP: 1000, AllowQueue: true, MaxPerUser: 9})
	runs := f.buy(u, p, "")
	next, last := f.buy(u, p, ""), f.buy(u, p, "") // wait for stock
	renewal := f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 900, RebateBP: 1000})
	r := f.buy(u, renewal, runs.ID)
	request := OrderRequest{ProductID: p.ID, Price: p.Price, Idem: "same"}
	again, err := f.st.PlaceOrder(u, request)
	exclusiveOK(t, err)
	group := f.group("老用户", map[string]int64{p.ID: 500, renewal.ID: 400})

	before := f.rows("shop_products", "group_prices", "audit_logs")
	for _, x := range []Product{p, renewal, manual} {
		f.discontinue(x)
		wantCode(t, f.st.DeleteProduct(x.ID, x.Version, "platform"), "product_deleted")
		wantCode(t, f.st.DeleteProduct(x.ID, x.Version+1, "platform"), "product_deleted")
		x.Version++ // as it is in the database now
		_, err = f.st.SaveProduct(x, true, "platform")
		wantCode(t, err, "product_deleted")
		if _, err = f.st.SavePriceGroup(PriceGroup{ID: group, Name: "老用户", Version: 1, Prices: map[string]int64{x.ID: 1}}, "platform"); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
		if !f.kept(x) {
			t.Fatal("its orders lost it")
		}
	}
	if !slices.Equal(before, f.rows("shop_products", "group_prices", "audit_logs")) {
		t.Fatal("the deletion changed an order, a balance or something else")
	}
	f.gone(u, p, "")
	f.gone(u, renewal, runs.ID)
	if got, err := f.st.PlaceOrder(u, request); err != nil || got.ID != again.ID {
		t.Fatal("a lost answer cannot be given again", got.ID, err)
	}
	for _, o := range f.orders(u, 5) {
		if want := map[bool]string{true: renewal.Name, false: p.Name}[o.ID == r.ID]; o.Name != want {
			t.Fatalf("%+v", o)
		}
	}

	// The queue: the next card goes to the next order, and one is cancelled.
	two := f.readyCard("two", "plus").ID
	f.dispatch()
	f.is(next.ID, OrderActive, two, f.unix(0), f.unix(28*day))
	exclusiveOK(t, f.st.CancelOrder(again.ID, u, "tenant:"+u, ""))
	f.wallet(u, 6100, 0)

	// After-sales: the rest of the term on another card.
	f.now = f.now.Add(8 * day)
	f.breakCard(two)
	exclusiveOK(t, f.st.ReissueOrder(next.ID, two, "", "platform"))
	f.now = f.now.Add(day)
	three := f.readyCard("three", "plus").ID
	f.dispatch()
	if got := f.order(next.ID); got.CardID != three || got.ends != f.unix(20*day) {
		t.Fatalf("%+v", got)
	}
	if f.order(last.ID).Status != OrderQueued {
		t.Fatal("a new order overtook the replacement")
	}

	// The renewal that is paid takes its turn, for what was agreed.
	f.now = time.Unix(f.order(runs.ID).ends, 0)
	four := f.readyCard("four", "plus").ID
	f.dispatch()
	if got := f.is(r.ID, OrderActive, four, f.unix(0), f.unix(28*day)); got.Cash != 900 {
		t.Fatalf("%+v", got)
	}
	if one == f.current(d) {
		t.Fatal("still the old card")
	}
	// Rebates, and a refund by the days that are left.
	exclusiveOK(t, f.st.ShopPass())
	f.wallet(inviter, 0, 200) // for the first two, a week after they were delivered
	f.now = f.now.Add(14 * day)
	w, err := f.st.Wallet(u)
	exclusiveOK(t, err)
	refund, err := f.st.RefundOrder(r.ID, "", "platform")
	exclusiveOK(t, err)
	if refund.Cash != 450 {
		t.Fatalf("%+v", refund)
	}
	f.wallet(u, w.Cash+450, 0)
	f.checkRenewalOrders()
}

// An account is renewed with whatever renewal is for sale, not with the
// product it was bought as.
func TestRenewalsAfterADeletion(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	f.fund(u, 5000, 0)
	f.readyCard("one", "plus")
	p := f.plus(1000)
	o := f.buy(u, p, "")
	first := f.renewal(900)
	f.group("老用户", map[string]int64{p.ID: 800, first.ID: 700}, u)
	offered := func(want bool) {
		t.Helper()
		cards, err := f.st.RenewableCards(u)
		exclusiveOK(t, err)
		if (cards[o.CardID] == o.ID) != want {
			t.Fatal("offered", cards)
		}
	}
	f.discontinue(p)
	offered(true)
	if price, _ := f.price(u, first.ID); price != 700 {
		t.Fatal(price)
	}
	f.discontinue(first)
	offered(false)
	// An earlier server could put it back, see TestDeletedColumnIsAdded.
	_, err := f.st.db.Exec(`UPDATE shop_products SET listed=1 WHERE id=?`, first.ID)
	exclusiveOK(t, err)
	offered(false)
	f.gone(u, first, o.ID)
	second := f.renewal(950)
	offered(true)
	r := f.buy(u, second, o.ID)
	if r.Cash != 950 || r.ParentID != o.ID {
		t.Fatalf("%+v", r)
	}
	f.wallet(u, 3050, 0)
}

// The payment is made, its money arrives, and in between the product goes.
func TestProductIsDeletedDuringAPayment(t *testing.T) {
	set := func(f *shopFixture, paused bool) {
		v, err := f.st.ShopSettings()
		exclusiveOK(f.t, err)
		v.Paused = paused
		exclusiveOK(f.t, f.st.SaveShopSettings(v, "platform"))
	}
	for _, waits := range []bool{false, true} { // credited, but maintenance holds the order up
		t.Run(fmt.Sprintf("waits=%t", waits), func(t *testing.T) {
			f := newShop(t)
			u := f.user("alice", "")
			f.readyCard("one", "plus")
			p := f.plus(1000)
			f.fund(u, 300, 0)
			top, err := f.payFor(u, p, "", 700)
			exclusiveOK(t, err)
			if waits {
				set(f, true)
				f.arrive(top)
			}
			f.discontinue(p)
			if !f.kept(p) {
				t.Fatal("the payment lost its product")
			}
			if waits {
				set(f, false)
				exclusiveOK(t, f.st.SettlePurchases())
			} else {
				f.arrive(top)
			}
			got := f.purchase(top)
			if got.Status != PurchaseFailed || got.Reason != "商品不存在或已下架" || got.Name != p.Name {
				t.Fatalf("%+v", got)
			}
			// The provider repeats itself, and so does the server.
			if ok, err := f.st.CreditTopup(Payment{No: top.No, Provider: "zpay", ProviderNo: "Z" + top.No, Amount: top.Amount}); err != nil || ok {
				t.Fatal("credited twice", err)
			}
			exclusiveOK(t, f.st.SettlePurchases())
			f.orders(u, 0)
			f.wallet(u, 1000, 0)
			// The money is good for anything else.
			f.buy(u, f.plus(1000), "")
			f.wallet(u, 0, 0)
		})
	}
}

func TestDeletionRaces(t *testing.T) {
	for _, kind := range []string{"balance", "payment", "renewal", "edit"} {
		t.Run(kind, func(t *testing.T) {
			repeatShopRace(t, func(t *testing.T) {
				f := newShop(t)
				var u string
				var p Product
				var act func() error
				orders := 0
				switch kind {
				case "balance", "edit":
					u, p = f.user("alice", ""), f.plus(1000)
					f.fund(u, 1000, 0)
					act = func() error {
						_, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: p.Price, Idem: "race"})
						return err
					}
					if kind == "edit" {
						act = func() error { _, err := f.st.SaveProduct(p, false, "platform"); return err }
					}
				case "payment", "renewal":
					var top Topup
					var err error
					if kind == "payment" {
						u, p = f.user("alice", ""), f.plus(1000)
						top, err = f.payFor(u, p, "", 1000)
						exclusiveOK(t, err)
					} else {
						u, p, _, top = f.payRenewal()
						orders = 1
					}
					act = func() error {
						_, err := f.st.CreditTopup(Payment{No: top.No, Provider: "zpay", ProviderNo: "Z" + top.No, Amount: top.Amount})
						return err
					}
				}
				calls := []func() error{act}
				for range 4 {
					calls = append(calls, func() error { return f.st.DeleteProduct(p.ID, p.Version, "platform") })
				}
				errs := raceShop(calls...)
				deleted := 0
				for _, err := range errs[1:] {
					if err == nil {
						deleted++
					} else if kind != "edit" || DenialCode(err) != "product_changed" {
						wantCode(t, err, "product_deleted")
					}
				}
				if kind == "edit" {
					if (errs[0] == nil) == (deleted == 1) {
						t.Fatal("both or neither", errs)
					}
					f.orders(u, 0)
					return
				}
				if deleted != 1 {
					t.Fatal("deleted", deleted)
				}
				list, _, err := f.st.Orders(u, "", 0, 9)
				exclusiveOK(t, err)
				bought := len(list) - orders
				switch {
				case kind == "balance" && bought == 0:
					if !errors.Is(errs[0], ErrNotFound) || f.kept(p) {
						t.Fatal(errs[0])
					}
					f.wallet(u, 1000, 0)
				case kind == "payment" && bought == 0:
					exclusiveOK(t, errs[0])
					f.wallet(u, 1000, 0)
				case bought == 1: // a renewal in any case, it is paid in time
					exclusiveOK(t, errs[0])
					f.wallet(u, 0, 0)
				default:
					t.Fatal(kind, bought, errs)
				}
				f.checkRenewalOrders()
			})
		})
	}
}

// The servers before this have no such column. They can open what this one has
// written, do not sell what is deleted, and what they write does not bring it back.
func TestDeletedColumnIsAdded(t *testing.T) {
	v, err := vault.New(make([]byte, 32))
	exclusiveOK(t, err)
	path := filepath.Join(t.TempDir(), "accts.db")
	open := func() *shopFixture {
		s, err := Open(path, v)
		exclusiveOK(t, err)
		f := &shopFixture{poolFixture: &poolFixture{t: t, st: s, now: time.Now()}}
		s.SetClock(func() time.Time { return f.now })
		return f
	}
	f := open()
	u := f.quickUser("alice")
	f.fund(u, 1000, 0)
	p, other := f.product(Product{Effect: EffectManual, Price: 1000}), f.plus(500)
	f.buy(u, p, "")
	want := schemaColumns(t, f.st.db)["shop_products"]
	_, err = f.st.db.Exec(`ALTER TABLE shop_products DROP COLUMN deleted_at`)
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.Close())

	f = open()
	if got := schemaColumns(t, f.st.db)["shop_products"]; !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if list, err := f.st.Products(false); err != nil || len(list) != 2 {
		t.Fatal(list, err)
	}
	f.discontinue(p)
	var version, sold int
	exclusiveOK(t, f.st.db.QueryRow(`PRAGMA user_version`).Scan(&version))
	exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM shop_products p WHERE p.listed=1 AND p.id=?`, p.ID).Scan(&sold)) // what an earlier server sells
	if version != schemaVersion || sold != 0 {
		t.Fatal(version, sold)
	}
	// As an earlier server does it: a new product, and the deleted one back for sale.
	for _, q := range []string{
		`INSERT INTO shop_products(id,name,description,price,effect,plan,days,rebate_bp,max_per_user,allow_queue,listed,sort,created_at,updated_at) VALUES('prd_old','旧版新建','',700,'manual','',0,-1,0,0,1,0,1,1)`,
		`UPDATE shop_products SET listed=1,version=version+1,updated_at=2 WHERE id='` + p.ID + `'`,
		`INSERT INTO price_groups(id,name,created_at) VALUES('pgr_old','旧版价格组',1)`,
		`INSERT INTO group_prices(group_id,product_id,price) VALUES('pgr_old','` + p.ID + `',900),('pgr_old','prd_old',600)`,
	} {
		_, err = f.st.db.Exec(q)
		exclusiveOK(t, err)
	}
	exclusiveOK(t, f.st.Close())
	f = open()
	defer f.st.Close()
	f.gone(u, p, "")
	groups, err := f.st.PriceGroups()
	if err != nil || len(groups) != 1 || len(groups[0].Prices) != 1 || groups[0].Prices["prd_old"] != 600 {
		t.Fatal("a price of a deleted product", groups, err)
	}
	if _, err = f.st.SavePriceGroup(groups[0], "platform"); err != nil {
		t.Fatal("the group cannot be saved", err)
	}
	list, err := f.st.Products(false)
	exclusiveOK(t, err)
	if len(list) != 2 || !slices.ContainsFunc(list, func(x Product) bool { return x.ID == other.ID }) || !slices.ContainsFunc(list, func(x Product) bool { return x.ID == "prd_old" }) {
		t.Fatal(list)
	}
	f.orders(u, 1)
}
