package store

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Who gets what if more payments wait than one round takes, or for less than there is.
// What is expected here is what the server did before anybody could buy together
// (c29c5358, where these tests pass as well). It may not change.

func (f *shopFixture) buyLater(user string, p Product) Topup {
	f.t.Helper()
	top, err := f.payFor(user, p, "", p.Price)
	exclusiveOK(f.t, err)
	return top
}

// credit books the money of a payment as if placing the order had failed.
func (f *shopFixture) credit(tops ...Topup) {
	f.t.Helper()
	for _, top := range tops {
		ok, err := f.st.creditTopup(Payment{No: top.No, Provider: "zpay", ProviderNo: "Z" + top.No, Amount: top.Amount}, false)
		if err != nil || !ok || f.purchase(top).Status != PurchaseWaiting {
			f.t.Fatal(ok, err, f.purchase(top))
		}
	}
}

// states is one letter for each payment: w(aiting), p(laced) or f(ailed).
func (f *shopFixture) states(tops ...Topup) string {
	f.t.Helper()
	var b strings.Builder
	for _, top := range tops {
		b.WriteString(f.purchase(top).Status[:1])
	}
	return b.String()
}

func sameSecond(f *shopFixture) {
	f.readyCard("card", "plus")
	p := f.product(Product{Effect: EffectExclusive, Plan: "plus", Price: 10000})
	tops := []Topup{f.buyLater(f.quickUser("anna"), p), f.buyLater(f.quickUser("ben"), p)}
	slices.SortFunc(tops, func(a, b Topup) int { return strings.Compare(a.No, b.No) })
	f.credit(tops[1], tops[0]) // the smaller number comes last
	exclusiveOK(f.t, f.st.SettlePurchases())
	if got := f.states(tops...); got != "pf" {
		f.t.Fatal(got)
	}
	if q := f.purchase(tops[1]); q.Reason != "暂时无货，请稍后再来" {
		f.t.Fatal(q.Reason)
	}
}

func almostLate(f *shopFixture) {
	p := f.product(Product{Effect: EffectExclusive, Plan: "plus", Price: 10000, AllowQueue: true})
	start := f.now
	old := f.buyLater(f.quickUser("old"), p)
	f.now = start.Add(20 * time.Minute)
	var young []Topup
	for i := range 50 {
		young = append(young, f.buyLater(f.quickUser(fmt.Sprint("young", i)), p))
	}
	slices.SortFunc(young, func(a, b Topup) int { return strings.Compare(a.No, b.No) })
	f.now = start.Add((topupTTL + purchaseGrace) * time.Second)
	f.credit(young...)
	f.credit(old)
	var got []string
	for range 2 {
		exclusiveOK(f.t, f.st.SettlePurchases())
		got = append(got, f.states(old)+" "+f.states(young...))
		f.now = f.now.Add(5 * time.Second)
	}
	if want := []string{"p " + strings.Repeat("p", 49) + "w", "p " + strings.Repeat("p", 50)}; !reflect.DeepEqual(got, want) {
		f.t.Fatal(got)
	}
}

func oneFault(f *shopFixture) {
	p := f.product(Product{Effect: EffectExclusive, Plan: "plus", Price: 10000, AllowQueue: true})
	start, user := f.now, f.quickUser("old")
	old := f.buyLater(user, p)
	f.now = start.Add(20 * time.Minute)
	var young []Topup
	for i := range 99 {
		young = append(young, f.buyLater(f.quickUser(fmt.Sprint("young", i)), p))
	}
	slices.SortFunc(young, func(a, b Topup) int { return strings.Compare(a.No, b.No) })
	f.now = start.Add((topupTTL+purchaseGrace)*time.Second - 5*time.Second)
	f.credit(old)
	f.credit(young...)
	_, err := f.st.db.Exec(`CREATE TRIGGER once BEFORE INSERT ON shop_orders WHEN new.tenant_id='` + user + `' BEGIN SELECT RAISE(ABORT,'once'); END`)
	exclusiveOK(f.t, err)
	var got []string
	for i := range 3 {
		if err := f.st.SettlePurchases(); (err != nil) != (i == 0) {
			f.t.Fatal(i, err)
		}
		if i == 0 {
			_, err = f.st.db.Exec(`DROP TRIGGER once`)
			exclusiveOK(f.t, err)
		}
		got = append(got, f.states(old)+" "+f.states(young...))
		f.now = f.now.Add(5 * time.Second)
	}
	line := func(placed int) string { return strings.Repeat("p", placed) + strings.Repeat("w", 99-placed) }
	if want := []string{"w " + line(49), "p " + line(98), "p " + line(99)}; !reflect.DeepEqual(got, want) {
		f.t.Fatal(got)
	}
}

var ordinaryRounds = map[string]func(*shopFixture){
	"one left, two pay in the same second": sameSecond,
	"51 wait, one is almost late":          almostLate,
	"100 wait, the first fails once":       oneFault,
}

func TestOrdinaryRounds(t *testing.T) {
	for name, run := range ordinaryRounds {
		t.Run(name, func(t *testing.T) { run(newShop(t)) })
	}
}
