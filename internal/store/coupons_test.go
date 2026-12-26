package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func (f *shopFixture) couponAdmin() CouponAdmin {
	f.t.Helper()
	v, err := f.st.Coupons()
	exclusiveOK(f.t, err)
	return v
}

func (f *shopFixture) openCoupons(open int64) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.OpenCoupons(open, f.couponAdmin().Version, "platform"))
}

// coupon gives one to a user and returns its number.
func (f *shopFixture) coupon(user string, amount, min, days int64, products ...string) string {
	f.t.Helper()
	idem := newIdem()
	exclusiveOK(f.t, f.st.GiveCoupons(CouponGift{Users: []string{user}, Amount: amount, Min: min, Days: days, Products: products}, idem, f.couponAdmin().Version, "platform"))
	ids, err := f.st.queryIDs(`SELECT id FROM coupons WHERE key GLOB ?`, "gift:"+idem+":*")
	exclusiveOK(f.t, err)
	return ids[0]
}

func (f *shopFixture) kind(in CouponInput) CouponKind {
	f.t.Helper()
	if in.Name == "" {
		in.Name = in.Way
	}
	exclusiveOK(f.t, f.st.AddCoupons(in, f.couponAdmin().Version, "platform"))
	list := f.couponAdmin().Kinds
	return list[slices.IndexFunc(list, func(k CouponKind) bool { return k.Active && k.Way == in.Way && k.Name == in.Name })]
}

// has lists the coupons of a user, the oldest first.
func (f *shopFixture) has(user string, want int) []coupon {
	f.t.Helper()
	list, err := couponsOf(f.st.db, user)
	exclusiveOK(f.t, err)
	slices.SortStableFunc(list, func(a, b coupon) int { return int(a.created - b.created) })
	if len(list) != want {
		f.t.Fatalf("%d coupons, want %d: %+v", len(list), want, list)
	}
	return list
}

func (f *shopFixture) couponState(user, id string) string {
	f.t.Helper()
	for _, c := range f.has(user, len(must(couponsOf(f.st.db, user)))) {
		if c.id == id {
			return c.view(f.unix(0)).State
		}
	}
	f.t.Fatal("no such coupon")
	return ""
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// using is a purchase with a coupon that takes off so much.
func (c Checkout) using(p Product, coupon string, off int64) Checkout {
	buy := *c.Buy
	buy.Coupon, buy.Price = coupon, p.Price-off
	c.Buy = &buy
	return c
}

func (w *crashWorld) couponIs(i int, state string) {
	w.t.Helper()
	if got := w.couponState(w.buyer.Tenant, w.coupons[i]); got != state {
		w.t.Fatalf("coupon %d is %s, want %s", i, got, state)
	}
}

// takeBack is the administrator, who asks again if the answer gets lost.
func (w *crashWorld) takeBack(id string) {
	w.t.Helper()
	for {
		v, err := w.st.Coupons()
		if err == nil {
			err = w.st.TakeCoupon(id, v.Version, "platform")
		}
		if w.after(err) {
			continue
		}
		if DenialCode(err) != "coupon_gone" {
			exclusiveOK(w.t, err)
		}
		return
	}
}

func TestQuoteWithACoupon(t *testing.T) {
	levels := []Level{{1, "新月", 100}, {2, "弦月", 300}, {3, "满月", 800}}
	for _, c := range []struct {
		name               string
		closed             bool // levels
		group              int64
		rank               int
		floor, amount      int64
		own, pay, off      int64
		kind, called, code string
	}{
		{name: "普通价", amount: 100, own: 1000, pay: 900, off: 100, called: "普通价"},
		{name: "会员价", rank: 3, amount: 100, own: 700, pay: 600, off: 100, kind: KindLevel, called: "满月价"},
		{name: "会员价没开放", closed: true, rank: 3, amount: 100, own: 1000, pay: 900, off: 100, called: "普通价"},
		{name: "组价", group: 800, amount: 100, own: 800, pay: 700, off: 100, kind: KindGroup, called: "老用户价"},
		{name: "组价高于普通价，没开放", closed: true, group: 1200, amount: 100, own: 1200, pay: 1100, off: 100, kind: KindGroup, called: "老用户价"},
		{name: "组价高于普通价，开放", group: 1200, amount: 100, own: 1000, pay: 900, off: 100, called: "原价"},
		{name: "组员按会员价", group: 1200, rank: 1, amount: 100, own: 900, pay: 800, off: 100, kind: KindLevel, called: "新月价"},
		{name: "最低成交价挡住一部分", floor: 950, amount: 100, own: 1000, pay: 950, off: 50, called: "普通价"},
		{name: "最低成交价不看会员开关", closed: true, floor: 950, amount: 100, own: 1000, pay: 950, off: 50, called: "普通价"},
		{name: "最低成交价全挡住", floor: 1000, amount: 100, code: "coupon_no_use"},
		{name: "最低成交价高于普通价", floor: 1500, amount: 100, code: "coupon_no_use"},
		{name: "组价已经低于最低成交价", group: 600, floor: 750, amount: 100, code: "coupon_no_use"},
		{name: "会员价到最低成交价为止", rank: 3, floor: 650, amount: 100, own: 700, pay: 650, off: 50, kind: KindLevel, called: "满月价"},
		{name: "券比价格大", amount: 5000, own: 1000, pay: 1, off: 999, called: "普通价"},
		{name: "券和价格一样", amount: 1000, own: 1000, pay: 1, off: 999, called: "普通价"},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := pricing{open: !c.closed, group: "pgr", groupName: "老用户", groupPrices: map[string]int64{}, levels: levels, rank: c.rank,
				levelPrices: map[string]memberPrices{"p": {900, 800, 700}}, floors: map[string]int64{"p": c.floor}}
			if c.group > 0 {
				v.groupPrices["p"] = c.group
			}
			p := Product{ID: "p", Price: 1000}
			q, err := v.quote(p, offer{coupon: &couponOffer{"cpn", "券", c.amount}})
			if c.code != "" {
				wantCode(t, err, c.code)
				return
			}
			exclusiveOK(t, err)
			if q.Own != c.own || q.Pay != c.pay || q.CouponOff != c.off || q.Kind != c.kind || q.CouponID != "cpn" || q.CouponName != "券" || v.ownName("p", q) != c.called {
				t.Fatalf("%+v %s", q, v.ownName("p", q))
			}
			plain, err := v.quote(p, offer{})
			exclusiveOK(t, err)
			if plain.Pay != q.Own || plain.Base != q.Base || plain.CouponID != "" {
				t.Fatalf("%+v without the coupon", plain)
			}
			_, err = v.quote(p, offer{gift: true, coupon: &couponOffer{"cpn", "券", c.amount}})
			wantCode(t, err, "offer_conflict")
		})
	}
}

// What the shop shows, what a look at the price says and what is charged are one
// number, for every mix of groups, levels, floors and coupons.
func TestCouponPricesAreOneNumber(t *testing.T) {
	for seed := range uint64(8) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			f := newShop(t)
			r := rand.New(rand.NewPCG(seed, 3))
			var products []Product
			for i := range 5 {
				products = append(products, f.product(Product{Name: string(rune('a' + i)), Effect: EffectManual, Price: 500 + r.Int64N(3000)}))
			}
			var users []string
			for i := range 6 {
				users = append(users, f.quickUser("user"+string(rune('a'+i))))
			}
			for i := range 2 {
				prices := map[string]int64{}
				for _, p := range products {
					if r.IntN(3) > 0 {
						prices[p.ID] = 1 + r.Int64N(4000)
					}
				}
				f.group("组"+string(rune('a'+i)), prices, users[i], users[i+2])
			}
			for _, p := range products {
				low := 1 + r.Int64N(p.Price)
				f.levelPrices(p, r.Int64N(low+1), p.Price, max(low, p.Price/2), low)
			}
			for i, u := range users {
				f.give(u, i%4)
			}
			if seed%2 == 0 {
				f.openLevels(FeatureOn)
			}
			f.openCoupons(FeatureOn)
			used := 0
			for _, u := range users {
				for range 4 {
					var only []string
					if r.IntN(2) == 0 {
						only = []string{products[r.IntN(5)].ID, products[r.IntN(5)].ID}
					}
					f.coupon(u, 1+r.Int64N(2000), r.Int64N(2)*r.Int64N(2500), 14, only...)
				}
				plain := map[string]int64{}
				for _, p := range must(f.st.Shop(u)).Products {
					plain[p.ID] = p.Price
				}
				for range 3 {
					shop, err := f.st.Shop(u)
					exclusiveOK(t, err)
					p := shop.Products[r.IntN(len(shop.Products))]
					if p.Price != plain[p.ID] {
						t.Fatal("coupons have changed the price itself")
					}
					for _, c := range shop.Coupons {
						i := slices.IndexFunc(p.Coupons, func(x CouponFit) bool { return x.ID == c.ID })
						q, err := f.st.QuoteCoupon(u, p.ID, c.ID)
						if i < 0 {
							if code := DenialCode(err); !strings.HasPrefix(code, "coupon_") {
								t.Fatal("not offered, but", q, err)
							}
							continue
						}
						fit := p.Coupons[i]
						exclusiveOK(t, err)
						if (CouponPrice{p.Price, fit.Off, fit.Price}) != q || fit.Off <= 0 || fit.Off > c.Amount || p.Price-fit.Off != fit.Price || p.OwnName == "" {
							t.Fatalf("%+v %+v %+v", p, fit, q)
						}
					}
					if len(p.Coupons) == 0 {
						continue
					}
					if !slices.IsSortedFunc(p.Coupons, func(a, b CouponFit) int { return int(b.Off - a.Off) }) {
						t.Fatal("not the best one first", p.Coupons)
					}
					fit := p.Coupons[r.IntN(len(p.Coupons))]
					f.fund(u, fit.Price, 0)
					for _, wrong := range []int64{fit.Price + 1, fit.Price - 1, p.Price} {
						_, err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: wrong, Coupon: fit.ID, Idem: newIdem()})
						wantCode(t, err, "price_changed")
					}
					o, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: fit.Price, Coupon: fit.ID, Idem: newIdem()})
					exclusiveOK(t, err)
					f.wallet(u, 0, 0)
					quote := f.quoteFor(o.ID)
					if o.Cash != fit.Price || quote.Pay != fit.Price || quote.CouponID != fit.ID || quote.CouponOff != fit.Off || f.listed(o.ID).CouponOff != fit.Off {
						t.Fatalf("%+v %+v", o, quote)
					}
					used++
				}
			}
			if used == 0 {
				t.Fatal("no coupon was used, so this proves nothing")
			}
		})
	}
}

// Without a coupon and while they are closed, nothing at all is different.
func TestClosedCouponsChangeNothing(t *testing.T) {
	f := newShop(t)
	now := f.now
	u, insider := f.quickUser("alice"), f.quickUser("bob")
	_, err := f.st.db.Exec(`UPDATE tenants SET insider=1 WHERE id=?`, insider)
	exclusiveOK(t, err)
	f.readyCard("one", "plus")
	f.readyCard("two", "plus")
	p, manual, renewal := f.plus(10000), f.product(Product{Effect: EffectManual, Price: 3000}), f.renewal(9000)
	f.fund(u, 100000, 0)
	page := func(u string) string {
		t.Helper()
		v, err := f.st.Shop(u)
		exclusiveOK(t, err)
		raw, err := json.Marshal(v)
		exclusiveOK(t, err)
		return string(raw)
	}
	before, theirs := page(u), page(insider)
	f.levelPrices(p, 9500, 0, 0, 0) // counts for coupons, not for a plain price
	f.openCoupons(FeatureOn)
	for _, way := range []CouponInput{{Way: CouponByCode, Code: "NEWYEAR", Total: 10, PerUser: 1}, {Way: CouponForSignup}, {Way: CouponForLapse, After: 3, Again: 90}, {Way: CouponForDays, Every: 10}} {
		way.Amount, way.Days = 1000, 14
		f.kind(way)
	}
	id := f.coupon(u, 1000, 0, 100)
	if page(u) == before {
		t.Fatal("open coupons are not there, so this proves nothing")
	}
	f.openCoupons(FeatureInsiders)
	if page(u) != before || page(insider) == theirs {
		t.Fatal("coupons for insiders are not only for them")
	}
	f.openCoupons(FeatureOff)
	if page(u) != before || page(insider) != theirs {
		t.Fatalf("the shop is not the same\n%s\n%s", before, page(u))
	}
	for _, price := range []int64{9500, 9000, 10000} {
		_, err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: price, Coupon: id, Idem: newIdem()})
		wantCode(t, err, "coupon_gone")
	}
	_, err = f.st.QuoteCoupon(u, p.ID, id)
	wantCode(t, err, "coupon_gone")
	_, err = f.st.LookCoupon(u, "NEWYEAR")
	wantCode(t, err, "code_unknown")
	_, err = f.st.ClaimCoupon(u, "NEWYEAR", newIdem())
	wantCode(t, err, "code_unknown")
	o := f.buy(u, p, "")
	f.wallet(u, 90000, 0)
	if raw, _ := json.Marshal(f.listed(o.ID)); strings.Contains(string(raw), "coupon") {
		t.Fatal(string(raw))
	}
	f.buy(u, manual, "")
	r := f.buy(u, renewal, o.ID)
	exclusiveOK(t, f.st.CancelOrder(r.ID, u, "tenant:"+u, ""))
	f.wallet(u, 87000, 0)
	f.has(f.user("carol", ""), 0)
	for f.now = now; f.now.Before(now.Add(40 * 24 * time.Hour)); f.now = f.now.Add(24 * time.Hour) {
		exclusiveOK(t, f.st.ShopPass())
	}
	f.has(u, 1)
	f.has(insider, 0)
	wantCode(t, f.st.GiveCoupons(CouponGift{Users: []string{u}, Amount: 100, Days: 1}, "again", f.couponAdmin().Version, "platform"), "coupons_closed")
}

func TestOneCouponBuysOnce(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	p := f.product(Product{Effect: EffectManual, Price: 1000})
	f.fund(u, 100000, 0)
	f.openCoupons(FeatureOn)
	id := f.coupon(u, 300, 0, 14)
	var wg sync.WaitGroup
	var placed, refused atomic.Int32
	for range 20 {
		wg.Go(func() {
			_, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: 700, Coupon: id, Idem: newIdem()})
			switch DenialCode(err) {
			case "coupon_used":
				refused.Add(1)
			case "":
				if err == nil {
					placed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if placed.Load() != 1 || refused.Load() != 19 {
		t.Fatal(placed.Load(), refused.Load())
	}
	f.wallet(u, 99300, 0)
	f.orders(u, 1)
	// The same request twenty times is one order, and the coupon is no reason to refuse it.
	id = f.coupon(u, 300, 0, 14)
	in := OrderRequest{ProductID: p.ID, Price: 700, Coupon: id, Idem: newIdem()}
	for range 20 {
		wg.Go(func() {
			if _, err := f.st.PlaceOrder(u, in); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	f.wallet(u, 98600, 0)
	f.orders(u, 2)
	in.Coupon = ""
	_, err := f.st.PlaceOrder(u, in)
	wantCode(t, err, "order_reused")
	// Nobody else can use it.
	other, theirs := f.quickUser("bob"), f.coupon(u, 300, 0, 14)
	f.fund(other, 1000, 0)
	_, err = f.st.PlaceOrder(other, OrderRequest{ProductID: p.ID, Price: 700, Coupon: theirs, Idem: newIdem()})
	wantCode(t, err, "coupon_gone")
}

func TestCouponWithAnOpenPayment(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	web := Buyer{Tenant: u}
	f.readyCard("one", "plus")
	a, b := f.plus(10000), f.product(Product{Effect: EffectManual, Price: 3000})
	f.openCoupons(FeatureOn)
	id := f.coupon(u, 1000, 0, 14)
	first := f.mustCheckout(web, Checkout{Amount: 9000}.with(a, "").using(a, id, 1000)).Topup
	if first.Purchase.Coupon != id || first.Purchase.Price != 9000 {
		t.Fatalf("%+v", first.Purchase)
	}
	// Asking for the same again goes on with it, also after a new page.
	if again := f.mustCheckout(web, Checkout{Amount: 9000}.with(a, "").using(a, id, 1000)).Topup; again.No != first.No {
		t.Fatal("another payment for the same")
	}
	// It is still offered: whoever closes the payment page can use it elsewhere.
	shop := must(f.st.Shop(u))
	if shop.Coupons[0].State != CouponOpen || len(shop.Products[1].Coupons) != 1 {
		t.Fatalf("%+v", shop)
	}
	f.fund(u, 2000, 0)
	c := Checkout{}.with(b, "").using(b, id, 1000)
	_, err := f.checkout(web, c)
	var open *OpenPaymentError
	if !errors.As(err, &open) || open.No != first.No {
		t.Fatal("nobody asked about the payment that has the coupon:", err)
	}
	f.wallet(u, 2000, 0)
	if f.purchase(*first).Status != PurchaseWaiting {
		t.Fatal("it has ended before anybody was asked")
	}
	c.ask(open)
	v, err := f.checkout(web, c)
	exclusiveOK(t, err)
	f.wallet(u, 0, 0)
	if p := f.purchase(*first); p.Status != PurchaseFailed || p.Reason != "优惠券已用在别的订单" {
		t.Fatalf("%+v", p)
	}
	f.arrive(*first) // paid after all: the money is there, the coupon is not used twice
	f.wallet(u, 9000, 0)
	f.orders(u, 1)

	// Another product with the money that is there leaves other payments alone.
	exclusiveOK(t, f.st.CancelOrder(v.Order.ID, u, "tenant:"+u, ""))
	f.wallet(u, 11000, 0)
	other := f.coupon(u, 500, 0, 14)
	held := f.mustCheckout(web, Checkout{Amount: 100}.with(f.product(Product{Name: "贵", Effect: EffectManual, Price: 12100}), "").using(Product{Price: 12100}, id, 1000)).Topup
	f.mustCheckout(web, Checkout{}.with(b, "").using(b, other, 500))
	if f.purchase(*held).Status != PurchaseWaiting {
		t.Fatal("a payment with another coupon has ended")
	}
	// Paid, but its order could not be placed yet: the coupon belongs to it.
	_, err = f.st.creditTopup(Payment{No: held.No, Provider: "zpay", ProviderNo: "Z" + held.No, Amount: held.Amount}, false)
	exclusiveOK(t, err)
	_, err = f.checkout(web, Checkout{}.with(b, "").using(b, id, 1000))
	wantCode(t, err, "purchase_waiting")
}

func TestTwoPaymentsMakeRoomForOne(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	web := Buyer{Tenant: u}
	a, b := f.product(Product{Name: "a", Effect: EffectManual, Price: 2000}), f.product(Product{Name: "b", Effect: EffectManual, Price: 3000})
	f.openCoupons(FeatureOn)
	one, two := f.coupon(u, 500, 0, 14), f.coupon(u, 800, 0, 14)
	first := f.mustCheckout(web, Checkout{Amount: 1500}.with(a, "").using(a, one, 500)).Topup
	second := f.mustCheckout(web, Checkout{Amount: 2200}.with(b, "").using(b, two, 800)).Topup
	c := Checkout{Amount: 1200}.with(a, "").using(a, two, 800)
	asked := []string{}
	for {
		v, err := f.checkout(web, c)
		var open *OpenPaymentError
		if errors.As(err, &open) {
			asked = append(asked, open.No)
			c.ask(open)
			if len(asked) > 2 {
				t.Fatal("asks forever", asked)
			}
			continue
		}
		exclusiveOK(t, err)
		if !slices.Equal(asked, []string{first.No, second.No}) || v.Topup.Purchase.Coupon != two {
			t.Fatal(asked, v)
		}
		break
	}
	for _, old := range []*Topup{first, second} {
		if f.purchase(*old).Status != PurchaseFailed {
			t.Fatal("still open")
		}
	}
	if f.couponState(u, one) != CouponOpen {
		t.Fatal("a coupon did not come back")
	}
}

func TestPaymentKeepsItsCoupon(t *testing.T) {
	type world struct {
		*shopFixture
		u, id string
		p     Product
	}
	taken := func(w *world) { exclusiveOK(w.t, w.st.TakeCoupon(w.id, w.couponAdmin().Version, "platform")) }
	for _, c := range []struct {
		name   string
		change func(*world)
		fails  string
		state  string
	}{
		{"没变", func(*world) {}, "", CouponUsed},
		{"券过期", func(w *world) { exclusiveOK(w.t, w.shopFixture.exec(`UPDATE coupons SET expires_at=?`, w.unix(0))) }, "", CouponUsed},
		{"券收回", taken, "", CouponUsed},
		{"关闭优惠券", func(w *world) { w.openCoupons(FeatureOff) }, "", CouponUsed},
		{"设最低成交价", func(w *world) { w.levelPrices(w.p, 10000, 0, 0, 0) }, "", CouponUsed},
		{"改普通价", func(w *world) { w.reprice(w.p, 11000) }, "商品价格已更新", CouponOpen},
		{"改普通价，组价不变", func(w *world) {
			w.group("老用户", map[string]int64{w.p.ID: 10000}, w.u)
			w.reprice(w.p, 11000)
			taken(w)
		}, "", CouponUsed},
		{"改名", func(w *world) {
			p := w.p
			p.Name = "另一件"
			_, err := w.st.SaveProduct(p, false, "platform")
			exclusiveOK(w.t, err)
		}, "商品有变动", CouponOpen},
		{"下架", func(w *world) {
			p := w.p
			p.Listed = false
			_, err := w.st.SaveProduct(p, false, "platform")
			exclusiveOK(w.t, err)
		}, "已下架", CouponOpen},
		{"停用用户", func(w *world) { w.setStatus(w.u, "suspended") }, "账号已停用", CouponOpen},
		{"40 分钟以后才付", func(w *world) { w.now = w.now.Add(41 * time.Minute) }, "付款到账太晚", CouponOpen},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newShop(t)
			w := &world{shopFixture: f, u: f.quickUser("alice"), p: f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})}
			f.openCoupons(FeatureOn)
			w.id = f.coupon(w.u, 1000, 0, 14)
			top := f.mustCheckout(Buyer{Tenant: w.u}, Checkout{Amount: 9000}.with(w.p, "").using(w.p, w.id, 1000)).Topup
			c.change(w)
			f.arrive(*top)
			exclusiveOK(t, f.st.SettlePurchases())
			got := f.purchase(*top)
			if c.fails == "" {
				if got.Status != PurchasePlaced {
					t.Fatalf("%+v", got)
				}
				f.wallet(w.u, 0, 0)
				if o := f.orders(w.u, 1)[0]; o.Cash != 9000 || o.CouponOff != 1000 {
					t.Fatalf("%+v", o)
				}
			} else {
				if got.Status != PurchaseFailed || !strings.Contains(got.Reason, c.fails) {
					t.Fatalf("%+v", got)
				}
				f.wallet(w.u, 9000, 0)
				f.orders(w.u, 0)
			}
			if state := f.couponState(w.u, w.id); state != c.state {
				t.Fatal("the coupon is", state)
			}
		})
	}
}

func (f *shopFixture) exec(query string, args ...any) error {
	_, err := f.st.db.Exec(query, args...)
	return err
}

// A renewal that was paid keeps its price however late the money arrives.
func TestRenewalPaidLateKeepsItsCoupon(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	f.readyCard("one", "plus")
	p, r := f.plus(10000), f.renewal(9000)
	f.fund(u, 10000, 0)
	o := f.buy(u, p, "")
	f.openCoupons(FeatureOn)
	id := f.coupon(u, 800, 0, 3)
	top := f.mustCheckout(Buyer{Tenant: u}, Checkout{Amount: 8200}.with(r, o.ID).using(r, id, 800)).Topup
	f.now = f.now.Add(5 * 24 * time.Hour)
	f.discontinue(r)
	f.arrive(*top)
	if got := f.purchase(*top); got.Status != PurchasePlaced {
		t.Fatalf("%+v", got)
	}
	f.wallet(u, 0, 0)
	if state := f.couponState(u, id); state != CouponUsed {
		t.Fatal(state)
	}
	// It ran for less than a day before its payment was opened. That is what is left.
	renewal := f.orders(u, 2)[0]
	left := f.has(u, 1)[0].expires - f.unix(-5*24*time.Hour)
	exclusiveOK(t, f.st.CancelOrder(renewal.ID, u, "tenant:"+u, ""))
	if c := f.has(u, 1)[0]; c.expires != f.unix(0)+left || c.used != 0 {
		t.Fatalf("%+v, want %d s", c, left)
	}
}

func TestExpiryAtTheMomentOfPaying(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	p := f.product(Product{Effect: EffectManual, Price: 1000})
	f.fund(u, 5000, 0)
	f.openCoupons(FeatureOn)
	id := f.coupon(u, 300, 0, 1)
	end := time.Unix(f.has(u, 1)[0].expires, 0)
	if at := end.UTC().Add(8 * time.Hour); at.Hour() != 0 || at.Minute() != 0 || end.Sub(f.now) < 24*time.Hour || end.Sub(f.now) >= 48*time.Hour {
		t.Fatal("a coupon is good until the end of a day:", end)
	}
	buy := func() error {
		_, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: 700, Coupon: id, Idem: newIdem()})
		return err
	}
	f.now = end
	wantCode(t, buy(), "coupon_expired")
	f.wallet(u, 5000, 0)
	if v := must(f.st.Shop(u)); v.Coupons[0].State != CouponExpired || v.Products[0].Coupons != nil {
		t.Fatalf("%+v", v)
	}
	f.now = end.Add(-time.Second)
	exclusiveOK(t, buy())
	f.now = end.Add(29 * 24 * time.Hour)
	if n := len(must(f.st.Shop(u)).Coupons); n != 1 {
		t.Fatal(n)
	}
	f.now = end.Add(31 * 24 * time.Hour)
	if n := len(must(f.st.Shop(u)).Coupons); n != 0 {
		t.Fatal("listed forever")
	}
}

// Money, coupon, rebate and what counts for a level all follow what was paid.
func TestCancelAndRefundWithACoupon(t *testing.T) {
	f := newShop(t)
	inviter := f.quickUser("bob")
	u := f.quickUser("alice")
	exclusiveOK(t, f.exec(`UPDATE tenants SET invited_by=? WHERE id=?`, inviter, u))
	p, r := f.plus(10000), f.renewal(9000)
	f.openCoupons(FeatureOn)
	a, b := f.coupon(u, 1000, 0, 14), f.coupon(u, 1000, 0, 14)
	f.fund(u, 6000, 3000)
	ends := f.has(u, 2)[0].expires

	order := func(p Product, parent, coupon string, off int64) Order {
		t.Helper()
		o, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, ParentID: parent, Price: p.Price - off, Coupon: coupon, Idem: newIdem()})
		exclusiveOK(t, err)
		return o
	}
	// Nothing in stock: it waits for three days, then the user has had enough.
	o := order(p, "", a, 1000)
	f.wallet(u, 0, 0)
	f.now = f.now.Add(3 * 24 * time.Hour)
	exclusiveOK(t, f.st.CancelOrder(o.ID, u, "tenant:"+u, ""))
	exclusiveOK(t, f.st.CancelOrder(o.ID, u, "tenant:"+u, "")) // twice
	f.wallet(u, 6000, 3000)
	if got := f.has(u, 2); got[0].expires+got[1].expires != 2*ends+3*86400 {
		t.Fatal("the time in the queue counted", got)
	}
	// Cancelled at once, the end of the day stays the end of the day.
	end := int64(0)
	exclusiveOK(t, f.st.db.QueryRow(`SELECT expires_at FROM coupons WHERE id=?`, b).Scan(&end))
	o = order(p, "", b, 1000)
	f.now = f.now.Add(59 * time.Minute)
	exclusiveOK(t, f.st.CancelOrder(o.ID, u, "tenant:"+u, ""))
	var same bool
	exclusiveOK(t, f.st.db.QueryRow(`SELECT expires_at=? FROM coupons WHERE id=?`, end, b).Scan(&same))
	if !same {
		t.Fatal("an odd time")
	}
	// But its last minutes are its last minutes.
	exclusiveOK(t, f.exec(`UPDATE coupons SET expires_at=? WHERE id=?`, f.unix(10*time.Minute), b))
	o = order(p, "", b, 1000)
	f.now = f.now.Add(30 * time.Minute)
	exclusiveOK(t, f.st.CancelOrder(o.ID, u, "tenant:"+u, ""))
	exclusiveOK(t, f.st.db.QueryRow(`SELECT expires_at=? FROM coupons WHERE id=?`, f.unix(10*time.Minute), b).Scan(&same))
	if !same {
		t.Fatal("nothing left of ten minutes")
	}
	exclusiveOK(t, f.exec(`UPDATE coupons SET expires_at=? WHERE id=?`, ends+3*86400, b))
	// The administrator cancels one that was used in its last hour.
	exclusiveOK(t, f.exec(`UPDATE coupons SET expires_at=? WHERE id=?`, f.unix(time.Hour), a))
	o = order(p, "", a, 1000)
	exclusiveOK(t, f.st.CancelOrder(o.ID, "", "platform", "没货"))
	if state := f.couponState(u, a); state != CouponOpen {
		t.Fatal(state)
	}
	exclusiveOK(t, f.st.db.QueryRow(`SELECT expires_at FROM coupons WHERE id=?`, a).Scan(&end))
	if end != f.unix(7*24*time.Hour) {
		t.Fatal(end)
	}

	f.readyCard("one", "plus")
	f.fund(u, 8000, 0)
	o = order(p, "", a, 1000)
	f.spent(u, 6000, 0) // 90.00, of which 30.00 from rebates
	renewal := order(r, o.ID, b, 1000)
	f.wallet(u, 0, 0)
	var rebate int64
	exclusiveOK(t, f.st.db.QueryRow(`SELECT amount FROM rebates WHERE order_id=?`, o.ID).Scan(&rebate))
	if rebate != 600 {
		t.Fatal(rebate)
	}
	f.now = f.now.Add(14 * 24 * time.Hour)
	q, err := f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	if q.Cash != 3000+8000 || q.Bonus != 1500 {
		t.Fatalf("%+v", q)
	}
	f.wallet(u, 11000, 1500)
	f.spent(u, 3000, 0)
	if f.couponState(u, a) != CouponUsed || f.couponState(u, b) != CouponOpen {
		t.Fatal("the coupon of the order that was delivered stays, that of the renewal comes back")
	}
	if f.order(renewal.ID).Status != OrderCancelled {
		t.Fatal("the renewal goes on")
	}
	sum := f.couponAdmin().Sum
	if sum.Issued != 2 || sum.Used != 1 || sum.Usable != 1 || sum.Off != 1000 || sum.Paid != 4500 {
		t.Fatalf("%+v", sum)
	}
}

func TestWelcomeCoupon(t *testing.T) {
	f := newShop(t)
	f.has(f.user("before", ""), 0)
	f.openCoupons(FeatureOn)
	f.has(f.user("without", ""), 0)
	k := f.kind(CouponInput{Way: CouponForSignup, Name: "新人券", Amount: 500, Min: 5000, Days: 35})
	u := f.user("alice", "")
	c := f.has(u, 1)[0]
	if c.name != "新人券" || c.amount != 500 || c.min != 5000 || c.expires != couponEnd(f.unix(0), 35) {
		t.Fatalf("%+v", c)
	}
	if v := must(f.st.Shop(u)).Coupons[0]; v.Tell != "" {
		t.Fatal("announced", v)
	}
	// Signing up with a computer is the same. A signup that fails leaves nothing.
	code, err := f.st.CreateInvite(InviteInput{}, "platform")
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.setClientShop(ClientShopOn))
	in := RegisterInput{Username: "bob", Password: "correct horse bob", Invite: code}
	idem := newIdem()
	if err = f.st.register(in, func(*sql.Tx, string) error { return errInjected }); !errors.Is(err, errInjected) {
		t.Fatal(err)
	}
	if n := f.couponAdmin().Kinds[0].Issued; n != 1 {
		t.Fatal(n)
	}
	v, err := f.st.RegisterComputer(in, idem, NewComputer{Name: "Mac", OS: "darwin", Arch: "arm64", Hostname: "h"})
	exclusiveOK(t, err)
	_, err = f.st.ResumeRegistration(in, idem)
	exclusiveOK(t, err)
	f.has(v.Device.TenantID, 1)
	exclusiveOK(t, f.st.StopCoupons(k.ID, false, f.couponAdmin().Version, "platform"))
	f.has(f.user("after", ""), 0)
	f.openCoupons(FeatureInsiders)
	f.kind(CouponInput{Way: CouponForSignup, Name: "新人券", Amount: 500, Days: 35})
	f.has(f.user("outside", ""), 0)
}

func TestLapsedCoupon(t *testing.T) {
	const day = 24 * time.Hour
	type world struct {
		*shopFixture
		p Product
	}
	start := func(t *testing.T) *world {
		f := newShop(t)
		w := &world{f, f.plus(10000)}
		for i := range 4 {
			f.readyCard(fmt.Sprint("card", i), "plus")
		}
		return w
	}
	served := func(w *world, name string) string {
		w.t.Helper()
		u := w.quickUser(name)
		w.fund(u, 30000, 0)
		w.renewTokens()
		w.buy(u, w.p, "")
		return u
	}
	activity := func(w *world) {
		w.kind(CouponInput{Way: CouponForLapse, Amount: 800, Min: 5000, Days: 14, After: 3, Again: 90})
	}
	pass := func(w *world, to time.Duration) {
		w.t.Helper()
		w.now = w.now.Add(to)
		w.renewTokens()
		exclusiveOK(w.t, w.st.ShopPass())
		exclusiveOK(w.t, w.st.ShopPass())
	}
	t.Run("三天整", func(t *testing.T) {
		w := start(t)
		w.openCoupons(FeatureOn)
		activity(w)
		u := served(w, "alice")
		pass(w, 28*day)
		pass(w, 3*day-time.Second)
		w.has(u, 0)
		pass(w, time.Second)
		if c := w.has(u, 1)[0]; c.amount != 800 || c.told != 0 {
			t.Fatalf("%+v", c)
		}
		if v := must(w.st.Shop(u)).Coupons[0]; v.Tell != "new" {
			t.Fatalf("%+v", v)
		}
		pass(w, day)
		w.has(u, 1)
		// Buying again and leaving again within 90 days gives no second one.
		w.buy(u, w.p, "")
		pass(w, 28*day)
		pass(w, 3*day)
		w.has(u, 1)
		w.buy(u, w.p, "")
		pass(w, 28*day)
		pass(w, 3*day)
		if d := w.unix(0) - w.has(u, len(must(couponsOf(w.st.db, u))))[0].created; d < 60*86400 {
			t.Fatal(d)
		}
	})
	t.Run("买了新单", func(t *testing.T) {
		w := start(t)
		w.openCoupons(FeatureOn)
		activity(w)
		u, back := served(w, "alice"), served(w, "bob")
		pass(w, 28*day)
		pass(w, 2*day)
		o := w.buy(back, w.p, "")
		pass(w, day)
		w.has(u, 1)
		w.has(back, 0)
		_, err := w.st.RefundOrder(o.ID, "", "platform")
		exclusiveOK(t, err)
		pass(w, day)
		w.has(back, 0) // had their money back
	})
	t.Run("续费和手动分配的不算", func(t *testing.T) {
		w := start(t)
		w.openCoupons(FeatureOn)
		activity(w)
		renewed, given := served(w, "alice"), served(w, "bob")
		w.buy(renewed, w.renewal(9000), w.orders(renewed, 1)[0].ID)
		pass(w, 28*day)
		w.dispatch()
		exclusiveOK(t, w.shopFixture.exec(`UPDATE exclusive_accounts SET tenant_id=?,ends_at=? WHERE id=(SELECT id FROM exclusive_accounts WHERE tenant_id IS NULL LIMIT 1)`, given, w.unix(10*day)))
		pass(w, 3*day)
		w.has(renewed, 0)
		w.has(given, 0)
	})
	t.Run("打开以前到期的不补", func(t *testing.T) {
		w := start(t)
		u := served(w, "alice")
		w.now = w.now.Add(2 * day)
		late := served(w, "bob")
		pass(w, 27*day) // one is over, the other is not
		w.openCoupons(FeatureOn)
		activity(w)
		pass(w, 2*day)
		pass(w, 2*day)
		w.has(u, 0)
		w.has(late, 1)
	})
	t.Run("先建活动后开放", func(t *testing.T) {
		w := start(t)
		activity(w)
		u := served(w, "alice")
		pass(w, 28*day)
		pass(w, day)
		w.openCoupons(FeatureInsiders)
		w.openCoupons(FeatureOn)
		pass(w, 2*day)
		pass(w, day)
		w.has(u, 0)
	})
	t.Run("内测先开", func(t *testing.T) {
		w := start(t)
		activity(w)
		w.openCoupons(FeatureInsiders)
		u, insider := served(w, "alice"), served(w, "bob")
		markInsider(t, w.st, insider, true)
		pass(w, 28*day)
		pass(w, day)
		w.openCoupons(FeatureOn)
		pass(w, 2*day)
		w.has(u, 0) // it ended before coupons were open to this user
		w.has(insider, 1)
	})
	t.Run("中途成为内测用户", func(t *testing.T) {
		w := start(t)
		activity(w)
		w.openCoupons(FeatureInsiders)
		before, after := served(w, "alice"), served(w, "bob")
		pass(w, 28*day-time.Hour)
		markInsider(t, w.st, after, true)
		pass(w, day)
		markInsider(t, w.st, before, true) // the service had ended by then
		pass(w, 2*day+time.Hour)
		w.has(before, 0)
		w.has(after, 1)
	})
	t.Run("对所有人开放以后才成为内测用户", func(t *testing.T) {
		w := start(t)
		activity(w)
		w.openCoupons(FeatureOn)
		u := served(w, "alice")
		pass(w, 28*day)
		pass(w, day)
		markInsider(t, w.st, u, true) // which gives nothing new
		pass(w, 2*day)
		w.has(u, 1)
	})
	t.Run("不知道什么时候成为内测用户", func(t *testing.T) {
		for _, open := range []int64{FeatureInsiders, FeatureOn} {
			w := start(t)
			activity(w)
			w.openCoupons(open)
			u := served(w, "alice")
			markInsider(t, w.st, u, true)
			exclusiveOK(t, w.shopFixture.exec(`DELETE FROM audit_logs WHERE action='tenant.insider'`))
			pass(w, 28*day)
			pass(w, 3*day)
			pass(w, day)
			w.has(u, int(open-FeatureInsiders)) // everybody has one, insider or not
		}
	})
	t.Run("改天数", func(t *testing.T) {
		for _, c := range []struct {
			name                 string
			amount, after, again int64
			want                 int
		}{
			{"只改面额", 900, 3, 90, 1}, {"已经超过新天数的不补", 800, 1, 90, 0}, {"以后才到新天数", 800, 4, 90, 1}, {"改间隔", 800, 3, 30, 1},
		} {
			w := start(t)
			w.openCoupons(FeatureOn)
			activity(w)
			u := served(w, "alice")
			pass(w, 28*day)
			pass(w, 2*day)
			v := w.couponAdmin()
			exclusiveOK(t, w.st.ChangeCoupons(v.Kinds[0].ID, CouponInput{Name: "x", Amount: c.amount, Min: 5000, Days: 14, After: c.after, Again: c.again}, v.Version, "platform"))
			for range 5 {
				pass(w, day/2)
			}
			if got := w.has(u, c.want); c.want == 1 && got[0].amount != c.amount {
				t.Fatalf("%s: %+v", c.name, got)
			}
		}
	})
	t.Run("停用的用户", func(t *testing.T) {
		w := start(t)
		w.openCoupons(FeatureOn)
		activity(w)
		u := served(w, "alice")
		w.setStatus(u, "suspended")
		pass(w, 28*day)
		pass(w, 3*day)
		pass(w, 3*day)
		w.setStatus(u, "active")
		pass(w, day)
		w.has(u, 0)
	})
	t.Run("停用活动以后", func(t *testing.T) {
		w := start(t)
		w.openCoupons(FeatureOn)
		activity(w)
		u := served(w, "alice")
		pass(w, 28*day)
		exclusiveOK(t, w.st.StopCoupons(w.couponAdmin().Kinds[0].ID, false, w.couponAdmin().Version, "platform"))
		pass(w, 3*day)
		w.has(u, 0)
	})
}

func TestMilestones(t *testing.T) {
	const d = 86400
	run := func(from, to int64) service {
		return service{status: OrderEnded, started: from * d, ends: to * d, closed: to * d}
	}
	// paused is an order whose clock stands still and goes on at these days in turn.
	paused := func(o service, days ...int64) service {
		for i, at := range days {
			o.turns = append(o.turns, turn{at * d, i%2 == 1})
		}
		return o
	}
	for _, c := range []struct {
		name   string
		orders []service
		now    int64
		want   []int64
	}{
		{"没买过", nil, 500, nil},
		{"差一天", []service{run(1, 100)}, 500, nil},
		{"刚好", []service{run(1, 101)}, 500, []int64{101}},
		{"还没到", []service{{status: OrderActive, started: 1 * d, ends: 150 * d}}, 100, nil},
		{"正好这一刻", []service{{status: OrderActive, started: 1 * d, ends: 150 * d}}, 101, []int64{101}},
		{"中间断过", []service{run(1, 51), run(61, 121)}, 500, []int64{111}},
		{"两个账号同一天只算一次", []service{run(1, 51), run(1, 51), run(11, 41), run(41, 91)}, 500, nil},
		{"两次", []service{run(1, 151), run(151, 251)}, 500, []int64{101, 201}},
		{"没交付的不算", []service{{status: OrderQueued}, {status: OrderCancelled}}, 500, nil},
		{"退款以后不算", []service{{status: OrderRefunded, started: 1 * d, ends: 200 * d, closed: 100 * d}}, 500, nil},
		{"售后暂停时不走", []service{paused(service{status: OrderAftersale, started: 1 * d, ends: 200 * d}, 100)}, 500, nil},
		{"暂停过的时间不算", []service{paused(run(1, 131), 51, 61)}, 500, []int64{111}},
		{"暂停两次", []service{paused(run(1, 131), 51, 61, 71, 81)}, 500, []int64{121}},
		{"暂停期间不发", []service{paused(run(1, 131), 51, 105)}, 104, nil},
		{"暂停期间另一个账号在用", []service{paused(run(1, 131), 51, 61), run(41, 56)}, 500, []int64{106}},
		{"长的一单里套着短的", []service{run(1, 91), run(11, 21), run(81, 121)}, 500, []int64{101}},
		{"售后中退款", []service{paused(service{status: OrderRefunded, started: 1 * d, ends: 200 * d, closed: 150 * d}, 91)}, 500, nil},
		{"没开始就暂停", []service{run(1, 91), paused(service{status: OrderActive, started: 91 * d, ends: 119 * d}, 85, 88)}, 101, []int64{101}},
		{"重复的记录", []service{{status: OrderEnded, started: 1 * d, ends: 131 * d, closed: 131 * d, turns: []turn{{1 * d, true}, {20 * d, true}, {51 * d, false}, {55 * d, false}, {61 * d, true}, {62 * d, true}}}}, 500, []int64{111}},
		{"交接好还没开始的", []service{run(1, 91), {status: OrderActive, started: 91 * d, ends: 119 * d}}, 90, nil},
	} {
		var got []int64
		for _, at := range milestones(c.orders, 100, c.now*d) {
			if at%d != 0 {
				t.Fatal(c.name, at)
			}
			got = append(got, at/d)
		}
		if !slices.Equal(got, c.want) {
			t.Fatal(c.name, got, c.want)
		}
	}
}

func TestCouponForDaysOfService(t *testing.T) {
	const day = 24 * time.Hour
	f := newShop(t)
	p, r := f.plus(10000), f.renewal(9000)
	for i := range 8 {
		f.readyCard(fmt.Sprint("card", i), "plus")
	}
	old, fresh := f.quickUser("alice"), f.quickUser("bob")
	pass := func(to time.Duration) {
		t.Helper()
		f.now = f.now.Add(to)
		f.dispatch()
		exclusiveOK(t, f.st.ShopPass())
		exclusiveOK(t, f.st.ShopPass())
	}
	term := func(u string) {
		t.Helper()
		f.fund(u, 10000, 0)
		if list := f.orders(u, len(must2(f.st.Orders(u, "", 0, 100)))); len(list) == 0 {
			f.buy(u, p, "")
		} else {
			f.buy(u, r, list[0].ID)
		}
	}
	term(old)
	term(old)
	pass(28 * day)
	f.openCoupons(FeatureOn)
	f.kind(CouponInput{Way: CouponForDays, Name: "满天数", Amount: 800, Days: 30, Every: 20})
	pass(time.Hour)
	f.has(old, 0) // 20 days were over before
	term(fresh)
	pass(12*day - 2*time.Hour)
	f.has(old, 0)
	pass(time.Hour)
	if c := f.has(old, 1)[0]; c.name != "满天数" { // 40 days
		t.Fatalf("%+v", c)
	}
	f.has(fresh, 0)
	pass(8*day + time.Hour)
	f.has(fresh, 1)
	pass(3 * day)
	f.has(fresh, 1)
	f.has(old, 1)
}

// Days in after-sales are no service, neither while the order waits nor later, and
// a second account that works meanwhile is.
func TestPausedDaysAreNoService(t *testing.T) {
	const day = 24 * time.Hour
	f := newShop(t)
	p := f.plus(10000)
	for i := range 6 {
		f.readyCard(fmt.Sprint("card", i), "plus")
	}
	f.openCoupons(FeatureOn)
	f.kind(CouponInput{Way: CouponForDays, Name: "满天数", Amount: 800, Days: 30, Every: 20})
	pass := func(to time.Duration) {
		t.Helper()
		f.now = f.now.Add(to)
		f.renewTokens()
		f.dispatch()
		exclusiveOK(t, f.st.ShopPass())
	}
	one, two := f.quickUser("alice"), f.quickUser("bob")
	buy := func(u string) Order {
		t.Helper()
		f.fund(u, 10000, 0)
		return f.buy(u, p, "")
	}
	a, b := buy(one), buy(two)
	pass(5 * day)
	for _, o := range []Order{a, b} {
		f.lose(o.CardID, false)
		if f.order(o.ID).Status != OrderAftersale {
			t.Fatal("not paused")
		}
	}
	pass(2 * day)
	second := buy(two)
	pass(8 * day)
	for _, o := range []Order{a, b} { // on the 15th day, after 10 days
		exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	}
	pass(0)
	if got := f.order(a.ID); got.Status != OrderActive || got.ends != a.ends+10*86400 {
		t.Fatalf("%+v", got)
	}
	pass(7*day - time.Minute)
	f.has(two, 0)
	pass(time.Minute) // 5 days, and 15 with the second account
	f.has(two, 1)
	f.has(one, 0) // 22 days since the first one, but 12 of service
	pass(8*day - time.Minute)
	f.has(one, 0)
	pass(time.Minute)
	f.has(one, 1)
	pass(day)
	f.has(one, 1)
	if f.order(second.ID).Status != OrderActive {
		t.Fatal("the second account has gone")
	}
}

// An order that is covered later has been paused since its account was lost.
func TestCoveredOrderWasPausedBefore(t *testing.T) {
	f, u, d, o := ipShop(t)
	f.pause(u, d, IPScore)
	exclusiveOK(t, f.goOn(u, d, o.CardID))
	f.now = f.now.Add(6 * time.Minute)
	f.use(u, d, o.CardID, -5*time.Minute, 0)
	f.lose(o.CardID, true)
	lost := f.unix(0)
	f.now = f.now.Add(2 * 24 * time.Hour)
	exclusiveOK(t, f.st.CoverOrder(o.ID, "platform"))
	f.renewTokens()
	f.readyCard("next", "plus")
	f.now = f.now.Add(time.Hour)
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	f.renewTokens()
	f.dispatch()
	turns := must(turnsTx(f.st.db))
	got := f.order(o.ID)
	v := service{status: got.Status, started: got.started, ends: got.ends, turns: turns[o.ID]}
	if spans := v.served(got.ends); !slices.Equal(spans, []span{{o.started, lost}, {f.unix(0), got.ends}}) {
		t.Fatal(spans, o.started, lost, f.unix(0), got.ends)
	}
}

func TestOtherDaysOnlyCountFromThen(t *testing.T) {
	const day = 24 * time.Hour
	f := newShop(t)
	f.readyCard("one", "plus")
	f.openCoupons(FeatureOn)
	k := f.kind(CouponInput{Way: CouponForDays, Name: "满天数", Amount: 800, Days: 30, Every: 100})
	u := f.quickUser("alice")
	f.fund(u, 10000, 0)
	f.buy(u, f.plus(10000), "")
	pass := func(to time.Duration) {
		t.Helper()
		f.now = f.now.Add(to)
		exclusiveOK(t, f.st.ShopPass())
	}
	change := func(every, amount int64) {
		t.Helper()
		exclusiveOK(t, f.st.ChangeCoupons(k.ID, CouponInput{Name: "满天数", Amount: amount, Days: 30, Every: every}, f.couponAdmin().Version, "platform"))
	}
	pass(11 * day)
	change(10, 800)
	pass(time.Minute)
	f.has(u, 0) // 10 days were over yesterday
	pass(9 * day)
	f.has(u, 1)
	pass(5 * day)
	change(10, 900) // is no other rule
	pass(5 * day)
	if c := f.has(u, 1); c[0].amount != 800 {
		t.Fatalf("%+v", c)
	}
}

func must2[A, B any](a A, _ B, err error) A { return must(a, err) }

func TestCouponCodes(t *testing.T) {
	f := newShop(t)
	f.openCoupons(FeatureOn)
	k := f.kind(CouponInput{Way: CouponByCode, Code: "New year-2027", Amount: 500, Min: 5000, Days: 14, Total: 3, PerUser: 2})
	if k.Code != "NEWYEAR2027" {
		t.Fatal(k.Code)
	}
	u := f.quickUser("alice")
	for _, code := range []string{"newyear2027", " NEW-YEAR 2027 ", "ｎｅｗｙｅａｒ２０２７"} {
		if v, err := f.st.LookCoupon(u, code); err != nil || v.Amount != 500 || v.Min != 5000 || v.ID != "" {
			t.Fatal(code, v, err)
		}
	}
	f.has(u, 0)
	for _, code := range []string{"", "newyear", "newyear2028", "新年", strings.Repeat("x", 5000)} {
		_, err := f.st.LookCoupon(u, code)
		if wantCode(t, err, "code_unknown"); !IsCodeError(err) {
			t.Fatal(code)
		}
	}
	// A lost answer: the same request again is the same coupon.
	idem := newIdem()
	a, err := f.st.ClaimCoupon(u, "newyear2027", idem)
	exclusiveOK(t, err)
	b, err := f.st.ClaimCoupon(u, "NEW YEAR 2027", idem)
	if exclusiveOK(t, err); a.ID != b.ID || a.ID == "" || a.State != CouponOpen {
		t.Fatal(a, b)
	}
	f.has(u, 1)
	_, err = f.st.ClaimCoupon(u, "newyear2027", newIdem())
	exclusiveOK(t, err)
	_, err = f.st.ClaimCoupon(u, "newyear2027", newIdem())
	if wantCode(t, err, "code_claimed"); IsCodeError(err) {
		t.Fatal("counts as a guess")
	}
	// The last one, and many who want it.
	var users []string
	for i := range 10 {
		users = append(users, f.quickUser(fmt.Sprint("user", i)))
	}
	var wg sync.WaitGroup
	var got atomic.Int32
	for _, u := range users {
		wg.Go(func() {
			if _, err := f.st.ClaimCoupon(u, "newyear2027", newIdem()); err == nil {
				got.Add(1)
			} else if DenialCode(err) != "code_gone" {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := f.couponAdmin().Kinds[0].Issued; got.Load() != 1 || n != 3 {
		t.Fatal(got.Load(), n)
	}
	b, err = f.st.ClaimCoupon(u, "newyear2027", idem) // still the answer
	if exclusiveOK(t, err); a.ID != b.ID {
		t.Fatal(b)
	}
	wantCode(t, f.st.AddCoupons(CouponInput{Way: CouponByCode, Name: "x", Code: "NewYear2027", Amount: 1, Days: 1, Total: 1, PerUser: 1}, f.couponAdmin().Version, "platform"), "code_taken")
	exclusiveOK(t, f.st.StopCoupons(k.ID, true, f.couponAdmin().Version, "platform"))
	_, err = f.st.LookCoupon(u, "newyear2027")
	wantCode(t, err, "code_ended")
	if f.has(u, 2)[0].taken == 0 {
		t.Fatal("not taken back")
	}
	// The password is free again.
	f.kind(CouponInput{Way: CouponByCode, Name: "再来", Code: "NewYear2027", Amount: 1, Days: 1, Total: 1, PerUser: 1})
	if v, err := f.st.LookCoupon(u, "newyear2027"); err != nil || v.Name != "再来" {
		t.Fatal(v, err)
	}
	f.setStatus(u, "suspended")
	_, err = f.st.LookCoupon(u, "newyear2027")
	wantCode(t, err, "account_suspended")
}

func TestCouponSettings(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 1000})
	good := CouponInput{Way: CouponByCode, Name: "券", Code: "GOOD", Amount: 100, Days: 14, Total: 10, PerUser: 1}
	for name, change := range map[string]func(*CouponInput){
		"no name":     func(in *CouponInput) { in.Name = " " },
		"long name":   func(in *CouponInput) { in.Name = strings.Repeat("名", 21) },
		"no amount":   func(in *CouponInput) { in.Amount = 0 },
		"minus":       func(in *CouponInput) { in.Min = -1 },
		"no days":     func(in *CouponInput) { in.Days = 0 },
		"too long":    func(in *CouponInput) { in.Days = 366 },
		"no total":    func(in *CouponInput) { in.Total = 0 },
		"no per user": func(in *CouponInput) { in.PerUser = 0 },
		"short code":  func(in *CouponInput) { in.Code = "abc" },
		"odd code":    func(in *CouponInput) { in.Code = "a_b_c_d" },
		"other way":   func(in *CouponInput) { in.Every = 100 },
		"no way":      func(in *CouponInput) { in.Way = "birthday" },
		"no after": func(in *CouponInput) {
			*in = CouponInput{Way: CouponForLapse, Name: "x", Amount: 1, Days: 1, Again: 90}
		},
		"no again": func(in *CouponInput) { *in = CouponInput{Way: CouponForLapse, Name: "x", Amount: 1, Days: 1, After: 3} },
		"no every": func(in *CouponInput) { *in = CouponInput{Way: CouponForDays, Name: "x", Amount: 1, Days: 1} },
		"signup code": func(in *CouponInput) {
			*in = CouponInput{Way: CouponForSignup, Name: "x", Code: "GOOD", Amount: 1, Days: 1}
		},
		"no product": func(in *CouponInput) { in.Products = []string{"prd_none"} },
	} {
		in := good
		change(&in)
		if err := f.st.AddCoupons(in, 0, "platform"); !errors.Is(err, ErrInvalid) {
			t.Fatal(name, err)
		}
	}
	if v := f.couponAdmin(); v.Version != 0 || v.Open != FeatureOff || len(v.Kinds) != 0 || !slices.Equal(v.Unfloored, []string{"一件"}) {
		t.Fatalf("%+v", v)
	}
	// Two pages from the same moment: the second one has to be read again.
	exclusiveOK(t, f.st.AddCoupons(good, 0, "platform"))
	k := f.couponAdmin().Kinds[0]
	late := func(err error) { t.Helper(); wantCode(t, err, "coupons_changed") }
	late(f.st.OpenCoupons(FeatureOn, 0, "platform"))
	late(f.st.AddCoupons(good, 0, "platform"))
	late(f.st.ChangeCoupons(k.ID, good, 0, "platform"))
	late(f.st.StopCoupons(k.ID, true, 0, "platform"))
	late(f.st.GiveCoupons(CouponGift{Users: []string{u}, Amount: 1, Days: 1}, "idem", 0, "platform"))
	late(f.st.TakeCoupon("cpn", 0, "platform"))
	if v := f.couponAdmin(); v.Version != 1 || v.Open != FeatureOff || !v.Kinds[0].Active {
		t.Fatalf("%+v", v)
	}
	if err := f.st.OpenCoupons(3, 1, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	f.openCoupons(FeatureOn)

	// What was given out keeps its terms.
	_, err := f.st.ClaimCoupon(u, "good", newIdem())
	exclusiveOK(t, err)
	change := CouponInput{Name: "改过", Amount: 200, Min: 300, Days: 7, Products: []string{p.ID, p.ID}, Total: 5, PerUser: 3}
	exclusiveOK(t, f.st.ChangeCoupons(k.ID, change, f.couponAdmin().Version, "platform"))
	if c := f.has(u, 1)[0]; c.amount != 100 || c.name != "券" || len(c.only) != 0 {
		t.Fatalf("%+v", c)
	}
	k = f.couponAdmin().Kinds[0]
	if k.Amount != 200 || k.Code != "GOOD" || k.Way != CouponByCode || len(k.Products) != 1 || k.Products[0].Name != "一件" {
		t.Fatalf("%+v", k)
	}
	for _, way := range []CouponInput{{Way: CouponForSignup}, {Way: CouponForDays, Every: 100}} {
		way.Name, way.Amount, way.Days = "自动", 100, 14
		exclusiveOK(t, f.st.AddCoupons(way, f.couponAdmin().Version, "platform"))
		wantCode(t, f.st.AddCoupons(way, f.couponAdmin().Version, "platform"), "way_taken")
	}

	// Given by hand: once, however often it is sent.
	gift := CouponGift{Users: []string{u}, Message: " 抱歉 ", Amount: 700, Days: 30}
	version := f.couponAdmin().Version
	exclusiveOK(t, f.st.GiveCoupons(gift, "one", version, "platform"))
	exclusiveOK(t, f.st.GiveCoupons(gift, "one", version, "platform"))
	f.has(u, 2)
	for name, change := range map[string]func(*CouponGift){
		"amount":  func(in *CouponGift) { in.Amount = 800 },
		"min":     func(in *CouponGift) { in.Min = 1 },
		"days":    func(in *CouponGift) { in.Days = 31 },
		"message": func(in *CouponGift) { in.Message = "谢谢" },
		"product": func(in *CouponGift) { in.Products = []string{p.ID} },
		"users":   func(in *CouponGift) { in.Users = []string{f.quickUser("carol")} },
	} {
		in := gift
		change(&in)
		if err := f.st.GiveCoupons(in, "one", f.couponAdmin().Version, "platform"); DenialCode(err) != "request_reused" {
			t.Fatal(name, err)
		}
	}
	gift.Message = "抱歉"
	exclusiveOK(t, f.st.GiveCoupons(gift, "one", 0, "platform")) // the same, whatever happened since
	exclusiveOK(t, f.exec(`UPDATE coupons SET expires_at=expires_at+86400 WHERE kind_id=''`))
	exclusiveOK(t, f.st.GiveCoupons(gift, "one", 0, "platform"))
	gift.Amount = 800
	given := f.couponAdmin().Given
	if len(given) != 1 || given[0].Message != "抱歉" || given[0].User != "alice" || given[0].Name != giftCouponName {
		t.Fatalf("%+v", given)
	}
	bob := f.quickUser("bob")
	f.setStatus(bob, "suspended")
	gift.Users = []string{u, bob}
	wantCode(t, f.st.GiveCoupons(gift, "two", f.couponAdmin().Version, "platform"), "account_suspended")
	f.has(u, 2) // all of them or nobody
	exclusiveOK(t, f.st.TakeCoupon(given[0].ID, f.couponAdmin().Version, "platform"))
	wantCode(t, f.st.TakeCoupon(given[0].ID, f.couponAdmin().Version, "platform"), "coupon_gone")
	f.fund(u, 1000, 0)
	_, err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: 300, Coupon: given[0].ID, Idem: newIdem()})
	wantCode(t, err, "coupon_gone")
}

func TestLimitedCoupons(t *testing.T) {
	f := newShop(t)
	p, r := f.product(Product{Name: "新购", Effect: EffectManual, Price: 6800}), f.product(Product{Name: "续费", Effect: EffectManual, Price: 6500})
	f.product(Product{Name: "没有底价", Effect: EffectManual, Price: 100})
	f.levelPrices(p, 5500, 6500, 6300, 6100)
	f.levelPrices(r, 5500, 6300, 6100, 5800)
	a, b := f.quickUser("alice"), f.quickUser("bob")
	f.give(b, 3)
	look := func(amount int64, products []string, users ...string) CouponLimit {
		t.Helper()
		return must(f.st.LimitedCoupons(amount, 0, products, users))
	}
	if v := look(800, nil); v != (CouponLimit{}) {
		t.Fatalf("%+v", v) // levels are closed
	}
	f.openLevels(FeatureOn)
	if v := look(800, nil); v != (CouponLimit{1, "bob", "续费", 300}) {
		t.Fatalf("%+v", v)
	}
	if v := look(1100, nil); v.Users != 2 || v.Off != 300 {
		t.Fatalf("%+v", v)
	}
	if v := look(1100, nil, a); v != (CouponLimit{1, "alice", "续费", 1000}) {
		t.Fatalf("%+v", v)
	}
	// Members of a group are looked at by their own prices.
	c, d := f.quickUser("carol"), f.quickUser("dave")
	f.group("老用户", map[string]int64{r.ID: 5600}, c, d)
	if v := look(1100, nil, c, d); v != (CouponLimit{2, "carol", "续费", 100}) {
		t.Fatalf("%+v", v)
	}
	if v := look(800, nil); v != (CouponLimit{3, "carol", "续费", 100}) {
		t.Fatalf("%+v", v)
	}
	if v := look(600, []string{p.ID}); v != (CouponLimit{}) {
		t.Fatalf("%+v", v)
	}
}

func TestCouponsAreToldOnce(t *testing.T) {
	f := newShop(t)
	u, other := f.quickUser("alice"), f.quickUser("bob")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 1000})
	f.openCoupons(FeatureOn)
	id := f.coupon(u, 100, 0, 10, p.ID)
	tell := func(want string) CouponView {
		t.Helper()
		v := must(f.st.Shop(u)).Coupons[0]
		if v.Tell != want {
			t.Fatalf("%+v, want %q", v, want)
		}
		return v
	}
	tell("new")
	exclusiveOK(t, f.st.SeenCoupons(other, []string{id})) // not theirs
	tell("new")
	exclusiveOK(t, f.st.SeenCoupons(u, []string{id}))
	tell("")
	f.now = time.Unix(f.has(u, 1)[0].expires-couponSoon-1, 0)
	tell("")
	f.now = f.now.Add(time.Second)
	tell("soon")
	exclusiveOK(t, f.st.SeenCoupons(u, []string{id}))
	if v := tell(""); !slices.Equal(v.Only, []string{"一件"}) {
		t.Fatalf("%+v", v)
	}
	f.discontinue(p)
	if v := tell(""); v.State != CouponUnlisted || !slices.Equal(v.Only, []string{"一件"}) {
		t.Fatalf("%+v", v)
	}
}

// An older server sold a renewal at the price that was agreed, and cancelled an
// order, without a word about their coupons.
func TestCouponsAfterAnOlderServer(t *testing.T) {
	v, err := vault.New(make([]byte, 32))
	exclusiveOK(t, err)
	path := filepath.Join(t.TempDir(), "accts.db")
	open := func(now time.Time) *shopFixture {
		s, err := Open(path, v)
		exclusiveOK(t, err)
		f := &shopFixture{poolFixture: &poolFixture{t: t, st: s, now: now}}
		s.SetClock(func() time.Time { return f.now })
		return f
	}
	f := open(time.Now())
	want := schemaColumns(t, f.st.db)
	u := f.quickUser("alice")
	f.fund(u, 100000, 0)
	tables := []string{"coupon_uses", "coupons", "coupon_kinds"}
	before := f.rows(tables...)
	for _, name := range tables {
		exclusiveOK(t, f.exec(`DROP TABLE `+name))
	}
	exclusiveOK(t, f.st.Close())
	f = open(f.now)
	if len(schemaColumns(t, f.st.db)) != len(want) || !slices.Equal(before, f.rows(tables...)) {
		t.Fatal("not the same database with three more tables")
	}
	p := f.plus(10000)
	f.readyCard("one", "plus")
	o := f.buy(u, p, "")
	f.openCoupons(FeatureOn)
	a, b := f.coupon(u, 1000, 0, 14), f.coupon(u, 1000, 0, 14)
	r := f.renewal(200000)
	top := f.mustCheckout(Buyer{Tenant: u}, Checkout{Amount: 109000}.with(r, o.ID).using(r, a, 1000)).Topup
	f.arrive(*top)
	f.fund(u, 100, 0)
	queued, err := f.st.PlaceOrder(u, OrderRequest{ProductID: f.product(Product{Effect: EffectManual, Price: 1100}).ID, Price: 100, Coupon: b, Idem: newIdem()})
	exclusiveOK(t, err)
	renewal := f.purchase(*top).OrderID
	// What the older server would have left: no use, no quote of the order.
	exclusiveOK(t, f.exec(`DELETE FROM coupon_uses WHERE order_id=?`, renewal))
	exclusiveOK(t, f.exec(`DELETE FROM price_quotes WHERE ref=?`, renewal))
	exclusiveOK(t, f.exec(`UPDATE shop_orders SET status='cancelled',refunded_cash=cash,refunded_bonus=bonus,closed_at=? WHERE id=?`, f.unix(2*24*time.Hour), queued.ID))
	exclusiveOK(t, f.exec(`INSERT INTO shop_order_events(order_id,status,actor,note,at) VALUES(?,'cancelled',?,'',?)`, queued.ID, "tenant:"+u, f.unix(0)))
	ends := f.has(u, 2)[0].expires
	exclusiveOK(t, f.st.Close())
	for range 2 { // and nothing more happens the next time
		f = open(f.now)
		if f.couponState(u, a) != CouponUsed || f.couponState(u, b) != CouponOpen || f.quoteFor(renewal).CouponOff != 1000 {
			t.Fatal("the coupons are not where they belong")
		}
		for _, c := range f.has(u, 2) {
			if c.id == b && c.expires != ends+2*86400 {
				t.Fatal(c.expires, ends)
			}
		}
		exclusiveOK(t, f.st.Close())
	}
	// An older server deletes a product and a user without knowing of coupons.
	f = open(f.now)
	q := f.product(Product{Name: "没人买", Effect: EffectManual, Price: 500})
	lone := f.quickUser("bob")
	f.coupon(lone, 100, 0, 14, q.ID)
	exclusiveOK(t, f.exec(`DELETE FROM shop_products WHERE id=?`, q.ID))
	exclusiveOK(t, f.exec(`DELETE FROM tenants WHERE id=?`, lone))
	exclusiveOK(t, f.st.Close())
}

// older runs something as a server does that knows nothing of coupons.
func (f *shopFixture) older(do func()) {
	f.t.Helper()
	for _, q := range []string{`CREATE TEMP TABLE was_uses AS SELECT * FROM coupon_uses`, `CREATE TEMP TABLE was_coupons AS SELECT id,expires_at FROM coupons`, `CREATE TEMP TABLE was_quotes AS SELECT ref FROM price_quotes`} {
		exclusiveOK(f.t, f.exec(q))
	}
	do()
	for _, q := range []string{`DELETE FROM coupon_uses`, `INSERT INTO coupon_uses SELECT * FROM was_uses`, `UPDATE coupons SET expires_at=(SELECT w.expires_at FROM was_coupons w WHERE w.id=coupons.id)`,
		`DELETE FROM price_quotes WHERE ref LIKE 'ord_%' AND ref NOT IN (SELECT ref FROM was_quotes)`, `DROP TABLE was_uses`, `DROP TABLE was_coupons`, `DROP TABLE was_quotes`} {
		exclusiveOK(f.t, f.exec(q))
	}
}

// usedTwice counts how often the administrator was told of a coupon in two orders.
func (f *shopFixture) usedTwice(want int64) {
	f.t.Helper()
	var n int64
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT COALESCE(sum(n),0) FROM security_alerts WHERE kind='coupon_twice'`).Scan(&n))
	if n != want {
		f.t.Fatal(n, "alerts, want", want)
	}
}

// The older server may have been the last one to write after this one has started.
func TestCouponUsedByAnOlderServerMeanwhile(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	web := Buyer{Tenant: u}
	a, b := f.product(Product{Name: "a", Effect: EffectManual, Price: 3000}), f.product(Product{Name: "b", Effect: EffectManual, Price: 5000})
	f.openCoupons(FeatureOn)
	id, other := f.coupon(u, 1000, 0, 14), f.coupon(u, 1000, 0, 14)
	exclusiveOK(t, f.st.ShopPass())
	settle := func(t Topup) string {
		f.older(func() {
			f.arrive(t)
			exclusiveOK(f.t, f.st.SettlePurchases())
		})
		return f.purchase(t).OrderID
	}
	sold := settle(*f.mustCheckout(web, Checkout{Amount: 2000}.with(a, "").using(a, id, 1000)).Topup)
	f.fund(u, 4000, 0)
	_, err := f.request(web, Checkout{}.with(b, "").using(b, id, 1000))
	wantCode(t, err, "coupon_used")
	f.fund(u, -1000, 0)
	_, err = f.request(web, Checkout{Amount: 1000}.with(b, "").using(b, id, 1000))
	wantCode(t, err, "coupon_used")
	f.wallet(u, 3000, 0)
	f.orders(u, 1)
	exclusiveOK(t, f.st.ShopPass()) // the page knows a moment later, without a restart
	if f.couponState(u, id) != CouponUsed || f.quoteFor(sold).CouponOff != 1000 || f.orders(u, 1)[0].CouponOff != 1000 {
		t.Fatal("not noted")
	}

	// Both have sold something with one coupon. That should not happen, but if it
	// does it is said, once, and the coupon does not come back.
	f.fund(u, -1000, 0)
	last := settle(*f.mustCheckout(web, Checkout{Amount: 2000}.with(b, "").using(b, other, 1000)).Topup)
	exclusiveOK(t, f.exec(`UPDATE price_quotes SET coupon_id=? WHERE ref=(SELECT topup_no FROM topup_purchases WHERE order_id=?)`, id, last))
	for range 3 {
		exclusiveOK(t, f.st.ShopPass())
	}
	f.usedTwice(1)
	if f.couponState(u, id) != CouponUsed || f.quoteFor(last).CouponOff != 1000 {
		t.Fatal("not noted")
	}
	exclusiveOK(t, f.st.CancelOrder(sold, u, "tenant:"+u, ""))
	if state := f.couponState(u, id); state != CouponTaken {
		t.Fatal("one coupon for two orders, and it is", state)
	}
}

// The older server cancels an order, and sells a renewal with the coupon that came
// back, all before this one has looked again. Nothing is wrong with that.
func TestOlderServerCancelsAndSellsAgain(t *testing.T) {
	for _, c := range []struct {
		name string
		// The older server has also sold the first order.
		first, byUser, restart bool
	}{{name: "第一单已补记"}, {name: "第一单也是旧版成交", first: true}, {name: "用户自己取消", byUser: true}, {name: "重启以后", first: true, restart: true}} {
		t.Run(c.name, func(t *testing.T) {
			f := newShop(t)
			u := f.quickUser("alice")
			web := Buyer{Tenant: u}
			a, r := f.product(Product{Name: "a", Effect: EffectManual, Price: 3000}), f.renewal(9000)
			f.readyCard("one", "plus")
			f.fund(u, 10000, 0)
			parent := f.buy(u, f.plus(10000), "")
			f.openCoupons(FeatureOn)
			id := f.coupon(u, 1000, 0, 14)
			ends := f.has(u, 1)[0].expires
			exclusiveOK(t, f.st.ShopPass())
			older := func(yes bool, do func()) {
				if yes {
					f.older(do)
				} else {
					do()
				}
			}
			settle := func(v Topup) {
				f.arrive(v)
				exclusiveOK(t, f.st.SettlePurchases())
			}
			one := *f.mustCheckout(web, Checkout{Amount: 2000}.with(a, "").using(a, id, 1000)).Topup
			older(c.first, func() { settle(one) })
			sold := f.purchase(one).OrderID
			f.now = f.now.Add(2 * 24 * time.Hour)
			actor, least := "platform", int64(0)
			if c.byUser {
				actor = "tenant:" + u
			}
			f.older(func() { exclusiveOK(t, f.st.CancelOrder(sold, "", actor, "")) })
			f.fund(u, -2000, 0)
			two := *f.mustCheckout(web, Checkout{Amount: 8000}.with(r, parent.ID).using(r, id, 1000)).Topup
			f.older(func() { settle(two) })
			if c.restart {
				f.st.couponEvents.Store(0)
			}
			for range 2 {
				exclusiveOK(t, f.st.ShopPass())
			}
			f.usedTwice(0)
			renewal := f.purchase(two).OrderID
			if state := f.couponState(u, id); state != CouponUsed || f.quoteFor(renewal).CouponOff != 1000 || f.quoteFor(sold).CouponOff != 1000 {
				t.Fatal("the coupon is", state)
			}
			if o := f.listed(renewal); o.CouponOff != 1000 || o.CouponTaken {
				t.Fatalf("%+v", o)
			}
			// It works as any other coupon from here on.
			if !c.byUser {
				least = f.unix(7 * 24 * time.Hour)
			}
			exclusiveOK(t, f.st.CancelOrder(renewal, u, "tenant:"+u, ""))
			if got := f.has(u, 1)[0]; got.view(f.unix(0)).State != CouponOpen || got.expires != max(ends+2*86400, least) {
				t.Fatalf("%+v, ends %d", got, ends)
			}
		})
	}
}

// Only what has happened since the last time is looked at, and nothing at all
// before the first coupon.
func TestCatchingUpLooksAtWhatIsNew(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	p := f.product(Product{Effect: EffectManual, Price: 3000})
	f.fund(u, 9000, 0)
	seen := func() {
		t.Helper()
		exclusiveOK(t, f.st.ShopPass())
		var last int64
		exclusiveOK(t, f.st.db.QueryRow(`SELECT max(id) FROM shop_order_events`).Scan(&last))
		if got := f.st.couponEvents.Load(); got != last {
			t.Fatal("goes on from", got, "of", last)
		}
	}
	f.buy(u, p, "")
	seen()
	f.openCoupons(FeatureOn)
	id := f.coupon(u, 1000, 0, 14)
	o := f.mustCheckout(Buyer{Tenant: u}, Checkout{}.with(p, "").using(p, id, 1000)).Order
	seen()
	// A purchase that fails does not count as having looked.
	f.older(func() { exclusiveOK(t, f.st.CancelOrder(o.ID, "", "platform", "")) })
	before := f.st.couponEvents.Load()
	_, err := f.request(Buyer{Tenant: u}, Checkout{Amount: 1}.with(p, "").using(p, id, 1000))
	wantCode(t, err, "balance_enough")
	if f.st.couponEvents.Load() != before {
		t.Fatal("moved on")
	}
	seen()
	if f.couponState(u, id) != CouponOpen {
		t.Fatal("not back")
	}
}

// The same product from the balance after all: the payment that has the coupon may
// have been paid a moment ago.
func TestBalanceInsteadOfThePaymentWithTheCoupon(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	web := Buyer{Tenant: u}
	p := f.product(Product{Effect: EffectManual, Price: 3000})
	f.openCoupons(FeatureOn)
	id, other := f.coupon(u, 1000, 0, 14), f.coupon(u, 500, 0, 14)
	pay := func() Topup {
		t.Helper()
		return *f.mustCheckout(web, Checkout{Amount: 2000}.with(p, "").using(p, id, 1000)).Topup
	}
	first := pay()
	f.fund(u, 9000, 0)
	c := Checkout{}.with(p, "").using(p, id, 1000)
	_, err := f.checkout(web, c)
	var open *OpenPaymentError
	if !errors.As(err, &open) || open.No != first.No {
		t.Fatal("nobody asked:", err)
	}
	f.wallet(u, 9000, 0)
	f.orders(u, 0)
	if v := f.purchase(first); v.Status != PurchaseWaiting || must(f.st.Topup(first.No, u)).Status != TopupPending {
		t.Fatalf("ended before anybody was asked: %+v", v)
	}
	c.ask(open)
	v := must(f.checkout(web, c))
	f.wallet(u, 7000, 0)
	if got := f.purchase(first); got.Status != PurchaseFailed || got.Reason != "已用余额购买" || v.Order.CouponOff != 1000 {
		t.Fatalf("%+v", got)
	}
	exclusiveOK(t, f.st.CancelOrder(v.Order.ID, u, "tenant:"+u, ""))
	f.fund(u, -9000, 0)
	// Without this coupon nobody is asked, as before there were any.
	for _, c := range []Checkout{Checkout{}.with(p, ""), Checkout{}.with(p, "").using(p, other, 500)} {
		held := pay()
		f.fund(u, 3000, 0)
		o := must(f.checkout(web, c)).Order
		if f.purchase(held).Status != PurchaseFailed {
			t.Fatal("still open")
		}
		exclusiveOK(t, f.st.CancelOrder(o.ID, u, "tenant:"+u, ""))
		f.fund(u, -3000, 0)
	}
}

// Taken back while the payment was open: that still buys, but a coupon that was
// taken back stays so when the order is cancelled.
func TestCouponTakenBackWhilePaying(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	p := f.product(Product{Effect: EffectManual, Price: 3000})
	f.openCoupons(FeatureOn)
	ids := []string{f.coupon(u, 1000, 0, 14), f.coupon(u, 1000, 0, 14)}
	for i, id := range ids {
		top := f.mustCheckout(Buyer{Tenant: u}, Checkout{Amount: 2000}.with(p, "").using(p, id, 1000)).Topup
		if i == 0 {
			exclusiveOK(t, f.st.TakeCoupon(id, f.couponAdmin().Version, "platform"))
		}
		f.arrive(*top)
		exclusiveOK(t, f.st.SettlePurchases())
		o := f.listed(f.purchase(*top).OrderID)
		if o.CouponOff != 1000 || o.CouponTaken != (i == 0) {
			t.Fatalf("%+v", o)
		}
		exclusiveOK(t, f.st.CancelOrder(o.ID, []string{u, ""}[i], []string{"tenant:" + u, "platform"}[i], ""))
		if state := f.couponState(u, id); state != []string{CouponTaken, CouponOpen}[i] {
			t.Fatal(state)
		}
		f.wallet(u, 2000, 0)
		f.fund(u, -2000, 0)
	}
	_, err := f.request(Buyer{Tenant: u}, Checkout{Amount: 2000}.with(p, "").using(p, ids[0], 1000))
	wantCode(t, err, "coupon_gone")
	if sum := f.couponAdmin().Sum; sum.Used != 0 || sum.Usable != 1 {
		t.Fatalf("%+v", sum)
	}
}

// Every answer about an order says the same about its coupon.
func TestOrderSaysWhatTheCouponTookOff(t *testing.T) {
	f := newShop(t)
	u := f.quickUser("alice")
	p := f.product(Product{Effect: EffectManual, Price: 3000})
	f.openCoupons(FeatureOn)
	f.fund(u, 9000, 0)
	c := Checkout{Idem: newIdem()}.with(p, "").using(p, f.coupon(u, 1000, 0, 14), 1000)
	for range 2 {
		if o := must(f.checkout(Buyer{Tenant: u}, c)).Order; o.CouponOff != 1000 {
			t.Fatalf("%+v", o)
		}
	}
	if o := f.mustCheckout(Buyer{Tenant: u}, Checkout{}.with(p, "")).Order; o.CouponOff != 0 || o.CouponTaken {
		t.Fatalf("%+v", o)
	}
}

// A computer that knows nothing of coupons goes on as before and leaves them alone.
// One that names a coupon uses it, and only one of two computers can.
func TestCouponsAndComputers(t *testing.T) {
	f, mac, p := newClientShop(t)
	u := mac.Tenant
	pc, _, _, err := f.st.BindDevice(u, "PC", "windows", "amd64", "h2", AppInfo{})
	exclusiveOK(t, err)
	other := mac
	other.Device, other.TokenHash = pc.ID, pc.TokenHash
	f.fund(u, 100000, 0)
	f.readyCard("one", "plus")
	f.openCoupons(FeatureOn)
	id := f.coupon(u, 1000, 0, 14)
	v, err := f.st.ClientShop(u)
	exclusiveOK(t, err)
	if v.Products[0].Coupons != nil || v.Products[0].OwnName != "" || v.Products[0].Price != p.Price {
		t.Fatalf("%+v", v.Products[0])
	}
	o := f.mustCheckout(mac, Checkout{}.with(p, "")).Order
	f.wallet(u, 90000, 0)
	if f.couponState(u, id) != CouponOpen {
		t.Fatal("a coupon was used without a word")
	}
	bought := f.mustCheckout(mac, Checkout{}.with(p, "").using(p, id, 1000)).Order
	_, err = f.request(other, Checkout{}.with(p, "").using(p, id, 1000))
	wantCode(t, err, "coupon_used")
	f.wallet(u, 81000, 0)
	exclusiveOK(t, f.st.CancelOrder(bought.ID, "", "platform", ""))
	// A replaced account changes neither the price nor the coupon.
	exclusiveOK(t, f.st.CancelOrder(f.mustCheckout(other, Checkout{}.with(p, "").using(p, id, 1000)).Order.ID, u, "tenant:"+u, ""))
	f.fund(u, 9000, 0)
	f.now = f.now.Add(2 * time.Hour)
	mac.ConfirmedUntil = f.unix(time.Minute)
	f.readyCard("two", "plus")
	last := f.mustCheckout(mac, Checkout{}.with(p, "").using(p, id, 1000)).Order
	if last.Status != OrderActive {
		t.Fatalf("%+v", last)
	}
	f.readyCard("three", "plus")
	exclusiveOK(t, f.st.ReissueOrder(last.ID, last.CardID, "", "platform"))
	f.dispatch()
	if got := f.order(last.ID); got.Status != OrderActive || got.CardID == last.CardID || got.Cash != 9000 || f.couponState(u, id) != CouponUsed {
		t.Fatalf("%+v", got)
	}
	if f.quoteFor(o.ID).CouponID != "" || f.quoteFor(last.ID).CouponOff != 1000 {
		t.Fatal("quotes")
	}
}
