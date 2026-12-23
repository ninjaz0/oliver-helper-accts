package store

import (
	"errors"
	"strings"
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
	// The user can read why, and nobody tries again.
	got := f.purchase(second)
	if got.Reason != "该商品每人限购 1 件" {
		t.Fatal(got.Reason)
	}
	exclusiveOK(t, f.st.CancelOrder(f.purchase(first).OrderID, u, "tenant:"+u, ""))
	exclusiveOK(t, f.st.SettlePurchases())
	if again := f.purchase(second); again != got {
		t.Fatalf("%+v", again)
	}
	f.orders(u, 3)
	f.wallet(u, 1800, 0)
}

// The limit of a product for new accounts says nothing about renewals.
func TestRenewalIgnoresTheLimitOfNewAccounts(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	f.fund(u, 1000, 0)
	f.readyCard("one", "plus")
	p := f.product(Product{Effect: EffectExclusive, Plan: "plus", Price: 1000, MaxPerUser: 1, AllowQueue: true})
	o := f.buy(u, p, "")
	top, err := f.payFor(u, f.renewal(900), o.ID, 900)
	exclusiveOK(t, err)
	f.arrive(top)
	if got := f.purchase(top); got.Status != PurchasePlaced {
		t.Fatalf("%+v", got)
	}
	f.orders(u, 2)
	f.wallet(u, 0, 0)
}

// A user with an unsettled order stays what they are, and the administrator
// reads which order it is and what to do.
func TestUnsettledOrderKeepsTheUser(t *testing.T) {
	f, u, _, o, r := renewed(t)
	admin := true
	refused := func(id, what string) {
		t.Helper()
		for _, in := range []TenantInput{{Name: "alice", MaxDevices: 2, IsAdmin: &admin}, {Name: "alice", MaxDevices: 2, UserKind: UserKindPool}} {
			err := f.st.UpdateTenant(u, in, "platform")
			if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "…"+id[len(id)-8:]+"（"+f.order(id).Name+"）") || !strings.Contains(err.Error(), what) {
				t.Fatal(err)
			}
		}
	}
	refused(o.ID, "先退款") // which cancels the renewal too
	f.breakCard(o.CardID)
	refused(o.ID, "售后中")
	f.relogin(o.CardID)
	f.now = time.Unix(f.order(o.ID).ends, 0)
	exclusiveOK(t, f.st.ShopPass())
	refused(r.ID, "请先取消")
	exclusiveOK(t, f.st.CancelOrder(r.ID, "", "platform", ""))
	exclusiveOK(t, f.st.UpdateTenant(u, TenantInput{Name: "alice", MaxDevices: 2, IsAdmin: &admin}, "platform"))
}
