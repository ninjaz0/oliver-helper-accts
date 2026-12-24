package store

import (
	"fmt"
	"testing"
	"time"
)

// A payment buys its product unless the user has got it meanwhile, or has gone for
// another payment: then the money stays in the balance.
func TestPaymentAfterTheSamePurchase(t *testing.T) {
	setup := func(t *testing.T) (*shopFixture, string, Product) {
		f := newShop(t)
		return f, f.user("alice", ""), f.plus(10000)
	}
	kept := func(f *shopFixture, u string, top Topup, orders int, cash int64) {
		f.t.Helper()
		exclusiveOK(f.t, f.st.SettlePurchases())
		f.orders(u, orders)
		f.wallet(u, cash, 0)
		if v := f.purchase(top); v.Status != PurchaseFailed || v.OrderID != "" || v.Reason != "已用余额购买" && v.Reason != "已换成新的付款单" {
			f.t.Fatalf("%+v", v)
		}
	}
	for _, wait := range []time.Duration{0, time.Second, 20 * time.Minute, 39 * time.Minute} {
		t.Run(fmt.Sprint("from the balance ", wait), func(t *testing.T) {
			f, u, p := setup(t)
			top, err := f.payFor(u, p, "", 10000)
			exclusiveOK(t, err)
			f.fund(u, 30000, 0)
			f.buy(u, p, "")
			f.now = f.now.Add(wait)
			f.arrive(top)
			kept(f, u, top, 1, 30000)
		})
		t.Run(fmt.Sprint("with another payment ", wait), func(t *testing.T) {
			for _, first := range []int{0, 1} {
				f, u, p := setup(t)
				a, err := f.payFor(u, p, "", 10000)
				exclusiveOK(t, err)
				f.fund(u, 4000, 0)
				b, err := f.payFor(u, p, "", 6000)
				exclusiveOK(t, err)
				if a.No == b.No {
					t.Fatal("one payment")
				}
				list := []Topup{a, b}
				f.arrive(list[first])
				f.orders(u, first) // the first one was over
				f.now = f.now.Add(wait)
				f.arrive(list[1-first])
				kept(f, u, a, 1, 4000+10000+6000-10000)
				if got := f.purchase(b); got.Status != PurchasePlaced {
					t.Fatalf("%+v", got)
				}
			}
		})
	}
	// Repeated and simultaneous notices, and a retry after a fault, change nothing.
	t.Run("at once", func(t *testing.T) {
		repeatShopRace(t, func(t *testing.T) {
			f, u, p := setup(t)
			a, err := f.payFor(u, p, "", 10000)
			exclusiveOK(t, err)
			f.fund(u, 4000, 0)
			b, err := f.payFor(u, p, "", 6000)
			exclusiveOK(t, err)
			var calls []func() error
			for _, top := range []Topup{a, b, a, b} {
				calls = append(calls, func() error {
					_, err := f.st.CreditTopup(Payment{No: top.No, Provider: "zpay", ProviderNo: "Z" + top.No, Amount: top.Amount})
					return err
				}, f.st.SettlePurchases)
			}
			for _, err := range raceShop(calls...) {
				exclusiveOK(t, err)
			}
			exclusiveOK(t, f.st.SettlePurchases())
			f.orders(u, 1)
			f.wallet(u, 10000, 0)
		})
	})
	// Whoever wants a second one gets it.
	t.Run("another one", func(t *testing.T) {
		f, u, p := setup(t)
		q := f.product(Product{Effect: EffectManual, Price: 500})
		for range 3 {
			top, err := f.payFor(u, p, "", 10000)
			exclusiveOK(t, err)
			f.buyWith(u, q, 500) // something else in between
			f.arrive(top)
			if got := f.purchase(top); got.Status != PurchasePlaced {
				t.Fatalf("%+v", got)
			}
			f.now = f.now.Add(time.Second)
		}
		f.orders(u, 6)
		f.wallet(u, 0, 0)
	})
	t.Run("new checkout", func(t *testing.T) {
		f, u, p := setup(t)
		old, err := f.payFor(u, p, "", p.Price)
		exclusiveOK(t, err)
		f.buyWith(u, p, p.Price)
		f.now = f.now.Add(time.Minute)
		next, err := f.payFor(u, p, "", p.Price)
		exclusiveOK(t, err)
		if next.No == old.No {
			t.Fatal("expected a new payment")
		}
		again, err := f.payFor(u, p, "", p.Price)
		exclusiveOK(t, err)
		if again.No != next.No {
			t.Fatal("expected the current payment")
		}
		f.arrive(next)
		f.arrive(old)
		kept(f, u, old, 2, p.Price)
		if got := f.purchase(next); got.Status != PurchasePlaced {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("the first was given back", func(t *testing.T) {
		f, u, p := setup(t)
		top, err := f.payFor(u, p, "", 10000)
		exclusiveOK(t, err)
		f.fund(u, 10000, 0)
		o := f.buy(u, p, "")
		exclusiveOK(t, f.st.CancelOrder(o.ID, u, "tenant:"+u, ""))
		f.arrive(top)
		kept(f, u, top, 1, 20000)
	})
	t.Run("refunded", func(t *testing.T) {
		f, u, p := setup(t)
		f.readyCard("card", "plus")
		top, err := f.payFor(u, p, "", p.Price)
		exclusiveOK(t, err)
		f.fund(u, p.Price, 0)
		o := f.buy(u, p, "")
		_, err = f.st.RefundOrder(o.ID, "", "platform")
		exclusiveOK(t, err)
		f.arrive(top)
		kept(f, u, top, 1, 2*p.Price)
	})
	for _, pause := range []bool{false, true} {
		t.Run(fmt.Sprint("retry paused=", pause), func(t *testing.T) {
			f := newShop(t)
			u := f.user("alice", "")
			p := f.product(Product{Effect: EffectManual, Price: 500})
			top, err := f.payFor(u, p, "", p.Price)
			exclusiveOK(t, err)
			set, err := f.st.ShopSettings()
			exclusiveOK(t, err)
			if pause {
				set.Paused = true
				exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
			} else {
				_, err = f.st.db.Exec(`CREATE TRIGGER fail_order BEFORE INSERT ON shop_orders
 BEGIN SELECT RAISE(ABORT,'order unavailable'); END`)
				exclusiveOK(t, err)
			}
			f.arrive(top)
			if got := f.purchase(top); got.Status != PurchaseWaiting {
				t.Fatalf("%+v", got)
			}
			// Its order is still to come, so the balance cannot buy the same now.
			f.fund(u, p.Price, 0)
			_, err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: p.Price, Idem: "meanwhile"})
			wantCode(t, err, "purchase_waiting")
			if pause {
				set.Paused = false
				exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
			} else {
				_, err = f.st.db.Exec("DROP TRIGGER fail_order")
				exclusiveOK(t, err)
			}

			var path string
			exclusiveOK(t, f.st.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path))
			v := f.st.vault
			exclusiveOK(t, f.st.Close())
			f.st, err = Open(path, v)
			exclusiveOK(t, err)
			t.Cleanup(func() { exclusiveOK(t, f.st.Close()) })
			f.st.SetClock(func() time.Time { return f.now })
			exclusiveOK(t, f.st.SettlePurchases())
			exclusiveOK(t, f.st.SettlePurchases())
			f.orders(u, 1)
			f.wallet(u, p.Price, 0)
			if got := f.purchase(top); got.Status != PurchasePlaced {
				t.Fatalf("%+v", got)
			}
		})
	}
	t.Run("somebody else", func(t *testing.T) {
		f, u, p := setup(t)
		top, err := f.payFor(u, p, "", 10000)
		exclusiveOK(t, err)
		f.buyWith(f.user("bob", ""), p, 10000)
		f.arrive(top)
		f.orders(u, 1)
	})
}

func (f *shopFixture) buyWith(user string, p Product, cash int64) {
	f.t.Helper()
	f.fund(user, cash, 0)
	f.buy(user, p, "")
}
