package store

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func (f *shopFixture) payFor(user string, p Product, parent string, amount int64) (Topup, error) {
	f.n++
	v, err := f.request(Buyer{Tenant: user}, Checkout{Idem: fmt.Sprint("direct", f.n), Amount: amount, Buy: &OrderRequest{ProductID: p.ID, ParentID: parent, Price: p.Price}})
	if err != nil {
		return Topup{}, err
	}
	return *v.Topup, nil
}

func (f *shopFixture) arrive(t Topup) {
	f.t.Helper()
	ok, err := f.st.CreditTopup(Payment{No: t.No, Provider: "zpay", ProviderNo: "Z" + t.No, Amount: t.Amount})
	if exclusiveOK(f.t, err); !ok {
		f.t.Fatal("not credited")
	}
}

func (f *shopFixture) purchase(t Topup) TopupPurchase {
	f.t.Helper()
	v, err := f.st.Topup(t.No, "")
	exclusiveOK(f.t, err)
	return *v.Purchase
}

func (f *shopFixture) orders(user string, want int) []Order {
	f.t.Helper()
	list, _, err := f.st.Orders(user, "", 0, 100)
	exclusiveOK(f.t, err)
	if len(list) != want {
		f.t.Fatalf("%d orders, want %d", len(list), want)
	}
	return list
}

func TestPurchaseOrdersOnceThePaymentArrives(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	f.device(u)
	card := f.readyCard("card", "plus").ID
	p := f.plus(10000)
	f.fund(u, 2000, 500)

	_, err := f.payFor(u, p, "", 10000)
	wantCode(t, err, "amount_changed")
	top, err := f.payFor(u, p, "", 7500)
	exclusiveOK(t, err)
	if top.Purchase == nil || top.Purchase.Name != p.Name || top.Purchase.Status != PurchaseWaiting {
		t.Fatalf("%+v", top.Purchase)
	}
	// The trial run left nothing behind.
	f.wallet(u, 2000, 500)
	f.orders(u, 0)
	if a := loadExclusiveTest(t, f.st, card); a.TenantID != "" {
		t.Fatal("card given away before the payment")
	}
	// Opening the payment again leads to the same record.
	if again, err := f.payFor(u, p, "", 7500); err != nil || again.No != top.No {
		t.Fatal(again.No, err)
	}
	exclusiveOK(t, f.st.SettlePurchases())
	f.orders(u, 0)

	f.arrive(top)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := f.st.SettlePurchases(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	o := f.orders(u, 1)[0]
	if o.Status != OrderActive || o.CardID != card || o.Cash != 9500 || o.Bonus != 500 {
		t.Fatalf("%+v", o)
	}
	if got := f.purchase(top); got.Status != PurchasePlaced || got.OrderID != o.ID {
		t.Fatalf("%+v", got)
	}
	f.wallet(u, 0, 0)

	// A renewal works the same way and a queue still forms without stock.
	renew := f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 9000})
	top, err = f.payFor(u, renew, o.ID, 9000)
	exclusiveOK(t, err)
	f.arrive(top)
	exclusiveOK(t, f.st.SettlePurchases())
	if got := f.orders(u, 2)[0]; !got.Pending || got.ParentID != o.ID || got.Cash != 9000 || f.order(o.ID).ends != f.unix(28*day) {
		t.Fatalf("%+v", got)
	}
	b := f.user("bob", "")
	top, err = f.payFor(b, p, "", 10000)
	exclusiveOK(t, err)
	f.arrive(top)
	exclusiveOK(t, f.st.SettlePurchases())
	if o = f.orders(b, 1)[0]; o.Status != OrderQueued {
		t.Fatalf("%+v", o)
	}
}

func TestPurchaseAmount(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	p := f.product(Product{Effect: EffectManual, Price: 1050})
	f.fund(u, 1000, 0)
	_, err := f.payFor(u, p, "", 50)
	wantCode(t, err, "amount_changed")
	top, err := f.payFor(u, p, "", 100) // the least the channel takes
	exclusiveOK(t, err)
	f.arrive(top)
	exclusiveOK(t, f.st.SettlePurchases())
	f.orders(u, 1)
	f.wallet(u, 50, 0)
	f.fund(u, 1000, 0)
	_, err = f.payFor(u, p, "", 100)
	wantCode(t, err, "balance_enough")
}

func TestPurchaseIsRefusedBeforePaying(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	p := f.product(Product{Effect: EffectExclusive, Plan: "plus", Price: 1000})
	_, err := f.payFor(u, p, "", 1000)
	wantCode(t, err, "sold_out")
	once := f.product(Product{Effect: EffectManual, Price: 1000, MaxPerUser: 1})
	f.fund(u, 1000, 0)
	f.buy(u, once, "")
	_, err = f.payFor(u, once, "", 1000)
	wantCode(t, err, "limit_reached")
	cheap := once
	cheap.Price = 900
	_, err = f.payFor(f.user("bob", ""), cheap, "", 900)
	wantCode(t, err, "price_changed")
	list, err := f.st.Topups("", false, 0, 10)
	if exclusiveOK(t, err); len(list) != 0 {
		t.Fatal(list)
	}
}

func TestPurchaseKeepsMoneyWhenItCannotOrder(t *testing.T) {
	for name, change := range map[string]func(*shopFixture, string, Product){
		"价格": func(f *shopFixture, _ string, p Product) {
			p.Price = 1200
			_, err := f.st.SaveProduct(p, false, "platform")
			exclusiveOK(f.t, err)
		},
		"下架": func(f *shopFixture, _ string, p Product) {
			p.Listed = false
			_, err := f.st.SaveProduct(p, false, "platform")
			exclusiveOK(f.t, err)
		},
		"余额不足": func(f *shopFixture, u string, _ Product) { f.fund(u, -300, 0) },
		"太晚":   func(f *shopFixture, _ string, _ Product) { f.now = f.now.Add(41 * time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			u := f.user("alice", "")
			p := f.product(Product{Effect: EffectManual, Price: 1000})
			f.fund(u, 300, 0)
			top, err := f.payFor(u, p, "", 700)
			exclusiveOK(t, err)
			change(f, u, p)
			before, err := f.st.Wallet(u)
			exclusiveOK(t, err)
			f.arrive(top)
			exclusiveOK(t, f.st.SettlePurchases())
			exclusiveOK(t, f.st.SettlePurchases())
			got := f.purchase(top)
			if got.Status != PurchaseFailed || !strings.Contains(got.Reason, name) || strings.Contains(got.Reason, ":") {
				t.Fatalf("%+v", got)
			}
			f.orders(u, 0)
			f.wallet(u, before.Cash+700, 0)
			// Nothing was bought, so the payment can still be returned.
			_, err = f.st.BeginTopupRefund(top.No, "没买到", "platform")
			exclusiveOK(t, err)
		})
	}
}

func TestPurchaseWaitsForMaintenance(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	p := f.product(Product{Effect: EffectManual, Price: 1000})
	top, err := f.payFor(u, p, "", 1000)
	exclusiveOK(t, err)
	set, err := f.st.ShopSettings()
	exclusiveOK(t, err)
	set.Paused = true
	exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
	_, err = f.payFor(u, p, "", 1000)
	wantCode(t, err, "shop_paused")
	f.arrive(top)
	exclusiveOK(t, f.st.SettlePurchases())
	if got := f.purchase(top); got.Status != PurchaseWaiting {
		t.Fatalf("%+v", got)
	}
	set.Paused = false
	exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
	exclusiveOK(t, f.st.SettlePurchases())
	f.orders(u, 1)
}
