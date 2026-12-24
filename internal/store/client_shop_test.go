package store

import (
	"math/rand/v2"
	"testing"
	"time"
)

func TestClientPaymentsKeepsOpenPayment(t *testing.T) {
	f, b, _ := newClientShop(t)
	open := f.mustCheckout(b, Checkout{Amount: 500}).Topup
	// A payment on the computer is still open after a busy time on the website.
	for range 20 {
		f.now = f.now.Add(70 * time.Second)
		p, err := f.topup(b.Tenant, 100, newIdem())
		exclusiveOK(t, err)
		_, err = f.st.CreditTopup(Payment{No: p.No, Provider: "zpay", ProviderNo: "Z" + p.No, Amount: p.Amount})
		exclusiveOK(t, err)
	}
	f.wallet(b.Tenant, 2000, 0)
	shop, err := f.st.ClientShop(b.Tenant)
	exclusiveOK(t, err)
	if len(shop.Payments) != 1 {
		t.Fatal("lists payments of the website")
	}
	for _, p := range shop.Payments {
		if p.No == open.No && p.Status == TopupPending {
			return
		}
	}
	t.Fatal("recent receipts displaced a pending payment")
}

// The window of a purchase says what its user has bought already, also what is
// done and in no list any more. It goes with LastOrder.
func TestClientShopTellsOfEarlierPurchases(t *testing.T) {
	f, b, _ := newClientShop(t)
	p, q := f.product(Product{Effect: EffectManual, Price: 1000}), f.product(Product{Effect: EffectManual, Price: 1000})
	f.fund(b.Tenant, 9000, 0)
	check := func(want int64, at string) {
		t.Helper()
		v, err := f.st.ClientShop(b.Tenant)
		exclusiveOK(t, err)
		for _, x := range v.Products {
			if x.ID == p.ID && (x.Bought != want || x.BoughtAt != at) || x.ID == q.ID && (x.Bought != 0 || x.BoughtAt != "") {
				t.Fatalf("%+v", x)
			}
		}
	}
	check(0, "")
	first := f.mustCheckout(b, Checkout{}.with(p, "")).Order
	exclusiveOK(t, f.st.CompleteOrder(first.ID, "", "platform"))
	at := FormatTime(f.unix(0))
	check(1, at)
	f.now = f.now.Add(time.Hour)
	b.ConfirmedUntil = f.unix(10 * time.Minute)
	second := f.mustCheckout(b, Checkout{}.with(p, "")).Order
	check(2, FormatTime(f.unix(0)))
	exclusiveOK(t, f.st.CancelOrder(second.ID, b.Tenant, "test", ""))
	check(1, at)
	f.now = f.now.Add(30 * 24 * time.Hour)
	check(0, "")
}

// What an order costs is either in the balance or in the order, also while it is
// being placed or cancelled.
func TestClientShopIsOneMoment(t *testing.T) {
	f, b, _ := newClientShop(t)
	p := f.product(Product{Effect: EffectManual, Price: 1000})
	f.fund(b.Tenant, 1000, 0)
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			o, err := f.st.PlaceOrder(b.Tenant, OrderRequest{ProductID: p.ID, Price: p.Price, Idem: newIdem()})
			// Otherwise both take turns, always at the same step.
			for err == nil && rand.IntN(2) == 0 {
				_, err = f.st.ShopSettings()
			}
			if err == nil {
				err = f.st.CancelOrder(o.ID, b.Tenant, "test", "")
			}
			if err != nil {
				done <- err
				return
			}
		}
	}()
	for range 300 {
		v, err := f.st.ClientShop(b.Tenant)
		exclusiveOK(t, err)
		if have := v.Wallet.Cash + int64(len(v.Orders))*p.Price; have != 1000 {
			t.Errorf("balance %d with %d orders", v.Wallet.Cash, len(v.Orders))
			break
		}
	}
	close(stop)
	exclusiveOK(t, <-done)
}
