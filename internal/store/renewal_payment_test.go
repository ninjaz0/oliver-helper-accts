package store

import (
	"testing"
	"time"
)

func TestRenewalCreditKeepsArrivalAcrossOrderFault(t *testing.T) {
	f := newShop(t)
	u, _, o, top := f.payRenewal()
	_, err := f.st.db.Exec(`CREATE TRIGGER fail_order BEFORE INSERT ON shop_orders
 BEGIN SELECT RAISE(ABORT,'order unavailable'); END`)
	exclusiveOK(t, err)
	arrival := time.Unix(o.ends-1, 0)
	f.now = arrival
	f.st.SetClock(func() time.Time {
		now := f.now
		f.now = now.Add(time.Second)
		return now
	})
	f.arrive(top)
	f.st.SetClock(func() time.Time { return f.now })
	f.wallet(u, 900, 0)
	if got := f.purchase(top); got.Status != PurchaseWaiting {
		t.Fatalf("not waiting: %+v", got)
	}
	_, err = f.st.db.Exec("DROP TRIGGER fail_order")
	exclusiveOK(t, err)
	f.now = arrival.Add(time.Hour)
	exclusiveOK(t, f.st.ShopPass())
	exclusiveOK(t, f.st.SettlePurchases())
	exclusiveOK(t, f.st.SettlePurchases())
	got, err := f.st.Topup(top.No, u)
	exclusiveOK(t, err)
	if got.paid != arrival.Unix() || got.Purchase.Status != PurchasePlaced {
		t.Fatalf("credited at %d, want %d: %+v", got.paid, arrival.Unix(), got.Purchase)
	}
	if r := f.orders(u, 2)[0]; r.paid != got.paid {
		t.Fatalf("order paid at %d, want %d", r.paid, got.paid)
	}
	f.wallet(u, 0, 0)
}

func TestRenewalWaitingForSettlementAfterKindChange(t *testing.T) {
	f := newShop(t)
	u, _, o, top := f.payRenewal()
	_, err := f.st.creditTopup(Payment{No: top.No, Provider: "zpay", ProviderNo: "Z", Amount: 900}, false)
	exclusiveOK(t, err)
	f.now = time.Unix(o.ends, 0)
	exclusiveOK(t, f.st.ShopPass())
	exclusiveOK(t, f.st.UpdateTenant(u, TenantInput{Name: "alice", MaxDevices: 2, UserKind: UserKindPool}, "platform"))
	exclusiveOK(t, f.st.SettlePurchases())
	if got := f.purchase(top); got.Status != PurchaseFailed || got.Reason == "" {
		t.Fatalf("charged after kind change: %+v", got)
	}
	f.orders(u, 1)
	f.wallet(u, 900, 0)
}
