package store

import (
	"database/sql"
	"encoding/json"
	"errors"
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

func (f *shopFixture) levelsVersion() int64 {
	f.t.Helper()
	_, version, err := levelsOf(f.st.db)
	exclusiveOK(f.t, err)
	return version
}

func (f *shopFixture) openLevels(open int64) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.OpenLevels(open, f.levelsVersion(), "platform"))
}

func (f *shopFixture) levelPrices(p Product, floor int64, prices ...int64) {
	f.t.Helper()
	v, err := f.st.Levels()
	exclusiveOK(f.t, err)
	in := v.Products[slices.IndexFunc(v.Products, func(x LevelPricing) bool { return x.ID == p.ID })]
	in.Floor, in.Prices = floor, memberPrices(prices)
	exclusiveOK(f.t, f.st.SaveLevelPrices(in, v.Version, "platform"))
}

func (f *shopFixture) give(user string, rank int) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.SetUserLevel(user, rank, f.levelsVersion(), "platform"))
}

func (f *shopFixture) level(user string) *LevelView {
	f.t.Helper()
	v, err := f.st.Shop(user)
	exclusiveOK(f.t, err)
	return v.Level
}

func (f *shopFixture) spent(user string, want int64, rank int) {
	f.t.Helper()
	v, err := f.st.Levels()
	exclusiveOK(f.t, err)
	u := v.Users[slices.IndexFunc(v.Users, func(u LevelUser) bool { return u.ID == user })]
	if u.Spent != want || u.Rank != rank {
		f.t.Fatalf("spent %d rank %d, want %d rank %d", u.Spent, u.Rank, want, rank)
	}
	if got, err := spentTx(f.st.db, user); err != nil || got != want {
		f.t.Fatal(got, err)
	}
}

func (f *shopFixture) quoteFor(order string) Quote {
	f.t.Helper()
	q, err := f.st.OrderQuote(order)
	exclusiveOK(f.t, err)
	if q == nil {
		f.t.Fatal("no quote")
	}
	return *q
}

func TestQuote(t *testing.T) {
	levels := []Level{{1, "新月", 100}, {2, "弦月", 300}, {3, "满月", 800}}
	for _, c := range []struct {
		name        string
		closed      bool
		group       int64 // 0 without a price
		rank        int
		prices      memberPrices
		floor, want int64
		kind        string
	}{
		{name: "普通价", want: 1000},
		{name: "没有等级", prices: memberPrices{900, 800, 700}, want: 1000},
		{name: "第一级", rank: 1, prices: memberPrices{900, 800, 700}, want: 900, kind: KindLevel},
		{name: "第三级", rank: 3, prices: memberPrices{900, 800, 700}, want: 700, kind: KindLevel},
		{name: "留空用低一级", rank: 3, prices: memberPrices{900, 800, 0}, want: 800, kind: KindLevel},
		{name: "只有最高级有价", rank: 2, prices: memberPrices{0, 0, 700}, want: 1000},
		{name: "没设会员价", rank: 3, want: 1000},
		{name: "组价更低", group: 600, rank: 3, prices: memberPrices{900, 800, 700}, want: 600, kind: KindGroup},
		{name: "会员价更低", group: 850, rank: 3, prices: memberPrices{900, 800, 700}, want: 700, kind: KindLevel},
		{name: "一样低算价格组", group: 700, rank: 3, prices: memberPrices{900, 800, 700}, want: 700, kind: KindGroup},
		{name: "组价和普通价一样", group: 1000, want: 1000},
		{name: "组价高于普通价", group: 1200, want: 1000},
		{name: "会员价高于后来降低的普通价", rank: 1, prices: memberPrices{1100, 0, 0}, want: 1000},
		{name: "最低成交价挡住会员价", rank: 3, prices: memberPrices{900, 800, 700}, floor: 750, want: 750, kind: KindLevel},
		{name: "最低成交价不抬高组价", group: 600, rank: 3, prices: memberPrices{900, 800, 700}, floor: 750, want: 600, kind: KindGroup},
		{name: "最低成交价高于普通价", rank: 3, prices: memberPrices{900, 800, 700}, floor: 1500, want: 1000},

		{name: "关闭时没有会员价", closed: true, rank: 3, prices: memberPrices{900, 800, 700}, want: 1000},
		{name: "关闭时组价照旧", closed: true, group: 600, rank: 3, prices: memberPrices{500, 500, 500}, floor: 800, want: 600, kind: KindGroup},
		{name: "关闭时较高的组价照旧", closed: true, group: 1200, want: 1200, kind: KindGroup},
		{name: "关闭时相同的组价照旧", closed: true, group: 1000, want: 1000, kind: KindGroup},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := pricing{open: !c.closed, group: "pgr", groupName: "老用户", groupPrices: map[string]int64{}, levels: levels, rank: c.rank,
				levelPrices: map[string]memberPrices{"p": c.prices}, floors: map[string]int64{"p": c.floor}}
			if c.group > 0 {
				v.groupPrices["p"] = c.group
			}
			q, err := v.quote(Product{ID: "p", Price: 1000}, offer{})
			exclusiveOK(t, err)
			if q.List != 1000 || q.Pay != c.want || q.Own != c.want || q.Kind != c.kind || (q.KindName == "") != (c.kind == "") {
				t.Fatalf("%+v, want %d %q", q, c.want, c.kind)
			}
			none := v
			none.rank = 0
			if without, err := none.quote(Product{ID: "p", Price: 1000}, offer{}); err != nil || q.Base != without.Pay {
				t.Fatalf("%+v, without a level %+v", q, without)
			}
			if gift, err := v.quote(Product{ID: "p", Price: 1000}, offer{gift: true}); err != nil || gift != q {
				t.Fatal(gift, err)
			}
			for _, o := range []offer{{gift: true, coupon: &couponOffer{}}, {team: &teamOffer{}}} {
				_, err = v.quote(Product{ID: "p", Price: 1000}, o)
				wantCode(t, err, "offer_conflict")
			}
		})
	}
}

// oldPriceFor is what decided the price up to 0.7.3, word for word.
func oldPriceFor(q queryRower, tenant, product string, base int64) (price int64, groupID, groupName string, err error) {
	err = q.QueryRow(`SELECT gp.price,g.id,g.name FROM tenants t JOIN price_groups g ON g.id=t.price_group JOIN group_prices gp ON gp.group_id=g.id
 WHERE t.id=? AND gp.product_id=?`, tenant, product).Scan(&price, &groupID, &groupName)
	if errors.Is(err, sql.ErrNoRows) {
		return base, "", "", nil
	}
	return price, groupID, groupName, err
}

// While levels are closed, everybody sees and pays to the fen what they did
// before, whatever has been prepared for the levels.
func TestClosedLevelsChangeNoPrice(t *testing.T) {
	f := newShop(t)
	r := rand.New(rand.NewPCG(1, 2))
	var products []Product
	for i := range 6 {
		p := Product{Name: string(rune('a' + i)), Effect: EffectManual, Price: 500 + r.Int64N(2000)}
		products = append(products, f.product(p))
	}
	var users []string
	for i := range 12 {
		users = append(users, f.quickUser("user"+string(rune('a'+i))))
	}
	for i := range 4 {
		prices := map[string]int64{}
		for _, p := range products {
			if r.IntN(3) > 0 {
				prices[p.ID] = 1 + r.Int64N(4000) // often more than the normal price
			}
		}
		f.group("组"+string(rune('a'+i)), prices, users[i*2], users[i*2+1])
	}
	for _, p := range products {
		low := 1 + r.Int64N(p.Price)
		f.levelPrices(p, r.Int64N(low+1), p.Price, max(low, p.Price/2), low)
	}
	for i, u := range users {
		f.give(u, i%4)
	}
	check := func(open bool, u string) (same bool) {
		shop, err := f.st.Shop(u)
		exclusiveOK(t, err)
		same = true
		if !open && shop.Level != nil {
			t.Fatal("levels shown", shop.Level)
		}
		for _, got := range shop.Products {
			p := products[slices.IndexFunc(products, func(p Product) bool { return p.ID == got.ID })]
			want, group, name, err := oldPriceFor(f.st.db, u, p.ID, p.Price)
			exclusiveOK(t, err)
			if got.Price == want && got.Special == (group != "") && got.ListPrice == 0 && got.PriceName == "" {
				if open {
					continue
				}
			} else if same = false; !open {
				t.Fatalf("%+v, want %d %q", got, want, group)
			} else {
				continue
			}
			f.fund(u, want, 0)
			if want > 1 {
				f.n++
				_, err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: want - 1, Idem: newIdem()})
				wantCode(t, err, "price_changed")
			}
			o, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: want, Idem: newIdem()})
			exclusiveOK(t, err)
			if o.Cash+o.Bonus != want || o.GroupName != name {
				t.Fatalf("%+v, want %d %q", o, want, name)
			}
		}
		return same
	}
	for _, u := range users {
		check(false, u)
	}
	// Open to insiders: only they see anything of it.
	f.openLevels(FeatureInsiders)
	_, err := f.st.db.Exec(`UPDATE tenants SET insider=1 WHERE id=?`, users[11])
	exclusiveOK(t, err)
	for _, u := range users[:11] {
		check(false, u)
	}
	if check(true, users[11]) || f.level(users[11]) == nil {
		t.Fatal("an insider has no level")
	}
	f.openLevels(FeatureOn)
	if changed := slices.IndexFunc(users[:11], func(u string) bool { return !check(true, u) }); changed < 0 {
		t.Fatal("open levels change nothing, so this test proves nothing")
	}
	f.openLevels(FeatureOff)
	for _, u := range users {
		check(false, u)
	}
}

func TestWhatCountsAsSpent(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	f.device(u)
	p, help := f.plus(10000), f.product(Product{Effect: EffectManual, Price: 1000})
	renew := f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 9000})
	f.fund(u, 30000, 4000) // neither what is paid in nor what is given counts
	f.spent(u, 0, 0)
	first := f.buy(u, p, "") // no card yet
	if first.Bonus != 4000 || first.Cash != 6000 {
		t.Fatalf("%+v", first)
	}
	f.spent(u, 0, 0)
	exclusiveOK(t, f.st.CancelOrder(first.ID, u, "tenant:"+u, ""))
	f.spent(u, 0, 0)
	card := f.readyCard("a", "plus").ID
	first = f.buy(u, p, "")
	f.spent(u, 6000, 0) // without the bonus
	second := f.buy(u, renew, first.ID)
	f.spent(u, 6000, 0) // it waits for the first to end
	job := f.buy(u, help, "")
	f.spent(u, 6000, 0)
	exclusiveOK(t, f.st.CompleteOrder(job.ID, "", "platform"))
	f.spent(u, 7000, 0)
	// A replacement is the same order.
	exclusiveOK(t, f.st.ReissueOrder(first.ID, card, "", "platform"))
	f.spent(u, 7000, 0)
	f.readyCard("b", "plus")
	exclusiveOK(t, f.st.DispatchShop())
	f.spent(u, 7000, 0)
	f.now = f.now.Add(28*day + time.Minute)
	f.readyCard("c", "plus")
	exclusiveOK(t, f.st.ShopPass())
	exclusiveOK(t, f.st.DispatchShop())
	if o := f.order(second.ID); o.Status != OrderActive {
		t.Fatalf("%+v", o)
	}
	f.spent(u, 16000, 1)
	// Half of the renewal comes back, and with it the level goes.
	f.now = f.now.Add(26 * day)
	q, err := f.st.RefundOrder(second.ID, "", "platform")
	exclusiveOK(t, err)
	f.spent(u, 16000-q.Cash, 1)
	v, err := f.st.Levels()
	exclusiveOK(t, err)
	v.Levels[0].Spent = 16000 - q.Cash + 1
	exclusiveOK(t, f.st.SaveLevels(v.Levels, v.Version, false, "platform"))
	f.spent(u, 16000-q.Cash, 0)
	v.Levels[0].Spent--
	exclusiveOK(t, f.st.SaveLevels(v.Levels, v.Version+1, false, "platform"))
	f.spent(u, 16000-q.Cash, 1)
}

func TestLevelIsReachedAtOnce(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	p := f.plus(5000)
	renew := f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 4900})
	f.levelPrices(p, 0, 4800, 4600, 4400)
	f.levelPrices(renew, 0, 4700, 0, 4300)
	f.openLevels(FeatureOn)
	f.fund(u, 100000, 0)
	for _, name := range []string{"a", "b", "c", "d"} {
		f.readyCard(name, "plus")
	}
	if v := f.level(u); v == nil || v.Rank != 0 || v.Name != "" || v.Up != nil || v.Next == nil || *v.Next != (LevelNext{"新月", 10000}) {
		t.Fatalf("%+v", v)
	}
	f.buy(u, p, "")
	if v := f.level(u); v.Next.Need != 5000 || v.Up != nil {
		t.Fatalf("%+v", v.Next)
	}
	o := f.buy(u, p, "") // reaches 100.00, still at the old price
	if q := f.quoteFor(o.ID); q.Pay != 5000 || q.Kind != "" {
		t.Fatalf("%+v", q)
	}
	v := f.level(u)
	if v.Rank != 1 || v.Name != "新月" || v.Next == nil || *v.Next != (LevelNext{"弦月", 20000}) || v.Up == nil || *v.Up != (LevelUp{renew.ID, 4700, 4900}) {
		t.Fatalf("%+v %+v %+v", v, v.Next, v.Up)
	}
	if len(v.Products) != 2 || !slices.Equal(v.Products[0].Prices, []int64{4800, 4600, 4400}) && !slices.Equal(v.Products[1].Prices, []int64{4800, 4600, 4400}) {
		t.Fatalf("%+v", v.Products)
	}
	_, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: 5000, Idem: "oldpage"})
	wantCode(t, err, "price_changed")
	p.Price = 4800
	o = f.buy(u, p, "")
	if q := f.quoteFor(o.ID); q != (Quote{List: 5000, Base: 5000, Own: 4800, Pay: 4800, Kind: KindLevel, KindID: "1", KindName: "新月"}) || o.Cash != 4800 || o.GroupName != "" {
		t.Fatalf("%+v %+v", q, o)
	}
	// It is told once. A rank that is not reached cannot be marked as seen.
	exclusiveOK(t, f.st.SeenLevel(u, 3))
	if v = f.level(u); v.Up != nil {
		t.Fatal("told again")
	}
	f.give(u, 2)
	if v = f.level(u); v.Up == nil || *v.Up != (LevelUp{p.ID, 4600, 4800}) { // the renewal costs the same at both
		t.Fatalf("%+v", v.Up)
	}
	exclusiveOK(t, f.st.SeenLevel(u, 2))
	f.give(u, 0)
	f.give(u, 2)
	if v = f.level(u); v.Rank != 2 || v.Up != nil {
		t.Fatalf("%+v", v)
	}
	f.give(u, 3)
	if v = f.level(u); v.Rank != 3 || v.Next != nil || v.Up == nil || v.Up.ProductID != renew.ID {
		t.Fatalf("%+v", v)
	}
	// Names on orders stay as they were.
	a, err := f.st.Levels()
	exclusiveOK(t, err)
	a.Levels[0].Name = "月牙"
	exclusiveOK(t, f.st.SaveLevels(a.Levels, a.Version, true, "platform"))
	if q := f.quoteFor(o.ID); q.KindName != "新月" {
		t.Fatalf("%+v", q)
	}
}

// Whoever has a better price anyway is not told to buy more for nothing.
func TestLevelsOfAGroupMember(t *testing.T) {
	f := newShop(t)
	u := f.user("old", "")
	p, other := f.plus(10000), f.product(Product{Effect: EffectManual, Price: 3000})
	f.levelPrices(p, 8000, 9700, 9400, 9000)
	f.group("老用户", map[string]int64{p.ID: 6000, other.ID: 3500}, u)
	f.openLevels(FeatureOn)
	if v := f.level(u); v != nil {
		t.Fatalf("%+v", v)
	}
	f.give(u, 1)
	if v := f.level(u); v == nil || v.Name != "新月" || v.Next != nil || v.Up != nil || len(v.Products) != 0 {
		t.Fatalf("%+v", v)
	}
	if price, special := f.price(u, p.ID); price != 6000 || !special {
		t.Fatal(price, special)
	}
	if price, special := f.price(u, other.ID); price != 3000 || special {
		t.Fatal(price, special)
	}
	// 9400 is the first that is better than 9500.
	f.group("朋友", map[string]int64{p.ID: 9500}, u)
	if v := f.level(u); v.Next == nil || *v.Next != (LevelNext{"弦月", 30000}) || !slices.Equal(v.Products[0].Prices, []int64{9500, 9400, 9000}) {
		t.Fatalf("%+v", v)
	}
}

// What the user sees when they go to pay is what they pay, however long the
// money takes and whatever happens to levels and groups in between.
func TestPaymentKeepsItsQuote(t *testing.T) {
	const closed, open = FeatureOff, FeatureOn
	type world struct {
		*shopFixture
		u, g string
		p    Product
	}
	for _, c := range []struct {
		name   string
		open   int64
		member bool
		rank   int
		change func(*world)
		pay    int64
		fails  bool
	}{
		{"升级", open, false, 1, func(w *world) { w.give(w.u, 3) }, 9700, false},
		{"降级", open, false, 3, func(w *world) { w.give(w.u, 0) }, 9000, false},
		{"改会员价", open, false, 1, func(w *world) { w.levelPrices(w.p, 0, 9900, 0, 0) }, 9700, false},
		{"调高最低成交价", open, false, 3, func(w *world) { w.levelPrices(w.p, 10000, 0, 0, 0) }, 9000, false},
		{"关闭", open, false, 2, func(w *world) { w.openLevels(closed) }, 9400, false},
		{"开放", closed, false, 2, func(w *world) { w.openLevels(open) }, 10000, false},
		{"移出价格组", closed, true, 0, func(w *world) {
			_, err := w.st.RemoveGroupMembers(w.g, []string{w.u}, "platform")
			exclusiveOK(w.t, err)
		}, 8000, false},
		{"删除价格组", open, true, 3, func(w *world) { exclusiveOK(w.t, w.st.DeletePriceGroup(w.g, "platform")) }, 8000, false},
		{"改普通价", open, false, 0, func(w *world) { w.reprice(w.p, 10100) }, 10000, true},
		{"降普通价", open, false, 0, func(w *world) { w.reprice(w.p, 9900) }, 10000, true},
		// These two paid the same before and after, so nothing speaks against it.
		{"改普通价，组价不变", closed, true, 0, func(w *world) { w.reprice(w.p, 11000) }, 8000, false},
		{"改普通价，会员价不变", open, false, 1, func(w *world) { w.reprice(w.p, 11000) }, 9700, false},
		{"改普通价又升级", open, false, 1, func(w *world) { w.reprice(w.p, 11000); w.give(w.u, 2) }, 9700, true},
		{"改名", open, false, 1, func(w *world) {
			p := w.p
			p.Name = "另一件"
			_, err := w.st.SaveProduct(p, false, "platform")
			exclusiveOK(w.t, err)
		}, 9700, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newShop(t)
			w := &world{shopFixture: f, u: f.user("alice", ""), p: f.plus(10000)}
			f.levelPrices(w.p, 0, 9700, 9400, 9000)
			f.openLevels(c.open)
			f.give(w.u, c.rank)
			if c.member {
				w.g = f.group("老用户", map[string]int64{w.p.ID: 8000}, w.u)
			}
			f.readyCard("card", "plus")
			p := w.p
			p.Price = c.pay
			top, err := f.payFor(w.u, p, "", c.pay)
			exclusiveOK(t, err)
			c.change(w)
			f.arrive(top)
			exclusiveOK(t, f.st.SettlePurchases())
			got := f.purchase(top)
			if c.fails {
				if got.Status != PurchaseFailed {
					t.Fatalf("%+v", got)
				}
				f.orders(w.u, 0)
				f.wallet(w.u, c.pay, 0)
				return
			}
			if got.Status != PurchasePlaced {
				t.Fatalf("%+v", got)
			}
			f.wallet(w.u, 0, 0)
			o := f.orders(w.u, 1)[0]
			paid, err := quoteOf(f.st.db, top.No)
			exclusiveOK(t, err)
			if q := f.quoteFor(o.ID); q.Pay != c.pay || o.Cash != c.pay || q.Kind != paid.Kind || q.KindName != paid.KindName {
				t.Fatalf("%+v %+v", q, o)
			}
			if c.member != (f.order(o.ID).GroupName == "老用户") {
				t.Fatal("group on the order", f.order(o.ID).GroupName)
			}
		})
	}
}

func (f *shopFixture) reprice(p Product, price int64) {
	f.t.Helper()
	p.Price = price
	_, err := f.st.SaveProduct(p, false, "platform")
	exclusiveOK(f.t, err)
}

// A renewal is sold at the terms of its payment, also when an older server has
// opened that and kept no quote.
func TestRenewalKeepsItsLevelPrice(t *testing.T) {
	for _, old := range []bool{false, true} {
		f := newShop(t)
		u := f.user("alice", "")
		f.device(u)
		f.readyCard("card", "plus")
		p := f.plus(10000)
		renew := f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 9000})
		f.levelPrices(renew, 0, 8800, 8500, 8000)
		f.openLevels(FeatureOn)
		f.fund(u, 10000, 0)
		o := f.buy(u, p, "")
		renew.Price = 8800
		top, err := f.payFor(u, renew, o.ID, 8800)
		exclusiveOK(t, err)
		if old {
			_, err = f.st.db.Exec(`DELETE FROM price_quotes`)
			exclusiveOK(t, err)
		}
		f.levelPrices(renew, 0, 0, 0, 0)
		v := f.st
		renew.Price = 9000
		exclusiveOK(t, v.DeleteProduct(renew.ID, renew.Version, "platform"))
		f.arrive(top)
		got := f.orders(u, 2)[0]
		if got.Cash != 8800 || !got.Pending {
			t.Fatalf("%+v", got)
		}
		q, err := f.st.OrderQuote(got.ID)
		exclusiveOK(t, err)
		if old != (q == nil) || !old && *q != (Quote{List: 9000, Base: 9000, Own: 8800, Pay: 8800, Kind: KindLevel, KindID: "1", KindName: "新月"}) {
			t.Fatalf("%+v", q)
		}
	}
}

// A payment that an older server has opened orders at the price it was made
// for, if that is still the price.
func TestPaymentWithoutAQuote(t *testing.T) {
	for _, up := range []bool{false, true} {
		f := newShop(t)
		u := f.user("alice", "")
		p := f.plus(10000)
		f.levelPrices(p, 0, 9700, 9400, 9000)
		top, err := f.payFor(u, p, "", 10000)
		exclusiveOK(t, err)
		_, err = f.st.db.Exec(`DELETE FROM price_quotes`)
		exclusiveOK(t, err)
		if up {
			f.openLevels(FeatureOn)
			f.give(u, 1)
		}
		f.arrive(top)
		if want := map[bool]string{false: PurchasePlaced, true: PurchaseFailed}[up]; f.purchase(top).Status != want {
			t.Fatalf("%+v", f.purchase(top))
		}
	}
}

func TestLevelSettings(t *testing.T) {
	f := newShop(t)
	a, b, c := f.user("aa", ""), f.user("bb", ""), f.user("cc", "")
	job := f.product(Product{Effect: EffectManual, Price: 35000})
	for _, u := range []string{a, b} {
		f.fund(u, 35000, 0)
		exclusiveOK(t, f.st.CompleteOrder(f.buy(u, job, "").ID, "", "platform"))
	}
	v, err := f.st.Levels()
	exclusiveOK(t, err)
	if v.Open != FeatureOff || v.Version != 1 || !slices.Equal(v.Levels, []Level{{1, "新月", 10000}, {2, "弦月", 30000}, {3, "满月", 80000}}) || len(v.Users) < 3 {
		t.Fatalf("%+v", v)
	}
	bad := func(change func([]Level) []Level) {
		t.Helper()
		if err := f.st.SaveLevels(change(slices.Clone(v.Levels)), v.Version, false, "platform"); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
	bad(func(l []Level) []Level { return l[:2] })
	bad(func(l []Level) []Level { l[0].Name = " "; return l })
	bad(func(l []Level) []Level { l[0].Name = strings.Repeat("月", 9); return l })
	bad(func(l []Level) []Level { l[2].Name = l[0].Name; return l })
	bad(func(l []Level) []Level { l[0].Spent = 0; return l })
	bad(func(l []Level) []Level { l[1].Spent = l[0].Spent; return l })
	bad(func(l []Level) []Level { slices.Reverse(l); return l })
	l := slices.Clone(v.Levels)
	l[1].Spent = 40000
	exclusiveOK(t, f.st.SaveLevels(l, 1, true, "platform"))
	f.spent(a, 35000, 2)
	f.spent(c, 0, 0)
	wantCode(t, f.st.SaveLevels(l, 1, true, "platform"), "levels_changed")
	f.give(b, 0) // back to what was paid
	f.spent(b, 35000, 1)
	exclusiveOK(t, f.st.SaveLevels(v.Levels, 3, false, "platform"))
	f.spent(b, 35000, 2)
	if err = f.st.SetUserLevel("nobody", 1, 4, "platform"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, err := range []error{f.st.SetUserLevel(a, 4, 4, "platform"), f.st.SetUserLevel(a, -1, 4, "platform"), f.st.OpenLevels(3, 4, "platform"), f.st.OpenLevels(-1, 4, "platform")} {
		if !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}

	save := func(floor int64, prices ...int64) error {
		v, err := f.st.Levels()
		exclusiveOK(t, err)
		return f.st.SaveLevelPrices(LevelPricing{ID: job.ID, Version: job.Version, Floor: floor, Prices: memberPrices(prices)}, v.Version, "platform")
	}
	for _, x := range [][]int64{{35001, 0, 0, 0}, {0, 35001, 0, 0}, {0, 30000, 31000, 0}, {0, 30000, 0, 31000}, {29000, 0, 0, 28000}, {0, -1, 0, 0}, {-1, 0, 0, 0}} {
		if err = save(x[0], x[1:]...); !errors.Is(err, ErrInvalid) {
			t.Fatal(x, err)
		}
	}
	exclusiveOK(t, save(28000, 30000, 0, 28000))
	if v, err = f.st.Levels(); err != nil || v.Products[0].Prices != (memberPrices{30000, 0, 28000}) || v.Products[0].Floor != 28000 {
		t.Fatalf("%+v %v", v.Products, err)
	}
	wantCode(t, f.st.SaveLevelPrices(v.Products[0], v.Version-1, "platform"), "levels_changed")
	stale := v.Products[0]
	stale.Version--
	wantCode(t, f.st.SaveLevelPrices(stale, v.Version, "platform"), "product_changed")
	// Preparing prices is no change of the product for whoever is looking at it.
	if list, _ := f.st.Products(true); list[0].Version != job.Version {
		t.Fatal("the product has a new version")
	}
	exclusiveOK(t, save(0, 0, 0, 0))
	if v, _ = f.st.Levels(); v.Products[0].Prices != (memberPrices{}) || v.Products[0].Floor != 0 {
		t.Fatalf("%+v", v.Products)
	}
	exclusiveOK(t, save(100, 200, 0, 0))
	f.discontinue(job) // it stays because of its orders
	for _, table := range []string{"level_prices", "product_floors"} {
		if ids, _ := f.st.queryIDs(`SELECT product_id FROM ` + table); len(ids) != 0 {
			t.Fatal(table, ids)
		}
	}
	wantCode(t, save(0, 0, 0, 0), "product_deleted")
}

// The servers before this do not have the tables. They go on with what this one
// has written, and this one goes on with what they have.
func TestLevelTablesAreAdded(t *testing.T) {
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
	want := schemaColumns(t, f.st.db)
	u := f.quickUser("alice")
	f.fund(u, 30000, 0)
	p := f.product(Product{Effect: EffectManual, Price: 15000})
	exclusiveOK(t, f.st.CompleteOrder(f.buy(u, p, "").ID, "", "platform"))
	before := f.rows("member_levels", "level_prices", "member_users", "product_floors", "price_quotes")
	_, err = f.st.db.Exec(`DROP TABLE level_prices; DROP TABLE member_levels; DROP TABLE member_users; DROP TABLE product_floors; DROP TABLE price_quotes`)
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.Close())

	f = open()
	if got := schemaColumns(t, f.st.db); len(got) != len(want) {
		t.Fatal("tables are missing")
	}
	if after := f.rows("member_levels", "level_prices", "member_users", "product_floors", "price_quotes"); !slices.Equal(before, after) {
		t.Fatalf("something else has changed\n%q\n%q", before, after)
	}
	f.spent(u, 15000, 1)
	f.levelPrices(p, 100, 14000, 0, 0)
	f.openLevels(FeatureOn)
	exclusiveOK(t, f.st.Close())
	f = open() // nothing goes back to the start
	if a, err := f.st.Levels(); err != nil || a.Version != 3 || a.Open != FeatureOn {
		t.Fatalf("%+v %v", a, err)
	}
	// An older server deletes a product that nobody has bought without knowing of its prices.
	q := f.product(Product{Name: "没人买", Effect: EffectManual, Price: 500})
	f.levelPrices(q, 100, 400, 0, 0)
	_, err = f.st.db.Exec(`DELETE FROM shop_products WHERE id=?`, q.ID)
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.Close())
}

// Somebody with a price of their group never learns the normal price, whatever
// the price of their level is compared with.
func TestGroupMembersDoNotSeeTheNormalPrice(t *testing.T) {
	f := newShop(t)
	u, other := f.user("old", ""), f.user("fresh", "")
	p := f.plus(10000)
	f.levelPrices(p, 0, 9000, 0, 0)
	f.group("老用户", map[string]int64{p.ID: 9500}, u)
	f.openLevels(FeatureOn)
	f.give(u, 1)
	f.give(other, 1)
	for user, want := range map[string]Product{u: {ListPrice: 9500, ListName: "原价"}, other: {ListPrice: 10000, ListName: "普通价"}} {
		shop, err := f.st.Shop(user)
		exclusiveOK(t, err)
		got := shop.Products[0]
		if got.Price != 9000 || got.ListPrice != want.ListPrice || got.ListName != want.ListName || got.PriceName != "新月" || got.Special {
			t.Fatalf("%+v", got)
		}
		if up := shop.Level.Up; up == nil || up.Was != want.ListPrice {
			t.Fatalf("%+v", up)
		}
	}
	f.fund(u, 9000, 0)
	p.Price = 9000
	if q := f.quoteFor(f.buy(u, p, "").ID); q.List != 10000 || q.Base != 9500 || q.Pay != 9000 {
		t.Fatalf("%+v", q)
	}
}

// An old page must not open again what somebody else has just closed.
func TestLevelChangesNeedTheVersionThatWasRead(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	old := f.levelsVersion()
	f.openLevels(FeatureOn)
	seen := f.levelsVersion()
	f.openLevels(FeatureOff)
	f.give(u, 1)
	for _, v := range []int64{0, old, seen, f.levelsVersion() - 1, f.levelsVersion() + 1} {
		wantCode(t, f.st.OpenLevels(FeatureOn, v, "platform"), "levels_changed")
		wantCode(t, f.st.SetUserLevel(u, 3, v, "platform"), "levels_changed")
	}
	a, err := f.st.Levels()
	exclusiveOK(t, err)
	if a.Open != FeatureOff || a.Users[slices.IndexFunc(a.Users, func(x LevelUser) bool { return x.ID == u })].AtLeast != 1 {
		t.Fatalf("%+v", a)
	}
	var wg sync.WaitGroup
	var done atomic.Int32
	for range 8 {
		wg.Go(func() {
			if f.st.OpenLevels(FeatureInsiders, a.Version, "platform") == nil {
				done.Add(1)
			}
		})
	}
	wg.Wait()
	if done.Load() != 1 {
		t.Fatal(done.Load(), "went through")
	}
}

// What the administrator is told before opening is what happens then.
func TestWhoPaysLessOnceLevelsAreOpen(t *testing.T) {
	f := newShop(t)
	p, hidden := f.plus(10000), f.product(Product{Effect: EffectManual, Price: 3000})
	f.levelPrices(p, 0, 9700, 9400, 0)
	f.levelPrices(hidden, 0, 100, 0, 0)
	hidden.Listed = false
	_, err := f.st.SaveProduct(hidden, false, "platform")
	exclusiveOK(t, err)
	users := map[string]string{}
	for _, name := range []string{"none", "level", "insider", "cheap", "dear", "gone"} {
		users[name] = f.quickUser(name)
	}
	for _, name := range []string{"level", "insider", "cheap", "gone"} {
		f.give(users[name], 1)
	}
	f.group("便宜", map[string]int64{p.ID: 8000}, users["cheap"])
	f.group("更贵", map[string]int64{p.ID: 12000}, users["dear"]) // back to the normal price
	_, err = f.st.db.Exec(`UPDATE tenants SET insider=1 WHERE id IN (?,?)`, users["insider"], users["cheap"])
	exclusiveOK(t, err)
	_, err = f.st.db.Exec(`UPDATE tenants SET status='suspended' WHERE id=?`, users["gone"])
	exclusiveOK(t, err)
	told := func() LevelReach { a, err := f.st.Levels(); exclusiveOK(t, err); return a.Cheaper }
	before := map[string]int64{}
	for name, u := range users {
		before[name], _ = f.price(u, p.ID)
	}
	if got := told(); got != (LevelReach{Insiders: 1, All: 3}) {
		t.Fatalf("%+v", got)
	}
	for open, want := range map[int64]int{FeatureInsiders: 1, FeatureOn: 3} {
		f.openLevels(open)
		n := 0
		for name, u := range users {
			if now, _ := f.price(u, p.ID); now < before[name] && name != "gone" {
				n++
			}
		}
		if n != want || told().All != 3 { // the same whatever is open now
			t.Fatal(open, n, want, told())
		}
	}
}

// If the group pays more than the normal price, a member of it gets the price of
// the level alone: whatever it is compared with would give the normal price away.
func TestLevelPriceStandsAloneForADearGroup(t *testing.T) {
	f := newShop(t)
	u := f.user("dear", "")
	p, other := f.plus(5000), f.product(Product{Effect: EffectManual, Price: 3000})
	f.group("更贵", map[string]int64{p.ID: 5500}, u)
	f.openLevels(FeatureOn)
	for _, c := range []struct {
		prices []int64
		rank   int
		want   int64
	}{{[]int64{4500, 0, 0}, 1, 4500}, {[]int64{0, 4500, 4000}, 2, 4500}, {[]int64{0, 4500, 4000}, 3, 4000}} {
		f.levelPrices(p, 0, c.prices...)
		f.give(u, c.rank)
		shop, err := f.st.Shop(u)
		exclusiveOK(t, err)
		got := shop.Products[slices.IndexFunc(shop.Products, func(x Product) bool { return x.ID == p.ID })]
		if got.Price != c.want || got.ListPrice != 0 || got.ListName != "" || got.PriceName == "" || got.Special {
			t.Fatalf("%+v", got)
		}
		if text, _ := json.Marshal(shop); strings.Contains(string(text), "5000") || strings.Contains(string(text), "5500") || len(shop.Level.Products) != 0 || shop.Level.Up != nil {
			t.Fatalf("%s", text)
		}
	}
	// Another product, whose normal price they pay anyway, is told as always.
	f.levelPrices(other, 0, 2800, 0, 0)
	v := f.level(u)
	if len(v.Products) != 1 || v.Products[0].ID != other.ID || v.Up == nil || *v.Up != (LevelUp{other.ID, 2800, 3000}) {
		t.Fatalf("%+v", v)
	}
}
