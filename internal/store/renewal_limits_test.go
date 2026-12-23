package store

import (
	"errors"
	"testing"
	"time"
)

func TestRenewalPaymentChecksLimitAtSettlement(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	f.fund(u, 2000, 0)
	p := f.plus(1000)
	f.readyCard("one", "plus")
	f.readyCard("two", "plus")
	a, b := f.buy(u, p, ""), f.buy(u, p, "")
	r := f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 900, MaxPerUser: 1})
	first, err := f.payFor(u, r, a.ID, 900)
	exclusiveOK(t, err)
	second, err := f.payFor(u, r, b.ID, 900)
	exclusiveOK(t, err)
	f.arrive(first)
	f.arrive(second)
	if f.purchase(first).Status != PurchasePlaced || f.purchase(second).Status != PurchaseFailed {
		t.Fatal("both renewals consumed the same purchase limit")
	}
	f.orders(u, 3)
	f.wallet(u, 900, 0)
}

func TestWaitingRenewalBlocksAdminPromotion(t *testing.T) {
	f, u, _, o, _ := renewed(t)
	f.now = time.Unix(o.ends, 0)
	exclusiveOK(t, f.st.ShopPass())
	admin := true
	err := f.st.UpdateTenant(u, TenantInput{Name: "alice", MaxDevices: 2, IsAdmin: &admin}, "platform")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("promotion with pending order: %v", err)
	}
}
