package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const lead = handoverLead * time.Second

func (f *shopFixture) renewal(price int64) Product {
	return f.product(Product{Effect: EffectRenew, Plan: "plus", Price: price})
}

func (f *shopFixture) dispatch() {
	f.t.Helper()
	f.renewTokens()
	exclusiveOK(f.t, f.st.DispatchShop())
}

// is checks one order: its state, its card and the seconds of its term.
func (f *shopFixture) is(id, status, card string, start, ends int64) Order {
	f.t.Helper()
	o := f.order(id)
	if o.Status != status || o.CardID != card || o.started != start || o.ends != ends {
		f.t.Fatalf("got %s %q %d-%d, want %s %q %d-%d", o.Status, o.CardID, o.started, o.ends, status, card, start, ends)
	}
	if status == OrderActive {
		if a := loadExclusiveTest(f.t, f.st, card); a.endsUnix != ends || a.TenantID != o.TenantID {
			f.t.Fatalf("the card ends %s", a.EndsAt)
		}
	}
	return o
}

func (f *shopFixture) listed(id string) Order {
	f.t.Helper()
	list, _, err := f.st.Orders("", "", 0, 100)
	exclusiveOK(f.t, err)
	return list[slices.IndexFunc(list, func(o Order) bool { return o.ID == id })]
}

func (f *shopFixture) current(device string) string {
	f.t.Helper()
	g := f.activeGrant(device)
	if g == nil {
		return ""
	}
	return g.AccountID
}

// renewed is a user with a running order and a paid renewal, on day 20.
func renewed(t *testing.T) (f *shopFixture, u, device string, o, r Order) {
	f = newShop(t)
	u = f.user("alice", "")
	device = f.device(u)
	f.fund(u, 5000, 300)
	f.readyCard("one", "plus")
	o = f.buy(u, f.plus(1000), "") // 300 bonus and 700 cash
	f.now = f.now.Add(20 * day)
	r = f.buy(u, f.renewal(900), o.ID)
	return f, u, device, o, r
}

func TestRenewalWaitsForTheEndAndTakesANewCard(t *testing.T) {
	f, u, d, o, r := renewed(t)
	f.wallet(u, 5000-700-900, 0)
	if v := f.listed(r.ID); r.Status != OrderQueued || !v.Pending || v.RenewsAt != o.EndsAt || v.Ahead != 0 || f.listed(o.ID).RenewalID != r.ID {
		t.Fatalf("%+v", v)
	}
	two := f.readyCard("two", "plus").ID
	f.dispatch()
	f.is(o.ID, OrderActive, o.CardID, o.started, o.ends)

	f.now = time.Unix(o.ends, 0).Add(-lead - time.Second)
	f.dispatch()
	f.is(r.ID, OrderQueued, "", 0, 0)
	if f.current(d) != o.CardID {
		t.Fatal("changed too early")
	}
	var events []ExclusiveDelivery
	f.st.OnExclusiveDelivery = func(e ExclusiveDelivery) { events = append(events, e) }
	f.now = f.now.Add(time.Second)
	f.dispatch()
	f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
	f.is(o.ID, OrderEnded, o.CardID, o.started, o.ends)
	// One step from the old card to the new one, so ChatGPT restarts once.
	if len(events) != 1 || events[0].Previous.AccountID != o.CardID || events[0].Current.AccountID != two {
		t.Fatalf("%+v", events)
	}
	// The old card works until its last second.
	if a := loadExclusiveTest(t, f.st, o.CardID); a.endsUnix != o.ends {
		t.Fatal(a.EndsAt)
	}
	f.now = time.Unix(o.ends, 0)
	exclusiveOK(t, f.st.ShopPass())
	f.dispatch()
	f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
	if f.current(d) != two {
		t.Fatal(f.current(d))
	}
	f.wallet(u, 5000-700-900, 0)
}

func TestRenewalAtTheEndInAnyOrder(t *testing.T) {
	for name, steps := range map[string][]string{"dispatch first": {"dispatch", "pass"}, "pass first": {"pass", "dispatch"}} {
		for _, late := range []int64{0, 1, 3600} {
			t.Run(fmt.Sprint(name, late), func(t *testing.T) {
				f, _, d, o, r := renewed(t)
				f.now = time.Unix(o.ends+late, 0) // nothing ran in the last minutes
				two := f.readyCard("two", "plus").ID
				for _, step := range steps {
					if step == "pass" {
						exclusiveOK(t, f.st.ShopPass())
					} else {
						f.dispatch()
					}
				}
				f.is(o.ID, OrderEnded, o.CardID, o.started, o.ends)
				f.is(r.ID, OrderActive, two, o.ends+late, o.ends+late+28*86400)
				if f.current(d) != two {
					t.Fatal("not delivered")
				}
			})
		}
	}
}

func TestRenewalWithoutStockQueues(t *testing.T) {
	f, u, d, o, r := renewed(t)
	f.now = time.Unix(o.ends, 0)
	exclusiveOK(t, f.st.ShopPass())
	f.dispatch()
	_, _, _, err := f.st.ExpireGrants(0)
	exclusiveOK(t, err)
	if v := f.listed(r.ID); v.Status != OrderQueued || v.Pending || v.RenewsAt != "" || f.current(d) != "" {
		t.Fatalf("%+v", v)
	}
	v, err := f.st.ShopOverview(0)
	exclusiveOK(t, err)
	if v.Waiting["plus"] != 1 || v.Renewals["plus"] != 0 {
		t.Fatalf("%+v", v)
	}
	f.now = f.now.Add(5*day + 7*time.Second)
	two := f.readyCard("two", "plus").ID
	f.dispatch()
	f.is(r.ID, OrderActive, two, f.unix(0), f.unix(28*day))
	if f.current(d) != two {
		t.Fatal("not delivered")
	}
	f.wallet(u, 3400, 0)
}

func TestRenewalCancelled(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	f.fund(u, 5000, 0)
	f.readyCard("one", "plus")
	o := f.buy(u, f.plus(1000), "")
	f.fund(u, 0, 250)
	p := f.renewal(900)
	r := f.buy(u, p, o.ID) // 250 bonus and 650 cash
	f.wallet(u, 3350, 0)
	_, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: 900, ParentID: o.ID, Idem: "second"})
	wantCode(t, err, "renewal_exists")
	exclusiveOK(t, f.st.CancelOrder(r.ID, u, "tenant:"+u, ""))
	exclusiveOK(t, f.st.CancelOrder(r.ID, u, "tenant:"+u, ""))
	f.wallet(u, 4000, 250)
	f.is(o.ID, OrderActive, o.CardID, o.started, o.ends)

	r = f.buy(u, p, o.ID)
	f.now = time.Unix(o.ends, 0).Add(-lead)
	two := f.readyCard("two", "plus").ID
	f.dispatch()
	f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
	wantCode(t, f.st.CancelOrder(r.ID, u, "tenant:"+u, ""), "not_cancellable")
	f.wallet(u, 3350, 0)
}

func TestRenewalRefusals(t *testing.T) {
	f, u, _, o, r := renewed(t)
	p := f.renewal(500)
	place := func(user, parent, idem string) error {
		_, err := f.st.PlaceOrder(user, OrderRequest{ProductID: p.ID, Price: 500, ParentID: parent, Idem: idem})
		return err
	}
	bob := f.user("bob", "")
	f.fund(bob, 5000, 0)
	wantCode(t, place(u, r.ID, "waits"), "not_renewable")
	if err := place(bob, o.ID, "steal"); err == nil {
		t.Fatal("renewed somebody else's order")
	}
	f.wallet(bob, 5000, 0)
	exclusiveOK(t, f.st.CancelOrder(r.ID, u, "tenant:"+u, ""))
	f.now = time.Unix(o.ends, 0)
	wantCode(t, place(u, o.ID, "late"), "not_renewable")
	// Paid through the channel, but it arrived when the order was over.
	f.now = f.now.Add(-time.Minute)
	f.fund(u, -4300, 0)
	top, err := f.payFor(u, p, o.ID, 500)
	exclusiveOK(t, err)
	f.now = f.now.Add(time.Minute)
	f.arrive(top)
	exclusiveOK(t, f.st.SettlePurchases())
	if got := f.purchase(top); got.Status != PurchaseFailed || got.Reason == "" {
		t.Fatalf("%+v", got)
	}
	f.wallet(u, 500, 0)
}

// What a renewal costs and gives is settled when it is paid.
func TestRenewalKeepsItsTermsWhenTheProductChanges(t *testing.T) {
	f, u, _, o, r := renewed(t)
	p, err := f.st.Products(true)
	exclusiveOK(t, err)
	product := p[slices.IndexFunc(p, func(p Product) bool { return p.ID == r.ProductID })]
	product.Price, product.Listed = 9900, false
	_, err = f.st.SaveProduct(product, false, "platform")
	exclusiveOK(t, err)
	f.now = time.Unix(o.ends, 0)
	two := f.readyCard("two", "plus").ID
	f.dispatch()
	if got := f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400); got.Cash != 900 || got.Bonus != 0 {
		t.Fatalf("%+v", got)
	}
	f.wallet(u, 3400, 0)
}

func TestRenewalsInARow(t *testing.T) {
	f, u, d, o, r := renewed(t)
	p := f.renewal(900)
	end := o.ends
	for i := range 3 {
		f.now = time.Unix(end, 0).Add(-lead)
		card := f.readyCard(fmt.Sprint("next", i), "plus").ID
		f.dispatch()
		f.is(r.ID, OrderActive, card, end, end+28*86400)
		if f.current(d) != card {
			t.Fatal(i, "not delivered")
		}
		end += 28 * 86400
		if i < 2 {
			r = f.buy(u, p, r.ID)
		}
	}
	f.wallet(u, 3400-2*900, 0)
	// It is an order like any other: 7 of 28 days are left.
	f.now = time.Unix(end, 0).Add(-7 * day)
	q, err := f.st.RefundOrder(r.ID, "", "platform")
	exclusiveOK(t, err)
	if q.Cash != 225 || q.Bonus != 0 || len(q.Parts) != 1 {
		t.Fatalf("%+v", q)
	}
	f.wallet(u, 1600+225, 0)
}

func TestServiceOrder(t *testing.T) {
	f, u, _, o, r := renewed(t)
	other, fresh := f.user("other", ""), f.user("fresh", "")
	f.fund(other, 1000, 0)
	f.fund(fresh, 1000, 0)
	p := f.plus(1000)
	broken := f.readyCard("broken", "plus").ID
	lost := f.buy(other, p, "")
	early := f.buy(fresh, p, "") // before the others are due
	f.now = time.Unix(o.ends, 0)
	exclusiveOK(t, f.st.ReissueOrder(lost.ID, lost.CardID, "", "platform"))
	exclusiveOK(t, f.st.ShopPass())
	for id, ahead := range map[string]int64{lost.ID: 0, r.ID: 1, early.ID: 2} {
		if got := f.listed(id).Ahead; got != ahead {
			t.Fatal(got, ahead)
		}
	}
	for i, id := range []string{lost.ID, r.ID, early.ID} {
		card := f.readyCard(fmt.Sprint("s", i), "plus").ID
		f.dispatch()
		if got := f.order(id); got.Status != OrderActive || got.CardID != card || card == broken {
			t.Fatalf("%d: %+v", i, got)
		}
	}
	f.wallet(u, 3400, 0)
}

func TestRenewalFollowsAPausedOrder(t *testing.T) {
	f, u, d, o, r := renewed(t)
	f.now = f.now.Add(6 * day) // 2 days are left
	f.breakCard(o.CardID)
	if v := f.listed(r.ID); !v.Pending || v.RenewsAt != "" {
		t.Fatalf("%+v", v)
	}
	two := f.readyCard("two", "plus").ID
	f.now = f.now.Add(10 * day)
	exclusiveOK(t, f.st.ShopPass())
	f.dispatch()
	f.is(r.ID, OrderQueued, "", 0, 0)
	// A new card for the rest of the term. The renewal moves with it.
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	f.dispatch()
	f.is(o.ID, OrderActive, two, o.started, f.unix(2*day))
	if v := f.listed(r.ID); v.RenewsAt != FormatTime(f.unix(2*day)) {
		t.Fatalf("%+v", v)
	}
	end := f.unix(2 * day)
	f.now = time.Unix(end, 0).Add(-lead)
	three := f.readyCard("three", "plus").ID
	f.dispatch()
	f.is(r.ID, OrderActive, three, end, end+28*86400)
	if f.current(d) != three {
		t.Fatal("not delivered")
	}
	f.wallet(u, 3400, 0)
}

// A rest of less than a day is paid back when the renewal takes its place.
func TestShortRestIsPaidBackWhenTheRenewalStarts(t *testing.T) {
	for _, tc := range []struct {
		left, cash, bonus int64 // of 700 and 300
		starts            bool
	}{{86400, 0, 0, false}, {86399, 25, 11, true}, {43200, 13, 6, true}, {1, 1, 1, true}} {
		t.Run(fmt.Sprint(tc.left), func(t *testing.T) {
			f, u, d, o, r := renewed(t)
			f.now = time.Unix(o.ends-tc.left, 0)
			exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
			f.dispatch()
			f.wallet(u, 3400, 0) // nothing happens before there is a card
			f.now = f.now.Add(3 * day)
			two := f.readyCard("two", "plus").ID
			f.dispatch()
			if !tc.starts {
				f.is(o.ID, OrderActive, two, o.started, f.unix(0)+tc.left)
				f.is(r.ID, OrderQueued, "", 0, 0)
				return
			}
			f.is(r.ID, OrderActive, two, f.unix(0), f.unix(28*day))
			if got := f.order(o.ID); got.Status != OrderRefunded || got.Reissue || got.RefundedCash != tc.cash || got.RefundedBonus != tc.bonus {
				t.Fatalf("%+v", got)
			}
			if f.current(d) != two {
				t.Fatal("not delivered")
			}
			f.wallet(u, 3400+tc.cash, tc.bonus)
			f.readyCard("three", "plus")
			f.dispatch() // one card was enough
			if got, _ := f.st.ShopOverview(0); got.Stock["plus"] != 1 {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// The new card comes ten minutes early. Trouble with it before the old term is
// over must neither add nor cost a second.
func TestTroubleBeforeTheNewTermBegins(t *testing.T) {
	for _, back := range []time.Duration{100 * time.Second, 300 * time.Second, day} {
		for _, how := range []string{"restored", "replaced", "refunded"} {
			t.Run(fmt.Sprint(back, how), func(t *testing.T) {
				f, u, _, o, r := renewed(t)
				two := f.readyCard("two", "plus").ID
				f.now = time.Unix(o.ends, 0).Add(-lead)
				f.dispatch()
				f.now = time.Unix(o.ends-300, 0)
				f.breakCard(two)
				paused := f.unix(0)
				f.now = f.now.Add(back)
				if got := f.order(r.ID); got.Status != OrderAftersale || got.paused != paused {
					t.Fatalf("%+v", got)
				}
				want := max(f.unix(0), o.ends) + 28*86400
				switch how {
				case "restored":
					f.relogin(two)
					f.is(r.ID, OrderActive, two, o.ends, want)
				case "replaced":
					exclusiveOK(t, f.st.ReissueOrder(r.ID, two, "", "platform"))
					three := f.readyCard("three", "plus").ID
					f.dispatch()
					f.is(r.ID, OrderActive, three, o.ends, want)
				case "refunded":
					_, err := f.st.RefundOrder(r.ID, "", "platform")
					exclusiveOK(t, err)
					f.wallet(u, 3400+900, 0)
				}
			})
		}
	}
}

// An order that is over cannot be paid back while it waits to be closed.
func TestNoRefundAfterTheEnd(t *testing.T) {
	f, u, _, o, r := renewed(t)
	f.now = time.Unix(o.ends, 0)
	_, err := f.st.RefundOrder(o.ID, "", "platform")
	wantCode(t, err, "not_refundable")
	f.is(o.ID, OrderActive, o.CardID, o.started, o.ends)
	f.is(r.ID, OrderQueued, "", 0, 0)
	f.now = f.now.Add(-time.Second)
	q, err := f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	if q.Cash != 1+900 || q.Bonus != 1 {
		t.Fatalf("%+v", q)
	}
	f.wallet(u, 3400+901, 1)
}

// The answer to a request can get lost. Sending it again changes nothing.
func TestReissueTwiceTakesOneCard(t *testing.T) {
	f, u, _, o, _ := renewed(t)
	two := f.readyCard("two", "plus").ID
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	f.dispatch()
	three := f.readyCard("three", "plus").ID
	for range 3 {
		exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
		f.dispatch()
	}
	f.is(o.ID, OrderActive, two, o.started, o.ends)
	if loadExclusiveTest(t, f.st, three).TenantID != "" {
		t.Fatal("a second card is gone")
	}
	exclusiveOK(t, f.st.ReissueOrder(o.ID, two, "", "platform"))
	f.dispatch()
	f.is(o.ID, OrderActive, three, o.started, o.ends)
	wantCode(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"), "card_changed")
	if err := f.st.ReissueOrder(o.ID, "", "", "platform"); err == nil {
		t.Fatal("without a card")
	}
	f.wallet(u, 3400, 0)
}

// The database itself refuses a second renewal, and the reason is a final one.
func TestSecondRenewalIsRefusedByTheDatabase(t *testing.T) {
	f, _, _, o, r := renewed(t)
	_, err := f.st.db.Exec(`INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,parent_id,paid_at,idem)
 SELECT 'x',tenant_id,product_id,name,effect,plan,days,rebate_bp,0,0,'queued',parent_id,paid_at,'x' FROM shop_orders WHERE id=?`, r.ID)
	if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed: shop_orders.parent_id") {
		t.Fatal(err)
	}
	if v := f.listed(o.ID); v.RenewalID != r.ID {
		t.Fatalf("%+v", v)
	}
}

func TestWaitingRenewalKeepsItsOwnerExclusive(t *testing.T) {
	f, u, _, o, r := renewed(t)
	f.now = time.Unix(o.ends, 0).Add(day)
	exclusiveOK(t, f.st.ShopPass())
	err := f.st.UpdateTenant(u, TenantInput{Name: "alice", MaxDevices: 2, UserKind: UserKindPool}, "platform")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("type change with pending renewal: %v", err)
	}
	f.is(r.ID, OrderQueued, "", 0, 0)
}

// ---------- renewals paid through the channel ----------

func (f *shopFixture) payRenewal() (u string, p Product, o Order, top Topup) {
	f.t.Helper()
	u = f.user("alice", "")
	f.fund(u, 1000, 0)
	f.readyCard("one", "plus")
	o = f.buy(u, f.plus(1000), "")
	p = f.renewal(900)
	f.now = time.Unix(o.ends, 0).Add(-time.Hour)
	top, err := f.payFor(u, p, o.ID, 900)
	exclusiveOK(f.t, err)
	return u, p, o, top
}

func TestPaidRenewalIsSettledWithThePayment(t *testing.T) {
	change := func(set func(*Product)) func(*shopFixture, Product, Order) {
		return func(f *shopFixture, p Product, _ Order) {
			set(&p)
			_, err := f.st.SaveProduct(p, false, "platform")
			exclusiveOK(f.t, err)
		}
	}
	for name, before := range map[string]func(*shopFixture, Product, Order){
		"as agreed":      func(*shopFixture, Product, Order) {},
		"other price":    change(func(p *Product) { p.Price = 9900 }),
		"not for sale":   change(func(p *Product) { p.Listed = false }),
		"deleted":        func(f *shopFixture, p Product, _ Order) { f.discontinue(p) },
		"other plan":     change(func(p *Product) { p.Plan = "pro" }),
		"50 minutes":     func(f *shopFixture, _ Product, _ Order) { f.now = f.now.Add(50 * time.Minute) },
		"last second":    func(f *shopFixture, _ Product, o Order) { f.now = time.Unix(o.ends-1, 0) },
		"in after-sales": func(f *shopFixture, _ Product, o Order) { f.breakCard(o.CardID) },
		"maintenance": func(f *shopFixture, _ Product, _ Order) {
			set, _ := f.st.ShopSettings()
			set.Paused = true
			exclusiveOK(f.t, f.st.SaveShopSettings(set, "platform"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			u, p, o, top := f.payRenewal()
			before(f, p, o)
			f.arrive(top)
			// Nothing else had to run.
			r := f.orders(u, 2)[0]
			if got := f.purchase(top); got.Status != PurchasePlaced || got.OrderID != r.ID || r.ParentID != o.ID || r.Cash != 900 || r.Plan != "plus" || r.Days != 28 {
				t.Fatalf("%+v %+v", got, r)
			}
			f.wallet(u, 0, 0)
			exclusiveOK(t, f.st.SettlePurchases())
			f.orders(u, 2)
		})
	}
}

func TestPaidRenewalThatCannotBeLeavesTheMoney(t *testing.T) {
	for name, before := range map[string]func(*shopFixture, string, Product, Order){
		"over":           func(f *shopFixture, _ string, _ Product, o Order) { f.now = time.Unix(o.ends, 0) },
		"renewed before": func(f *shopFixture, u string, p Product, o Order) { f.fund(u, 900, 0); f.buy(u, p, o.ID) },
		"refunded": func(f *shopFixture, u string, _ Product, o Order) {
			_, err := f.st.RefundOrder(o.ID, "", "platform")
			exclusiveOK(f.t, err)
			w, _ := f.st.Wallet(u)
			f.fund(u, -w.Cash, 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			u, p, o, top := f.payRenewal()
			before(f, u, p, o)
			f.arrive(top)
			if got := f.purchase(top); got.Status != PurchaseFailed || got.Reason == "" {
				t.Fatalf("%+v", got)
			}
			f.wallet(u, 900, 0)
			exclusiveOK(t, f.st.SettlePurchases())
			f.wallet(u, 900, 0)
		})
	}
}

// Payments that an earlier server credited without placing the order.
func TestCreditedRenewalOfAnEarlierServer(t *testing.T) {
	for _, tc := range []struct {
		name, effect, want string
		paid, settled      time.Duration // from the end of the order
	}{
		{"in time", EffectRenew, PurchasePlaced, -time.Second, 2 * time.Hour},
		{"too late", EffectRenew, PurchaseFailed, 0, 2 * time.Hour},
		{"unknown terms", "", PurchaseFailed, -time.Minute, -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newShop(t)
			u, _, o, top := f.payRenewal()
			end := time.Unix(o.ends, 0)
			f.now = end.Add(tc.paid)
			ok, err := f.st.creditTopup(Payment{No: top.No, Provider: "zpay", ProviderNo: "Z", Amount: 900}, false)
			if exclusiveOK(t, err); !ok || f.purchase(top).Status != PurchaseWaiting {
				t.Fatal("not credited alone")
			}
			_, err = f.st.db.Exec(`UPDATE topup_purchases SET effect=?`, tc.effect)
			exclusiveOK(t, err)
			f.now = end.Add(tc.settled)
			exclusiveOK(t, f.st.ShopPass())
			exclusiveOK(t, f.st.SettlePurchases())
			got := f.purchase(top)
			if got.Status != tc.want {
				t.Fatalf("%+v", got)
			}
			if tc.want == PurchaseFailed {
				f.wallet(u, 900, 0)
				return
			}
			f.wallet(u, 0, 0)
			two := f.readyCard("two", "plus").ID
			f.dispatch()
			f.is(got.OrderID, OrderActive, two, f.unix(0), f.unix(28*day))
		})
	}
}

func TestRefundedPaymentBuysNothing(t *testing.T) {
	f := newShop(t)
	u, _, _, top := f.payRenewal()
	_, err := f.st.creditTopup(Payment{No: top.No, Provider: "zpay", ProviderNo: "Z", Amount: 900}, false)
	exclusiveOK(t, err)
	_, err = f.st.BeginTopupRefund(top.No, "wrong", "platform")
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.FinishTopupRefund(top.No, false, "refused", "platform"))
	exclusiveOK(t, f.st.SettlePurchases())
	if got := f.purchase(top); got.Status != PurchaseFailed {
		t.Fatalf("%+v", got)
	}
	f.wallet(u, 900, 0)
}

func TestRefundCancelsTheRenewal(t *testing.T) {
	f, u, _, o, r := renewed(t)
	f.now = f.now.Add(day) // 7 of 28 days are left
	q, err := f.st.RefundQuote(o.ID)
	exclusiveOK(t, err)
	want := []RefundPart{{OrderID: o.ID, Cash: 175, Bonus: 75}, {OrderID: r.ID, Cash: 900, Cancelled: true}}
	if q.Cash != 1075 || q.Bonus != 75 || !slices.Equal(q.Parts, want) {
		t.Fatalf("%+v", q)
	}
	_, err = f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	f.wallet(u, 3400+1075, 75)
	if f.order(o.ID).Status != OrderRefunded || f.order(r.ID).Status != OrderCancelled {
		t.Fatal("not closed")
	}
	f.readyCard("two", "plus")
	f.now = time.Unix(o.ends, 0)
	f.dispatch()
	f.wallet(u, 3400+1075, 75)
	if f.order(r.ID).Status != OrderCancelled {
		t.Fatal("delivered after the refund")
	}
}

func TestDeletingACardWithARenewal(t *testing.T) {
	for _, action := range []string{"reissue", "refund", "none", "none without stock"} {
		t.Run(action, func(t *testing.T) {
			f, u, _, o, r := renewed(t)
			var two string
			if action != "none without stock" {
				two = f.readyCard("two", "plus").ID
			}
			p, err := f.st.PreviewAccountDeletion(o.CardID)
			exclusiveOK(t, err)
			_, err = f.st.ConfirmAccountDeletion(o.CardID, "platform", DeletionInput{ImpactVersion: p.ImpactVersion, OrderAction: action[:min(len(action), 7-3*boolToInt(action[0] == 'n'))]})
			exclusiveOK(t, err)
			f.dispatch()
			switch action {
			case "reissue":
				f.is(o.ID, OrderActive, two, o.started, o.ends)
				f.is(r.ID, OrderQueued, "", 0, 0)
			case "refund": // 8 of 28 days are left
				f.wallet(u, 3400+900+200, 86)
				if f.order(r.ID).Status != OrderCancelled {
					t.Fatal("not cancelled")
				}
				return
			case "none":
				f.is(r.ID, OrderActive, two, f.unix(0), f.unix(28*day))
			default:
				if v := f.listed(r.ID); v.Status != OrderQueued || v.Pending || v.Ahead != 0 {
					t.Fatalf("%+v", v)
				}
				f.now = f.now.Add(day)
				two = f.readyCard("two", "plus").ID
				f.dispatch()
				f.is(r.ID, OrderActive, two, f.unix(0), f.unix(28*day))
			}
			f.wallet(u, 3400, 0)
		})
	}
}

// Deleting a card stops the computers that use it. That is not their user's
// wish, so they go on with the next card, unless the user stops them too.
func TestComputersGoOnAfterADeletion(t *testing.T) {
	for _, action := range []string{"none", "reissue"} {
		f, u, d, o, _ := renewed(t)
		stopped, later := f.device(u), f.device(u)
		exclusiveOK(t, f.st.EnsureExclusiveDeviceGrant(u, stopped))
		exclusiveOK(t, f.st.EnsureExclusiveDeviceGrant(u, later))
		exclusiveOK(t, f.st.StopDispatch(stopped))
		p, err := f.st.PreviewAccountDeletion(o.CardID)
		exclusiveOK(t, err)
		if p.Order.RenewalID == "" {
			t.Fatalf("%+v", p.Order)
		}
		_, err = f.st.ConfirmAccountDeletion(o.CardID, "platform", DeletionInput{ImpactVersion: p.ImpactVersion, OrderAction: action})
		exclusiveOK(t, err)
		exclusiveOK(t, f.st.StopDispatch(later))
		if f.current(d) != "" {
			t.Fatal("goes on with a deleted card")
		}
		two := f.readyCard("two", "plus").ID
		f.dispatch()
		if f.current(d) != two || f.current(stopped) != "" || f.current(later) != "" {
			t.Fatal(action, f.current(d), f.current(stopped), f.current(later))
		}
	}
}

func TestDeletionPreviewKnowsTheRenewal(t *testing.T) {
	f := newShop(t)
	u, renew, o, _ := f.payRenewal()
	p, err := f.st.PreviewAccountDeletion(o.CardID)
	exclusiveOK(t, err)
	f.fund(u, 900, 0)
	r := f.buy(u, renew, o.ID)
	if _, err = f.st.ConfirmAccountDeletion(o.CardID, "platform", DeletionInput{ImpactVersion: p.ImpactVersion, OrderAction: "refund"}); !errors.Is(err, ErrDeletionChanged) {
		t.Fatal(err)
	}
	f.is(r.ID, OrderQueued, "", 0, 0)
	f.wallet(u, 0, 0)
}

func TestSuspendedUserKeepsTheRenewal(t *testing.T) {
	f, u, _, o, r := renewed(t)
	set := func(status string) {
		_, err := f.st.db.Exec(`UPDATE tenants SET status=? WHERE id=?`, status, u)
		exclusiveOK(t, err)
	}
	set("suspended")
	two := f.readyCard("two", "plus").ID
	f.now = time.Unix(o.ends, 0).Add(3 * day)
	exclusiveOK(t, f.st.ShopPass())
	f.dispatch()
	f.is(r.ID, OrderQueued, "", 0, 0)
	set("active")
	f.dispatch()
	f.is(r.ID, OrderActive, two, f.unix(0), f.unix(28*day))
}

func TestRenewalRebateStartsWithTheNewCard(t *testing.T) {
	f := newShop(t)
	host := f.user("host", "")
	_, err := f.st.CreateInvite(InviteInput{TenantID: host}, "platform")
	exclusiveOK(t, err)
	v, err := f.st.Invite(host)
	exclusiveOK(t, err)
	u := f.user("guest", v.Code)
	f.fund(u, 2000, 0)
	f.readyCard("one", "plus")
	o := f.buy(u, f.plus(1000), "")
	r := f.buy(u, f.renewal(900), o.ID)
	f.now = time.Unix(o.ends, 0).Add(-lead)
	exclusiveOK(t, f.st.ShopPass())
	f.wallet(host, 0, 100)
	f.readyCard("two", "plus")
	f.dispatch()
	f.now = f.now.Add(7*day - time.Second)
	exclusiveOK(t, f.st.ShopPass())
	f.wallet(host, 0, 100)
	f.now = f.now.Add(time.Second)
	exclusiveOK(t, f.st.ShopPass())
	f.wallet(host, 0, 190)
	f.now = time.Unix(f.order(r.ID).ends, 0).Add(-14 * day)
	q, err := f.st.RefundOrder(r.ID, "", "platform")
	exclusiveOK(t, err)
	if q.Cash != 450 {
		t.Fatalf("%+v", q)
	}
	f.wallet(host, 0, 145)
}

// Of a cancellation and a delivery at the same moment, one happens.
func TestRenewalCancelledWhileItIsDelivered(t *testing.T) {
	for range 20 {
		f, u, _, o, r := renewed(t)
		f.now = time.Unix(o.ends, 0).Add(-lead)
		two := f.readyCard("two", "plus").ID
		f.renewTokens()
		var wg sync.WaitGroup
		wg.Go(func() { _ = f.st.CancelOrder(r.ID, u, "tenant:"+u, "") })
		wg.Go(func() { _ = f.st.DispatchShop() })
		wg.Go(func() { _ = f.st.ShopPass() })
		wg.Wait()
		switch f.order(r.ID).Status {
		case OrderActive:
			f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
			f.wallet(u, 3400, 0)
		case OrderCancelled:
			f.is(o.ID, OrderActive, o.CardID, o.started, o.ends)
			f.wallet(u, 4300, 0)
			if loadExclusiveTest(t, f.st, two).TenantID != "" {
				t.Fatal("paid back and delivered")
			}
		default:
			t.Fatal(f.order(r.ID).Status)
		}
	}
}

// ---------- replacement without an administrator ----------

func (f *shopFixture) autoReissue(on bool, daily int64) {
	f.t.Helper()
	set, err := f.st.ShopSettings()
	exclusiveOK(f.t, err)
	set.AutoReissue, set.AutoReissueDaily = on, daily
	exclusiveOK(f.t, f.st.SaveShopSettings(set, "platform"))
}

// lose reports a used card as gone, like the server does.
func (f *shopFixture) lose(card string, lost bool) FaultOutcome {
	f.t.Helper()
	tx, err := f.st.db.Begin()
	exclusiveOK(f.t, err)
	defer f.st.rollbackTx(tx)
	now := f.unix(0)
	_, err = tx.Exec(`UPDATE exclusive_accounts SET fault='blocked',fault_at=? WHERE id=?`, now, card)
	exclusiveOK(f.t, err)
	out, err := f.st.loseOrderTx(tx, card, "OpenAI 已停用这个账号", lost, true, now)
	exclusiveOK(f.t, err)
	exclusiveOK(f.t, f.st.commitExclusive(tx, loadOwner(f.t, tx, card), "", true))
	return out
}

func loadOwner(t *testing.T, q queryRower, card string) (owner string) {
	t.Helper()
	exclusiveOK(t, q.QueryRow(`SELECT COALESCE(tenant_id,'') FROM exclusive_accounts WHERE id=?`, card).Scan(&owner))
	return owner
}

func TestLostAccountsWaitUnlessTheSwitchIsOn(t *testing.T) {
	f := newShop(t)
	if set, err := f.st.ShopSettings(); err != nil || set.AutoReissue || set.AutoReissueDaily != 5 {
		t.Fatalf("%+v %v", set, err)
	}
	u := f.user("alice", "")
	d := f.device(u)
	f.fund(u, 1000, 0)
	one := f.readyCard("one", "plus").ID
	o := f.buy(u, f.plus(1000), "")
	f.now = f.now.Add(8*day + 5*time.Second)
	two := f.readyCard("two", "plus").ID
	if out := f.lose(one, true); out.Outcome != FaultManual {
		t.Fatalf("%+v", out)
	}
	paused := f.unix(0)
	// Turning it on does not touch what already waits for somebody.
	f.autoReissue(true, 5)
	f.now = f.now.Add(time.Hour)
	f.dispatch()
	if out := f.lose(one, true); out.Outcome != FaultManual {
		t.Fatalf("%+v", out)
	}
	if got := f.order(o.ID); got.Status != OrderAftersale || got.Reissue || got.paused != paused {
		t.Fatalf("%+v", got)
	}
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	f.dispatch()
	left := o.ends - paused
	f.is(o.ID, OrderActive, two, o.started, f.unix(0)+left)

	// From now on it happens at once, with every second that is left.
	f.now = f.now.Add(3*day + 7*time.Second)
	left -= 3*86400 + 7
	three := f.readyCard("three", "plus").ID
	var events []ExclusiveDelivery
	f.st.OnExclusiveDelivery = func(e ExclusiveDelivery) { events = append(events, e) }
	if out := f.lose(two, true); out.Outcome != FaultReplaced || out.CardID != three {
		t.Fatalf("%+v", out)
	}
	if got := f.is(o.ID, OrderActive, three, o.started, f.unix(0)+left); got.AutoReissues != 1 {
		t.Fatal(got.AutoReissues)
	}
	if len(events) != 1 || events[0].Previous.AccountID != two || events[0].Current.AccountID != three || f.current(d) != three {
		t.Fatalf("%+v", events)
	}
	if v, err := f.st.ShopOverview(0); err != nil || v.AutoReissued != 1 {
		t.Fatalf("%+v %v", v, err)
	}
	// Only a lost account counts, not a login that stopped working.
	if out := f.lose(three, false); out.Outcome != FaultManual || f.order(o.ID).Status != OrderAftersale {
		t.Fatalf("%+v", out)
	}
	f.wallet(u, 0, 0)
	var audits int
	exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action='shop.auto_reissue'`).Scan(&audits))
	f.autoReissue(true, 6)
	f.autoReissue(false, 6)
	var after int
	exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action='shop.auto_reissue'`).Scan(&after))
	if audits != 1 || after != 2 {
		t.Fatal(audits, after)
	}
}

func TestAutoReissueWithoutStockGoesFirst(t *testing.T) {
	f, _, _, o, r := renewed(t)
	f.autoReissue(true, 5)
	next := f.user("next", "")
	f.fund(next, 1000, 0)
	n := f.buy(next, f.plus(1000), "")
	left := o.ends - f.unix(0)
	if out := f.lose(o.CardID, true); out.Outcome != FaultWaiting {
		t.Fatalf("%+v", out)
	}
	// The switch may go off again. The order keeps its place.
	f.autoReissue(false, 5)
	f.now = f.now.Add(40 * day)
	two := f.readyCard("two", "plus").ID
	f.dispatch()
	f.is(o.ID, OrderActive, two, o.started, f.unix(0)+left)
	f.is(r.ID, OrderQueued, "", 0, 0)
	f.is(n.ID, OrderQueued, "", 0, 0)
}

func TestAutoReissueLimits(t *testing.T) {
	f := newShop(t)
	p := f.plus(1000)
	f.autoReissue(true, 3)
	n := 0
	stock := func() string { n++; return f.readyCard(fmt.Sprint("card", n), "plus").ID }
	order := func(name string) Order {
		u := f.user("user-"+name, "")
		f.fund(u, 1000, 0)
		stock()
		return f.buy(u, p, "")
	}
	alerts := func(want int64) {
		t.Helper()
		var got int64
		exclusiveOK(t, f.st.db.QueryRow(`SELECT COALESCE(sum(n),0) FROM security_alerts WHERE kind='auto_reissue_limit'`).Scan(&got))
		if got != want {
			t.Fatal(got, want)
		}
	}
	a, b := order("a"), order("b")
	begin := f.now
	for i := range 3 {
		stock()
		out := f.lose(f.order(a.ID).CardID, true)
		if want := map[bool]string{true: FaultReplaced, false: FaultManual}[i < 2]; out.Outcome != want {
			t.Fatalf("%d: %+v", i, out)
		}
	}
	alerts(0) // the order has had its two, the shop has one more
	// An administrator is not bound by it.
	exclusiveOK(t, f.st.ReissueOrder(a.ID, f.order(a.ID).CardID, "", "platform"))
	f.dispatch()
	if got := f.order(a.ID); got.Status != OrderActive || got.AutoReissues != 2 {
		t.Fatalf("%+v", got)
	}
	f.now = f.now.Add(time.Hour)
	if out := f.lose(b.CardID, true); out.Outcome != FaultReplaced && out.Outcome != FaultWaiting {
		t.Fatalf("%+v", out)
	}
	stock()
	f.dispatch()
	c, d := order("c"), order("d")
	stock()
	f.now = begin.Add(day - time.Second)
	if out := f.lose(c.CardID, true); out.Outcome != FaultManual {
		t.Fatalf("%+v", out)
	}
	alerts(1)
	// 24 hours after the first two there is room again, but not for the one
	// that was left to the administrator.
	f.now = begin.Add(day)
	f.renewTokens()
	if out := f.lose(d.CardID, true); out.Outcome != FaultReplaced {
		t.Fatalf("%+v", out)
	}
	f.dispatch()
	if got := f.order(c.ID); got.Status != OrderAftersale || got.Reissue {
		t.Fatalf("%+v", got)
	}
	alerts(1)
}

// ---------- the ways in which an account gets lost ----------

func TestEveryWayToLoseAnAccount(t *testing.T) {
	plain := QuotaSnapshot{}
	for _, tc := range []struct {
		name string
		mode string
		lose func(f *shopFixture, u, d, card string) error
		lost bool // the switch may replace the card
		held bool // otherwise the order waits for the administrator
	}{
		{"a computer is told that it is blocked", ClientLoginOn, func(f *shopFixture, u, d, card string) error {
			_, err := f.refuse(u, d, card, "blocked")
			return err
		}, false, true},
		{"a computer finds another plan", ClientLoginOn, func(f *shopFixture, u, d, card string) error {
			_, err := f.refuse(u, d, card, "plan")
			return err
		}, false, true},
		{"a password does not work any more", ClientLoginOn, func(f *shopFixture, u, d, card string) error {
			_, err := f.refuse(u, d, card, "password")
			return err
		}, false, false},
		{"the server asks with a computer's login", ClientLoginOn, func(f *shopFixture, u, d, card string) error {
			l, err := f.st.OwnLogins(card)
			if err == nil {
				err = f.st.LoginChecked(l[0], true, 0)
			}
			if err == nil {
				_, err = f.st.ConfirmFault(l[0], "plan")
			}
			return err
		}, true, true},
		{"the server asks with a login it has not seen working", ClientLoginOn, func(f *shopFixture, u, d, card string) error {
			l, err := f.st.OwnLogins(card)
			if err == nil {
				_, err = f.st.ConfirmFault(l[0], "plan")
			}
			return err
		}, false, true},
		{"the server finds another plan", ClientLoginOff, func(f *shopFixture, _, _, card string) error {
			_, err := f.st.SaveExclusiveQuota(loadExclusiveTest(f.t, f.st, card), "free", plain, "", true)
			return err
		}, true, true},
		{"the server is told that it is blocked", ClientLoginOff, func(f *shopFixture, _, _, card string) error {
			_, err := f.st.SaveExclusiveQuota(loadExclusiveTest(f.t, f.st, card), "", plain, NoteBlocked, true)
			return err
		}, true, true},
		{"the server's login stopped working", ClientLoginOff, func(f *shopFixture, _, _, card string) error {
			_, err := f.st.SaveExclusiveQuota(loadExclusiveTest(f.t, f.st, card), "", plain, "授权已失效，请重新授权", true)
			return err
		}, false, true},
	} {
		for _, on := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, on), func(t *testing.T) {
				f := newShop(t)
				f.signsIn(tc.mode)
				f.autoReissue(on, 5)
				u := f.user("alice", "")
				d := f.laptop(u)
				f.fund(u, 1000, 0)
				one := f.readyCard("one", "plus").ID
				o := f.buy(u, f.plus(1000), "")
				if tc.mode == ClientLoginOn {
					f.signIn(u, d, one, "a")
				}
				two := f.readyCard("two", "plus").ID
				f.now = f.now.Add(9*day + 3*time.Second)
				f.renewTokens()
				exclusiveOK(t, tc.lose(f, u, d, one))
				got := f.order(o.ID)
				switch {
				case tc.lost && on:
					f.is(o.ID, OrderActive, two, o.started, o.ends)
					if got.AutoReissues != 1 || loadExclusiveTest(t, f.st, one).Status == "assigned" {
						t.Fatalf("%+v", got)
					}
				case tc.held:
					if got.Status != OrderAftersale || got.CardID != one || got.paused != f.unix(0) || got.AutoReissues != 0 || loadExclusiveTest(t, f.st, two).TenantID != "" {
						t.Fatalf("%+v", got)
					}
				default:
					f.is(o.ID, OrderActive, one, o.started, o.ends)
				}
				// Hearing it again changes nothing.
				f.now = f.now.Add(time.Minute)
				_ = tc.lose(f, u, d, one)
				if again := f.order(o.ID); again != got {
					t.Fatalf("%+v\n%+v", got, again)
				}
			})
		}
	}
}

func TestHandoverIsNotASecondAccount(t *testing.T) {
	f, u, _, o, _ := renewed(t)
	auto := func() (on bool) {
		exclusiveOK(t, f.st.db.QueryRow(`SELECT exclusive_auto_switch FROM tenants WHERE id=?`, u).Scan(&on))
		return on
	}
	f.now = time.Unix(o.ends, 0).Add(-lead)
	f.readyCard("two", "plus")
	f.dispatch()
	if auto() {
		t.Fatal("switched on by a renewal")
	}
	// Really a second one, while the first two overlap.
	f.readyCard("three", "plus")
	f.buy(u, f.plus(1000), "")
	if !auto() {
		t.Fatal("two accounts, and the switch stays off")
	}
}

// The choice of another account is not undone by a renewal.
func TestRenewalLeavesOtherChoicesAlone(t *testing.T) {
	f, u, d, o, r := renewed(t)
	other := f.readyCard("other", "plus").ID
	f.buy(u, f.plus(1000), "")
	exclusiveOK(t, f.st.SetExclusiveAutoSwitch(u, false, "tenant"))
	exclusiveOK(t, f.st.SetExclusiveCurrent(u, d, other, "tenant"))
	f.now = time.Unix(o.ends, 0).Add(-lead)
	two := f.readyCard("two", "plus").ID
	f.dispatch()
	f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
	if f.current(d) != other {
		t.Fatal(f.current(d))
	}
}

// Where the owner signs in, the old account stays until that is done.
func TestRenewalWaitsForTheSignIn(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d := f.laptop(u)
	f.fund(u, 2000, 0)
	one := f.unseen("one", "plus")
	o := f.buy(u, f.plus(1000), "")
	f.signIn(u, d, one, "a")
	exclusiveOK(t, f.st.SetExclusiveCurrent(u, d, one, "device:"+d))
	r := f.buy(u, f.renewal(900), o.ID)
	f.now = time.Unix(o.ends, 0).Add(-lead)
	two := f.unseen("two", "plus")
	exclusiveOK(t, f.st.DispatchShop())
	f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
	if f.current(d) != one {
		t.Fatal("lost the old account before the new one works")
	}
	f.signIn(u, d, two, "b")
	exclusiveOK(t, f.st.SetExclusiveCurrent(u, d, two, "device:"+d))
	if f.current(d) != two {
		t.Fatal("not on the new account")
	}
}

func TestCardSaysThatItIsRenewed(t *testing.T) {
	f, _, _, o, r := renewed(t)
	shown := func(want bool) {
		t.Helper()
		if a := loadExclusiveTest(t, f.st, o.CardID); a.Renewed != want {
			t.Fatalf("%+v", a)
		}
	}
	shown(true)
	f.breakCard(o.CardID)
	shown(true)
	f.relogin(o.CardID)
	f.now = time.Unix(f.order(o.ID).ends, 0).Add(-lead)
	shown(false) // its turn has come, but there is no card
	f.now = f.now.Add(-time.Second)
	shown(true)
	exclusiveOK(t, f.st.CancelOrder(r.ID, "", "platform", ""))
	shown(false)
}

// A card whose login was revoked can be sold again like a new one.
func TestRestockAfterTheLoginWasRevoked(t *testing.T) {
	f, _, _, o, _ := renewed(t)
	f.signsIn(ClientLoginOn)
	f.lose(o.CardID, true)
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	did, err := f.st.EndServerLogin(o.CardID)
	if !did || err != nil {
		t.Fatal(did, err)
	}
	exclusiveOK(t, f.st.EditExclusive(o.CardID, ExclusiveEdit{Password: "another password"}, "platform"))
	if a := loadExclusiveTest(t, f.st, o.CardID); a.Status != "ready" || a.ServerLogin != "" || !a.CanAssign {
		t.Fatalf("%+v", a)
	}
}

// OpenAI can take its time. What it says then is about the account that was
// asked about, and about the sale it belonged to.
func TestLateAnswersAroundAHandover(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) {
			f, u, d, o, r := renewed(t)
			f.autoReissue(on, 5)
			f.now = time.Unix(o.ends, 0).Add(-lead)
			f.renewTokens()
			two := f.readyCard("two", "plus").ID
			spare := f.readyCard("spare", "plus").ID
			oldAsked := loadExclusiveTest(t, f.st, o.CardID)
			f.dispatch()
			newAsked := loadExclusiveTest(t, f.st, two)
			f.now = f.now.Add(time.Second)
			quota := QuotaSnapshot{HasPrimaryWindow: true, PrimaryWindowSeconds: 18000, PrimaryUsedPercent: 40, HasSecondaryWindow: true, SecondaryWindowSeconds: 604800}
			// The old account works for ten more minutes, and so do its readings:
			// one that was under way, and any later one.
			for _, a := range []ExclusiveCard{oldAsked, loadExclusiveTest(t, f.st, o.CardID)} {
				f.now = f.now.Add(time.Second)
				if done, err := f.st.SaveExclusiveQuota(a, "plus", quota, "", false); !done || err != nil {
					t.Fatal(done, err)
				}
			}
			if got := loadExclusiveTest(t, f.st, two); got.QuotaUpdatedAt != newAsked.QuotaUpdatedAt {
				t.Fatal("reading of the old account on the new one")
			}
			// It loses its subscription in the last minutes. Nobody is owed anything.
			_, err := f.st.SaveExclusiveQuota(oldAsked, "free", QuotaSnapshot{}, "", true)
			exclusiveOK(t, err)
			f.is(o.ID, OrderEnded, o.CardID, o.started, o.ends)
			f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
			if got := f.order(o.ID); got.AutoReissues != 0 || loadExclusiveTest(t, f.st, spare).TenantID != "" || f.current(d) != two {
				t.Fatalf("%+v", got)
			}
			// The same about the new account concerns the new order.
			_, err = f.st.SaveExclusiveQuota(newAsked, "free", QuotaSnapshot{}, "", true)
			exclusiveOK(t, err)
			if on {
				f.is(r.ID, OrderActive, spare, o.ends, o.ends+28*86400)
			} else if got := f.order(r.ID); got.Status != OrderAftersale || got.CardID != two {
				t.Fatalf("%+v", got)
			}
			if got := f.order(r.ID).AutoReissues; got != int64(boolToInt(on)) {
				t.Fatal(got)
			}
			f.wallet(u, 3400, 0)
		})
	}
}

// A verdict that arrives while the user is suspended holds the order as well,
// and counts once. The next account comes when the user is back.
func TestLostWhileSuspended(t *testing.T) {
	for _, problem := range []string{"", NoteBlocked} {
		t.Run(problem, func(t *testing.T) {
			f := newShop(t)
			f.signsIn(ClientLoginOn)
			f.autoReissue(true, 5)
			u := f.user("alice", "")
			d := f.laptop(u)
			f.fund(u, 1000, 0)
			one := f.readyCard("one", "plus").ID
			o := f.buy(u, f.plus(1000), "")
			f.signIn(u, d, one, "a")
			f.now = f.now.Add(5 * day)
			f.renewTokens()
			set := func(status string) {
				_, err := f.st.db.Exec(`UPDATE tenants SET status=? WHERE id=?`, status, u)
				exclusiveOK(t, err)
			}
			set("suspended")
			plan := map[bool]string{true: "free"}[problem == ""]
			asked := loadExclusiveTest(t, f.st, one)
			_, err := f.st.SaveExclusiveQuota(asked, plan, QuotaSnapshot{}, problem, true)
			exclusiveOK(t, err)
			paused := f.unix(0)
			f.now = f.now.Add(time.Hour)
			_, _ = f.st.SaveExclusiveQuota(asked, plan, QuotaSnapshot{}, problem, true)
			two := f.readyCard("two", "plus").ID
			f.dispatch()
			if got := f.order(o.ID); got.Status != OrderAftersale || !got.Reissue || got.AutoReissues != 1 || got.paused != paused {
				t.Fatalf("%+v", got)
			}
			if a := loadExclusiveTest(t, f.st, one); a.Fault == "" {
				t.Fatalf("%+v", a)
			}
			set("active")
			f.dispatch()
			f.is(o.ID, OrderActive, two, o.started, f.unix(0)+o.ends-paused)
			if got := f.order(o.ID).AutoReissues; got != 1 {
				t.Fatal(got)
			}
		})
	}
}
