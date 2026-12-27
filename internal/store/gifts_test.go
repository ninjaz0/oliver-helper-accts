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

func (f *shopFixture) giftAdmin() GiftAdmin {
	f.t.Helper()
	v, err := f.st.GiftAdmin()
	exclusiveOK(f.t, err)
	return v
}

func (f *shopFixture) openGifts(open int64) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.OpenGifts(open, f.giftAdmin().Version, "platform"))
}

func (f *shopFixture) giftRequest(p Product, price int64) GiftRequest {
	f.t.Helper()
	f.n++
	var version int64
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT version FROM shop_products WHERE id=?`, p.ID).Scan(&version))
	return GiftRequest{ProductID: p.ID, Price: price, Idem: fmt.Sprint("gift", f.n), Seen: &SeenShop{Version: version}}
}

func (f *shopFixture) buyGift(user string, p Product) Gift {
	f.t.Helper()
	g, err := f.st.BuyGift(Buyer{Tenant: user}, f.giftRequest(p, p.Price))
	exclusiveOK(f.t, err)
	return g
}

func (f *shopFixture) redeem(user, code string) Order {
	f.t.Helper()
	o, err := f.st.RedeemGift(user, code)
	exclusiveOK(f.t, err)
	return o
}

// batch makes codes and reads them out.
func (f *shopFixture) batch(p Product, n int64) (id string, codes []string) {
	f.t.Helper()
	f.n++
	exclusiveOK(f.t, f.st.MakeGifts(GiftBatchInput{ProductID: p.ID, Count: n, Note: "论坛", Idem: fmt.Sprint("batch", f.n)}, f.giftAdmin().Version, "platform"))
	id = f.giftAdmin().Batches[0].ID
	_, codes, err := f.st.ExportGifts(id, "platform")
	exclusiveOK(f.t, err)
	return id, codes
}

func (f *shopFixture) giftState(id string) giftCode {
	f.t.Helper()
	g, err := scanGift(f.st.db.QueryRow(`SELECT `+giftColumns+`WHERE g.id=?`, id))
	exclusiveOK(f.t, err)
	return g
}

// giftBooks holds whatever has happened: money and codes belong together.
func (f *shopFixture) giftBooks() {
	f.t.Helper()
	for what, q := range map[string]string{
		"a code whose money is not in the ledger": `SELECT g.id FROM gift_codes g WHERE g.buyer_id IS NOT NULL AND (g.cash-g.refunded_cash<>(SELECT -COALESCE(sum(e.cash),0) FROM wallet_entries e WHERE e.ref=g.id AND e.tenant_id=g.buyer_id)
 OR g.bonus-g.refunded_bonus<>(SELECT -COALESCE(sum(e.bonus),0) FROM wallet_entries e WHERE e.ref=g.id AND e.tenant_id=g.buyer_id))`,
		"money for a code that is not there":        `SELECT e.ref FROM wallet_entries e WHERE e.ref LIKE 'gft_%' AND NOT EXISTS(SELECT 1 FROM gift_codes g WHERE g.id=e.ref AND g.buyer_id=e.tenant_id)`,
		"a code at another price than was agreed":   `SELECT g.id FROM gift_codes g LEFT JOIN price_quotes q ON q.ref=g.id WHERE g.buyer_id IS NOT NULL AND (q.ref IS NULL OR q.pay<>g.cash+g.bonus OR q.coupon_id<>'') OR g.buyer_id IS NULL AND q.ref IS NOT NULL`,
		"an order from a code that says a price":    `SELECT o.id FROM shop_orders o JOIN gift_codes g ON g.order_id=o.id WHERE o.cash+o.bonus+o.refunded_cash+o.refunded_bonus<>0 OR EXISTS(SELECT 1 FROM price_quotes q WHERE q.ref=o.id)`,
		"an order for something else":               `SELECT o.id FROM shop_orders o JOIN gift_codes g ON g.order_id=o.id WHERE o.product_id<>g.product_id OR o.name<>g.name OR o.plan<>g.plan OR o.days<>g.days OR o.rebate_bp<>g.rebate_bp`,
		"a free order without a code":               `SELECT o.id FROM shop_orders o WHERE o.cash+o.bonus=0 AND NOT EXISTS(SELECT 1 FROM gift_codes g WHERE g.order_id=o.id)`,
		"a code that can be used and is not paid":   `SELECT id FROM gift_codes WHERE status='open' AND refunded_cash+refunded_bonus>0`,
		"a returned code that was not paid back":    `SELECT id FROM gift_codes WHERE status='returned' AND (refunded_cash<>cash OR refunded_bonus<>bonus)`,
		"an open code that its buyer cannot read":   `SELECT id FROM gift_codes WHERE status='open' AND buyer_id IS NOT NULL AND enc_code IS NULL`,
		"a closed code that can still be read":      `SELECT id FROM gift_codes WHERE status IN ('redeemed','returned') AND enc_code IS NOT NULL`,
		"a delivered code that was not booked":      `SELECT g.id FROM gift_codes g JOIN shop_orders o ON o.id=g.order_id WHERE (g.delivered_at>0)<>(o.started_at>0)`,
		"a cancelled code that was not settled":     `SELECT g.id FROM gift_codes g JOIN shop_orders o ON o.id=g.order_id WHERE (g.settled_at>0)<>(o.status IN ('cancelled','refunded'))`,
		"a rebate for somebody else":                `SELECT r.order_id FROM rebates r JOIN gift_codes g ON g.order_id=r.order_id LEFT JOIN tenants t ON t.id=g.buyer_id WHERE COALESCE(t.invited_by,'')<>r.tenant_id`,
		"a rebate for more than what was paid here": `SELECT r.order_id FROM rebates r JOIN gift_codes g ON g.order_id=r.order_id WHERE r.status<>'void' AND r.amount>(g.cash-g.refunded_cash)*g.rebate_bp/10000`,
	} {
		ids, err := f.st.queryIDs(q)
		exclusiveOK(f.t, err)
		if len(ids) > 0 {
			f.t.Fatal(what, ids)
		}
	}
	bad, err := f.st.WalletMismatches()
	exclusiveOK(f.t, err)
	if len(bad) > 0 {
		f.t.Fatal("ledger mismatch", bad)
	}
}

func TestGiftFromOneUserToAnother(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	boss := f.quickUser("boss")
	alice := f.friend(boss, "alice")
	bob := f.quickUser("bob")
	p := f.plus(10000)
	f.fund(alice, 12000, 500)

	g := f.buyGift(alice, p)
	if len(g.Code) != 19 || g.Tail != g.Code[15:] || g.Price != 10000 || g.Status != GiftOpen || g.Name != p.Name {
		t.Fatalf("%+v", g)
	}
	f.wallet(alice, 2500, 0)
	f.giftBooks()
	if v, err := f.st.LookGift(bob, strings.ToLower(g.Code)); err != nil || v != (GiftOffer{Name: p.Name, Plan: "plus", Days: 28, Waits: true}) {
		t.Fatal(v, err)
	}
	if v, err := f.st.CoverOfGift(g.Code); err != nil || v.Status != CoverWaits {
		t.Fatal(v, err)
	}
	f.spent(alice, 0, 0)

	// Nobody has a card, so it waits. No money of anybody moves.
	o := f.redeem(bob, " "+strings.ReplaceAll(g.Code, "-", " "))
	if o.Status != OrderQueued || !o.Gift || o.Cash+o.Bonus != 0 || o.TenantID != bob {
		t.Fatalf("%+v", o)
	}
	if again := f.redeem(bob, g.Code); again.ID != o.ID {
		t.Fatal(again.ID, o.ID)
	}
	f.wallet(bob, 0, 0)
	f.spent(alice, 0, 0)
	_, err := f.st.LookGift(bob, g.Code)
	wantCode(t, err, "gift_mine")
	_, err = f.st.LookGift(boss, g.Code)
	wantCode(t, err, "gift_redeemed")
	_, err = f.st.RedeemGift(boss, g.Code)
	wantCode(t, err, "gift_redeemed")
	wantCode(t, f.st.ReturnGift(g.ID, alice, "tenant:"+alice), "gift_redeemed")
	wantCode(t, f.st.CancelOrder(o.ID, bob, "tenant:"+bob, ""), "gift_order")
	if v, _ := f.st.CoverOfGift(g.Code); v.Status != CoverTaken {
		t.Fatal(v)
	}
	if list, err := f.st.Gifts(alice); err != nil || len(list) != 1 || list[0].Code != "" || list[0].Status != GiftRedeemed {
		t.Fatalf("%+v %v", list, err)
	}

	// The full time starts with the delivery. The buyer has paid, so the buyer gets a
	// code to invite others with, and the inviter of the buyer gets the rebate.
	f.now = f.now.Add(40 * 24 * time.Hour)
	f.renewTokens()
	card := f.readyCard("one", "plus").ID
	f.dispatch()
	f.is(o.ID, OrderActive, card, f.now.Unix(), f.now.Unix()+28*86400)
	f.giftBooks()
	f.spent(alice, 9500, 0)
	f.spent(bob, 0, 0)
	for user, want := range map[string]bool{alice: true, bob: false} {
		if v, err := f.st.Invite(user); err != nil || (v.Code != "") != want {
			t.Fatal(user, v, err)
		}
	}
	v, err := f.st.Invite(boss)
	exclusiveOK(t, err)
	if len(v.Rebates) != 1 || v.Rebates[0].Amount != 950 || v.Rebates[0].Invitee != maskName("alice") || v.Pending != 950 {
		t.Fatalf("%+v", v)
	}
	f.now = f.now.Add(8 * 24 * time.Hour)
	f.pass()
	f.wallet(boss, 0, 950)

	// Half the time is left. The share of the price goes to the buyer, in the same parts.
	f.now = f.now.Add(6 * 24 * time.Hour)
	q, err := f.st.RefundQuote(o.ID)
	exclusiveOK(t, err)
	if q.Cash != 0 || q.Bonus != 0 || q.Gift == nil || *q.Gift != (GiftBack{Buyer: "alice", Cash: 4750, Bonus: 250}) {
		t.Fatalf("%+v %+v", q, q.Gift)
	}
	_, err = f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	f.wallet(alice, 7250, 250)
	f.wallet(bob, 0, 0)
	f.wallet(boss, 0, 475)
	f.spent(alice, 4750, 0)
	f.giftBooks()
	if list, _ := f.st.Gifts(alice); list[0].Status != GiftRefunded || list[0].Refunded != 5000 {
		t.Fatalf("%+v", list)
	}
	f.pass()
	f.wallet(alice, 7250, 250)
}

func TestGiftPaidBackBeforeDelivery(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	alice, bob := f.quickUser("alice"), f.quickUser("bob")
	p := f.plus(10000)
	f.fund(alice, 20000, 700)
	g := f.buyGift(alice, p)
	// Its buyer changes their mind. Asking twice pays once.
	wantCode(t, func() error { _, err := f.st.RedeemGift(alice, "AAAA-BBBB-CCCC-DDDD"); return err }(), "gift_invalid")
	if err := f.st.ReturnGift(g.ID, bob, "tenant:"+bob); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for range 2 {
		exclusiveOK(t, f.st.ReturnGift(g.ID, alice, "tenant:"+alice))
	}
	f.wallet(alice, 20000, 700)
	_, err := f.st.RedeemGift(bob, g.Code)
	wantCode(t, err, "gift_returned")
	// The administrator cancels the order of somebody who waits.
	g = f.buyGift(alice, p)
	o := f.redeem(bob, g.Code)
	for range 2 {
		exclusiveOK(t, f.st.CancelOrder(o.ID, "", "platform", ""))
	}
	f.wallet(alice, 20000, 700)
	f.wallet(bob, 0, 0)
	_, err = f.st.RedeemGift(alice, g.Code)
	wantCode(t, err, "gift_redeemed") // for good
	f.giftBooks()
}

// Everything that can end a code comes at the same time. One of it counts.
func TestGiftIsUsedOnce(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	alice := f.quickUser("alice")
	var users []string
	for i := range 6 {
		users = append(users, f.quickUser(fmt.Sprint("friend", i)))
	}
	p := f.plus(1000)
	f.fund(alice, 200000, 0)
	for round := range 12 {
		f.readyCard(fmt.Sprint("card", round), "plus")
		in := f.giftRequest(p, p.Price)
		var wg sync.WaitGroup
		var mu sync.Mutex
		codes := map[string]string{}
		for range 20 {
			wg.Go(func() {
				g, err := f.st.BuyGift(Buyer{Tenant: alice}, in)
				if err != nil {
					t.Error(err)
				}
				mu.Lock()
				codes[g.ID] = g.Code
				mu.Unlock()
			})
		}
		wg.Wait()
		if len(codes) != 1 {
			t.Fatal(codes)
		}
		var redeemed, returned int
		for id, code := range codes {
			for i := range 24 {
				wg.Go(func() {
					if round%2 == 0 && i%4 == 0 {
						if err := f.st.ReturnGift(id, alice, "tenant:"+alice); err == nil {
							mu.Lock()
							returned = 1
							mu.Unlock()
						}
						return
					}
					if _, err := f.st.RedeemGift(users[i%len(users)], code); err == nil {
						mu.Lock()
						redeemed = 1
						mu.Unlock()
					}
				})
			}
		}
		wg.Wait()
		if redeemed+returned != 1 {
			t.Fatal("redeemed", redeemed, "returned", returned)
		}
		f.giftBooks()
	}
	// Two codes, and money for one.
	f.fund(alice, 0, 0+1)
	w, err := f.st.Wallet(alice)
	exclusiveOK(t, err)
	_, err = f.st.AdjustWallet(alice, 1500-w.Cash-1, 0, "test", "rest", "platform")
	exclusiveOK(t, err)
	a, b := f.giftRequest(p, 1000), f.giftRequest(p, 1000)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, in := range []GiftRequest{a, b} {
		wg.Go(func() { _, errs[i] = f.st.BuyGift(Buyer{Tenant: alice}, in) })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatal(errs)
	}
	wantCode(t, errors.Join(errs...), "insufficient_balance")
	f.giftBooks()
}

func TestSignUpWithGift(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	alice := f.quickUser("alice")
	p := f.plus(10000)
	f.fund(alice, 100000, 0)
	signUp := func(name, password, code string) (string, error) {
		id, _, err := f.st.Register(RegisterInput{Username: name, Password: password, Gift: code})
		return id, err
	}
	resume := func(name, password, code string) (string, error) {
		id, _, err := f.st.ResumeGiftSignup(RegisterInput{Username: name, Password: password, Gift: code})
		return id, err
	}
	// Whoever cannot invite can still give something. Nothing is left of what fails.
	g := f.buyGift(alice, p)
	before := f.rows()
	_, err := signUp("alice", "correct horse", g.Code)
	wantCode(t, err, "username_taken")
	_, err = signUp("carol", "short", g.Code)
	if err == nil {
		t.Fatal("weak password")
	}
	_, err = signUp("carol", "correct horse", "AAAABBBBCCCCDDDD")
	wantCode(t, err, "gift_invalid")
	if !IsInviteError(err) {
		t.Fatal("no guess")
	}
	if after := f.rows(); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatal("something is left")
	}
	id, err := signUp("Carol", "correct horse", g.Code)
	exclusiveOK(t, err)
	var by, with, group string
	exclusiveOK(t, f.st.db.QueryRow(`SELECT invited_by,invite_code,price_group FROM tenants WHERE id=?`, id).Scan(&by, &with, &group))
	if by+with+group != "" {
		t.Fatal(by, with, group)
	}
	if o := f.orders(id, 1)[0]; o.Status != OrderQueued || !o.Gift {
		t.Fatalf("%+v", o)
	}
	// The answer was lost: the same words sign in, others are a guess.
	again, err := resume("carol", "correct horse", g.Code)
	if err != nil || again != id {
		t.Fatal(again, err)
	}
	_, err = resume("carol", "correct house", g.Code)
	wantCode(t, err, "gift_redeemed")
	if !IsInviteError(err) || IsGiftTaken(err) {
		t.Fatal("a guess at the password is for free")
	}
	for _, v := range [][2]string{{"dave", "correct horse"}, {"", "correct horse"}, {"carol", "short"}} {
		if again, err = resume(v[0], v[1], g.Code); again != "" || err != nil {
			t.Fatal(v, again, err)
		}
	}
	for _, name := range []string{"carol", "dave"} {
		if _, err = signUp(name, "correct horse", g.Code); !IsGiftTaken(err) || IsInviteError(err) {
			t.Fatal("the code was right", err)
		}
	}
	f.now = f.now.Add(11 * time.Minute)
	if again, err = resume("carol", "correct horse", g.Code); again != "" || err != nil {
		t.Fatal(again, err)
	}

	// Alice may invite now: whoever comes with her code counts as invited by her.
	exclusiveOK(t, f.exec(`INSERT INTO invite_codes(code,tenant_id,max_uses,created_at) VALUES('ABCDEFGHJK',?,1,0)`, alice))
	for i, want := range []string{alice, ""} { // she may invite one
		id, err = signUp(fmt.Sprint("guest", i), "correct horse", f.buyGift(alice, p).Code)
		exclusiveOK(t, err)
		exclusiveOK(t, f.st.db.QueryRow(`SELECT invited_by FROM tenants WHERE id=?`, id).Scan(&by))
		if by != want {
			t.Fatal(i, by)
		}
	}
	// Coupons for newcomers come with a gift as well.
	f.openCoupons(FeatureOn)
	f.kind(CouponInput{Way: CouponForSignup, Name: "新人券", Amount: 500, Min: 0, Days: 35})
	_, codes := f.batch(p, 1)
	id, err = signUp("erin", "correct horse", codes[0])
	exclusiveOK(t, err)
	f.has(id, 1)
	f.giftBooks()
}

func TestWhoMayBuyAndRedeemGifts(t *testing.T) {
	f := newShop(t)
	alice, bob := f.quickUser("alice"), f.quickUser("bob")
	p := f.plus(10000)
	f.fund(alice, 100000, 0)
	buy := func(user string, change func(*GiftRequest)) error {
		in := f.giftRequest(p, 10000)
		if change != nil {
			change(&in)
		}
		_, err := f.st.BuyGift(Buyer{Tenant: user}, in)
		return err
	}
	wantCode(t, buy(alice, nil), "gifts_closed")
	f.openGifts(FeatureInsiders)
	wantCode(t, buy(alice, nil), "gifts_closed")
	exclusiveOK(t, f.exec(`UPDATE tenants SET insider=1 WHERE id=?`, alice))
	exclusiveOK(t, buy(alice, nil))
	f.openGifts(FeatureOn)
	wantCode(t, buy(bob, nil), "insufficient_balance")
	wantCode(t, buy(alice, func(in *GiftRequest) { in.Price = 9999 }), "price_changed")
	wantCode(t, buy(alice, func(in *GiftRequest) { in.Seen.Version++ }), "product_changed")
	for name, in := range map[string]GiftRequest{"no version": {ProductID: p.ID, Price: 10000, Idem: "x"}, "no number": {ProductID: p.ID, Price: 10000, Seen: &SeenShop{}}} {
		if _, err := f.st.BuyGift(Buyer{Tenant: alice}, in); !errors.Is(err, ErrInvalid) {
			t.Fatal(name, err)
		}
	}
	for _, q := range []Product{f.renewal(9000), f.product(Product{Name: "协助", Effect: EffectManual, Price: 100})} {
		if _, err := f.st.BuyGift(Buyer{Tenant: alice}, f.giftRequest(q, q.Price)); !errors.Is(err, ErrInvalid) {
			t.Fatal(q.Name, err)
		}
	}
	in := f.giftRequest(p, 10000)
	first, err := f.st.BuyGift(Buyer{Tenant: alice}, in)
	exclusiveOK(t, err)
	in.Price = 1
	_, err = f.st.BuyGift(Buyer{Tenant: alice}, in)
	wantCode(t, err, "order_reused")
	in.Price = 10000

	// Codes that were sold stay good, and are still paid back, once the shop has closed.
	f.openGifts(FeatureOff)
	if again, err := f.st.BuyGift(Buyer{Tenant: alice}, in); err != nil || again != first {
		t.Fatal(again, err)
	}
	if v, err := f.st.Shop(bob); err != nil || !v.Redeem || v.Gifts || v.GiftCodes {
		t.Fatalf("%+v %v", v, err)
	}
	f.setStatus(alice, "suspended")
	_, err = f.st.RedeemGift(bob, first.Code)
	wantCode(t, err, "gift_paused")
	if v, _ := f.st.CoverOfGift(first.Code); v.Status != CoverGone {
		t.Fatal(v)
	}
	f.setStatus(alice, "active")
	set, err := f.st.ShopSettings()
	exclusiveOK(t, err)
	set.Paused = true
	exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
	_, err = f.st.RedeemGift(bob, first.Code)
	wantCode(t, err, "shop_paused")
	_, _, err = f.st.Register(RegisterInput{Username: "carol", Password: "correct horse", Gift: first.Code})
	wantCode(t, err, "shop_paused")
	set.Paused = false
	exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
	// Somebody who uses a pool, is suspended or an administrator keeps the code.
	pool := f.tenant("pooluser", TenantPoolInput{PoolID: f.pool("p", f.account("a", GrantShare))})
	_, err = f.st.RedeemGift(pool, first.Code)
	wantCode(t, err, "kind_conflict")
	yes := true
	admin, err := f.st.CreateTenant(TenantInput{Name: "admin", Username: "admin", Password: "correct horse", IsAdmin: &yes}, "platform")
	exclusiveOK(t, err)
	f.setStatus(bob, "suspended")
	for _, user := range []string{admin, bob} {
		if _, err = f.st.RedeemGift(user, first.Code); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
	}
	f.setStatus(bob, "active")
	f.redeem(bob, first.Code)
	f.giftBooks()
}

// The card of a product says what buying a code will say, whoever looks at it.
func TestGiftIsOfferedAsItCanBeBought(t *testing.T) {
	f := newShop(t)
	alice, bob := f.quickUser("alice"), f.quickUser("bob")
	p := f.product(Product{Name: "Plus", Effect: EffectExclusive, Plan: "plus", Price: 10000, Listed: true})
	manual := f.product(Product{Name: "协助", Effect: EffectManual, Price: 100, AllowQueue: true, Listed: true})
	again := f.renewal(9000)
	f.fund(alice, 100000, 0)
	f.fund(bob, 100000, 0)
	f.openGifts(FeatureOn)
	// offered: whether this user can buy it for others, and for themselves.
	offered := func(user string, others, self bool) {
		t.Helper()
		v, err := f.st.Shop(user)
		exclusiveOK(t, err)
		for _, q := range v.Products {
			if (q.ID == manual.ID || q.ID == again.ID) && q.Gift || q.ID == p.ID && (q.Gift != others || (q.Stock > 0) != self) {
				t.Fatalf("%+v", q)
			}
		}
		_, err = f.st.BuyGift(Buyer{Tenant: user}, f.giftRequest(p, 10000))
		if others {
			exclusiveOK(t, err)
		} else {
			wantCode(t, err, "sold_out")
		}
	}
	offered(alice, false, false)
	// Only insiders can sign in to this one, and a friend may be none.
	f.days(f.unseen("one", "plus"), DefaultServiceDays)
	f.signsIn("test", alice)
	offered(alice, false, true)
	offered(bob, false, false)
	f.readyCard("two", "plus")
	offered(alice, true, true)
	offered(bob, true, true)
	f.openGifts(FeatureOff)
	if v, err := f.st.Shop(alice); err != nil || slices.ContainsFunc(v.Products, func(q Product) bool { return q.Gift }) {
		t.Fatalf("%+v %v", v.Products, err)
	}
	f.openGifts(FeatureOn)
	f.breakCard(f.readyCard("three", "plus").ID)
	exclusiveOK(t, f.exec(`UPDATE exclusive_accounts SET fault='x' WHERE tenant_id IS NULL`))
	offered(bob, false, false)
	exclusiveOK(t, f.exec(`UPDATE shop_products SET allow_queue=1 WHERE id=?`, p.ID))
	offered(bob, true, false)
}

func TestGiftKeepsWhatWasAgreed(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	alice, bob := f.quickUser("alice"), f.quickUser("bob")
	p := f.plus(10000)
	exclusiveOK(t, f.exec(`UPDATE shop_products SET max_per_user=2,allow_queue=0 WHERE id=?`, p.ID))
	f.fund(alice, 100000, 0)
	_, err := f.st.BuyGift(Buyer{Tenant: alice}, f.giftRequest(p, 10000))
	wantCode(t, err, "sold_out")
	f.readyCard("one", "plus")
	a, b := f.buyGift(alice, p), f.buyGift(alice, p)
	_, err = f.st.BuyGift(Buyer{Tenant: alice}, f.giftRequest(p, 10000))
	wantCode(t, err, "limit_reached")
	_, err = f.st.PlaceOrder(alice, OrderRequest{ProductID: p.ID, Price: 10000, Idem: "own"})
	wantCode(t, err, "limit_reached")
	exclusiveOK(t, f.st.ReturnGift(b.ID, alice, "tenant:"+alice))
	b = f.buyGift(alice, p) // which makes room for another

	// No server can throw away what a paid code stands for.
	if err = f.exec(`DELETE FROM shop_products WHERE id=?`, p.ID); err == nil {
		t.Fatal("the product of a paid code was deleted")
	}

	// The product costs more, and then it is gone. The code is as good as before, also
	// without a card and for somebody who has had enough.
	f.reprice(p, 20000)
	var version int64
	exclusiveOK(t, f.st.db.QueryRow(`SELECT version FROM shop_products WHERE id=?`, p.ID).Scan(&version))
	exclusiveOK(t, f.st.DeleteProduct(p.ID, version, "platform"))
	if !f.kept(p) {
		t.Fatal("the product of a code is gone")
	}
	first, second := f.redeem(bob, a.Code), f.redeem(bob, b.Code)
	if first.Status != OrderActive || second.Status != OrderQueued || first.Days != 28 {
		t.Fatalf("%+v %+v", first, second)
	}
	exclusiveOK(t, f.st.CancelOrder(second.ID, "", "platform", ""))
	f.wallet(alice, 90000, 0)
	f.giftBooks()
	// What somebody got does not count for them.
	q := f.plus(3000)
	exclusiveOK(t, f.exec(`UPDATE shop_products SET max_per_user=1 WHERE id=?`, q.ID))
	f.redeem(bob, f.buyGift(alice, q).Code)
	f.buyWith(bob, q, 3000)
	f.giftBooks()
}

// A gift is not something that its new owner has bought, and money that has arrived
// for an order is not there for a gift.
func TestGiftBesideAPurchase(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	alice, bob := f.quickUser("alice"), f.quickUser("bob")
	p := f.plus(5000)
	f.fund(alice, 5000, 0)
	f.fund(bob, 5000, 0)
	shop, err := f.st.Shop(bob) // the window to buy is open
	exclusiveOK(t, err)
	f.redeem(bob, f.buyGift(alice, p).Code)
	_, err = f.st.PlaceOrder(bob, OrderRequest{ProductID: p.ID, Price: 5000, Idem: "own", Seen: &SeenShop{After: shop.LastOrder, Version: 1}})
	exclusiveOK(t, err)

	top, err := f.payFor(alice, p, "", 5000)
	exclusiveOK(t, err)
	exclusiveOK(t, f.exec(`UPDATE topups SET status='paid',paid_at=? WHERE no=?`, f.now.Unix(), top.No))
	f.fund(alice, 5000, 0)
	_, err = f.st.BuyGift(Buyer{Tenant: alice}, f.giftRequest(p, 5000))
	wantCode(t, err, "purchase_waiting")
	f.giftBooks()
}

func TestGiftAtTheBuyersPrice(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	p := f.plus(10000)
	users := map[string]int64{"plain": 10000, "level": 9000, "group": 8800, "both": 8800}
	ids := map[string]string{}
	for name := range users {
		ids[name] = f.quickUser(name)
		f.fund(ids[name], 100000, 0)
	}
	f.levelPrices(p, 0, 9000, 8900, 8700)
	f.openLevels(FeatureOn)
	f.openCoupons(FeatureOn)
	f.give(ids["level"], 1)
	f.give(ids["both"], 1)
	f.group("old", map[string]int64{p.ID: 8800}, ids["group"], ids["both"])
	for name, want := range users {
		f.coupon(ids[name], 1000, 0, 14)
		list, err := f.st.ProductsFor(ids[name])
		exclusiveOK(t, err)
		if list[0].Price != want {
			t.Fatal(name, list[0].Price)
		}
		_, err = f.st.BuyGift(Buyer{Tenant: ids[name]}, f.giftRequest(p, want-1000))
		wantCode(t, err, "price_changed")
		g, err := f.st.BuyGift(Buyer{Tenant: ids[name]}, f.giftRequest(p, want))
		exclusiveOK(t, err)
		if q := f.quoteFor(g.ID); q.Pay != want || q.CouponID != "" || q.List != 10000 {
			t.Fatalf("%+v", q)
		}
		f.has(ids[name], 1)
	}
	f.giftBooks()
}

func TestGiftBatch(t *testing.T) {
	f := newShop(t)
	bob := f.quickUser("bob")
	p := f.plus(10000)
	in := GiftBatchInput{ProductID: p.ID, Count: 3, Note: " 论坛 ", Idem: "one"}
	// What the scripts for a release ask before they go back, see docs/shop/gift-codes.md.
	ever := func() (yes bool) {
		exclusiveOK(t, f.st.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_sequence WHERE name='gift_codes' AND seq>0)`).Scan(&yes))
		return yes
	}
	wantCode(t, f.st.MakeGifts(in, 0, "platform"), "gifts_closed")
	if ever() {
		t.Fatal("there is no code yet")
	}
	f.openGifts(FeatureInsiders)
	version := f.giftAdmin().Version
	for _, bad := range []GiftBatchInput{{p.ID, 0, "", "x"}, {p.ID, 201, "", "x"}, {p.ID, 1, strings.Repeat("长", 101), "x"}, {p.ID, 1, "", ""}} {
		if err := f.st.MakeGifts(bad, version, "platform"); !errors.Is(err, ErrInvalid) {
			t.Fatal(bad, err)
		}
	}
	exclusiveOK(t, f.st.MakeGifts(in, version, "platform"))
	exclusiveOK(t, f.st.MakeGifts(in, version, "platform")) // the answer was lost
	in.Count = 4
	wantCode(t, f.st.MakeGifts(in, version, "platform"), "order_reused")
	if !ever() {
		t.Fatal("there are codes")
	}
	in.Idem = "two"
	wantCode(t, f.st.MakeGifts(in, version, "platform"), "gifts_changed")
	b := f.giftAdmin().Batches
	if len(b) != 1 || b[0].Count != 3 || b[0].Note != "论坛" || b[0].Readable != 3 || b[0].Exported != "" {
		t.Fatalf("%+v", b)
	}
	_, codes, err := f.st.ExportGifts(b[0].ID, "platform")
	exclusiveOK(t, err)
	f.now = f.now.Add(9 * time.Minute)
	f.pass()
	_, again, err := f.st.ExportGifts(b[0].ID, "platform")
	if err != nil || strings.Join(again, " ") != strings.Join(codes, " ") || len(codes) != 3 {
		t.Fatal(codes, again, err)
	}
	f.now = f.now.Add(time.Minute)
	_, _, err = f.st.ExportGifts(b[0].ID, "platform")
	wantCode(t, err, "gift_exported")
	f.pass()
	var kept int
	exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM gift_codes WHERE enc_code IS NOT NULL`).Scan(&kept))
	if kept != 0 || f.giftAdmin().Batches[0].Readable != 0 {
		t.Fatal(kept)
	}

	// One code and then all of them are stopped, and come back.
	list, err := f.st.GiftsOfBatch(b[0].ID)
	exclusiveOK(t, err)
	version = f.giftAdmin().Version
	exclusiveOK(t, f.st.DisableGift(list[0].ID, true, version, "platform"))
	wantCode(t, f.st.DisableGift(list[0].ID, true, version, "platform"), "gifts_changed")
	_, err = f.st.RedeemGift(bob, codes[0])
	wantCode(t, err, "gift_disabled")
	exclusiveOK(t, f.st.DisableGifts(b[0].ID, true, version+1, "platform"))
	_, err = f.st.RedeemGift(bob, codes[1])
	wantCode(t, err, "gift_disabled")
	exclusiveOK(t, f.st.DisableGifts(b[0].ID, false, version+2, "platform"))
	exclusiveOK(t, f.st.DisableGift(list[0].ID, false, version+3, "platform"))
	card := f.readyCard("one", "plus")
	o := f.redeem(bob, codes[0])
	f.redeem(bob, codes[1])
	wantCode(t, f.st.DisableGift(list[0].ID, true, version+4, "platform"), "gift_redeemed")
	if v := f.giftAdmin().Batches[0]; v.Redeemed != 2 || v.Open != 1 {
		t.Fatalf("%+v", v)
	}
	// Nobody has paid here, so nobody gets anything.
	if v, _ := f.st.Invite(bob); v.Code != "" {
		t.Fatal("an invitation for nothing")
	}
	q, err := f.st.RefundQuote(o.ID)
	if err != nil || q.Gift == nil || *q.Gift != (GiftBack{}) {
		t.Fatal(q, err)
	}
	f.breakCard(card.ID)
	_, err = f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	f.wallet(bob, 0, 0)
	f.giftBooks()
}

// An export has what can be redeemed, and only what it had is forgotten.
func TestGiftBatchWithDisabledCodes(t *testing.T) {
	f := newShop(t)
	p := f.plus(10000)
	f.openGifts(FeatureOn)
	exclusiveOK(t, f.st.MakeGifts(GiftBatchInput{ProductID: p.ID, Count: 2, Idem: "one"}, f.giftAdmin().Version, "platform"))
	id := f.giftAdmin().Batches[0].ID
	list, err := f.st.GiftsOfBatch(id)
	exclusiveOK(t, err)
	one := func(i int, off bool) {
		t.Helper()
		exclusiveOK(t, f.st.DisableGift(list[i].ID, off, f.giftAdmin().Version, "platform"))
	}
	all := func(off bool) {
		t.Helper()
		exclusiveOK(t, f.st.DisableGifts(id, off, f.giftAdmin().Version, "platform"))
	}
	is := func(readable int64, exported bool) {
		t.Helper()
		if v := f.giftAdmin().Batches[0]; v.Readable != readable || (v.Exported != "") != exported {
			t.Fatalf("%+v", v)
		}
	}
	// refused leaves nothing behind, and nothing is forgotten for it.
	refused := func(code string) {
		t.Helper()
		before := f.rows()
		_, _, err := f.st.ExportGifts(id, "platform")
		wantCode(t, err, code)
		if after := f.rows(); strings.Join(after, "\n") != strings.Join(before, "\n") {
			t.Fatal("something has changed")
		}
	}
	export := func(tails ...string) {
		t.Helper()
		_, codes, err := f.st.ExportGifts(id, "platform")
		exclusiveOK(t, err)
		var got []string
		for _, c := range codes {
			got = append(got, c[len(c)-4:])
		}
		if strings.Join(got, " ") != strings.Join(tails, " ") {
			t.Fatal(got, tails)
		}
	}
	wait := func() { f.now = f.now.Add(11 * time.Minute); f.pass() }

	one(0, true)
	one(1, true)
	is(0, false)
	refused("gift_disabled")
	wait()
	one(0, false)
	is(1, false)
	all(true)
	is(0, false)
	refused("gift_disabled")
	all(false)
	export(list[0].Tail)
	is(1, true)
	wait()
	is(0, true)
	refused("gift_exported")
	// The other one was in no file yet. It comes back alone, or with those of the last minutes.
	one(1, false)
	is(1, false)
	export(list[1].Tail)
	is(1, true)
	one(1, true)
	refused("gift_exported")
	one(1, false)
	export(list[1].Tail)
	wait()
	refused("gift_exported")
	var kept int
	exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM gift_codes WHERE enc_code IS NOT NULL`).Scan(&kept))
	if kept != 0 {
		t.Fatal(kept)
	}
	// Two within the same minutes: the second file has both.
	exclusiveOK(t, f.st.MakeGifts(GiftBatchInput{ProductID: p.ID, Count: 2, Idem: "two"}, f.giftAdmin().Version, "platform"))
	id = f.giftAdmin().Batches[0].ID
	list, err = f.st.GiftsOfBatch(id)
	exclusiveOK(t, err)
	one(1, true)
	export(list[0].Tail)
	f.now = f.now.Add(9 * time.Minute)
	one(1, false)
	is(2, false)
	export(list[0].Tail, list[1].Tail)
	f.now = f.now.Add(2 * time.Minute)
	f.pass()
	is(1, true)
	export(list[1].Tail)
}

// Whoever has a gift keeps everything that comes with an order.
func TestGiftOrderIsLikeAnyOther(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	alice, bob := f.quickUser("alice"), f.quickUser("bob")
	p, r := f.plus(10000), f.renewal(9000)
	f.fund(alice, 20000, 0)
	card := f.readyCard("one", "plus")
	o := f.redeem(bob, f.buyGift(alice, p).Code)
	start := f.now.Unix()
	f.is(o.ID, OrderActive, card.ID, start, start+28*86400)
	f.fund(bob, 9000, 0)
	next := f.buy(bob, r, o.ID)
	f.now = f.now.Add(7 * 24 * time.Hour)
	f.renewTokens()
	f.breakCard(card.ID)
	if got := f.order(o.ID); got.Status != OrderAftersale {
		t.Fatal(got.Status)
	}
	f.now = f.now.Add(24 * time.Hour)
	f.renewTokens()
	// Bob gets the money for his renewal, Alice what is left of her gift.
	q, err := f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	if q.Cash != 9000 || q.Gift.Cash != 7500 || f.order(next.ID).Status != OrderCancelled {
		t.Fatalf("%+v %+v", q, q.Gift)
	}
	f.wallet(bob, 9000, 0)
	f.wallet(alice, 17500, 0)
	f.giftBooks()
}

// An older server knows nothing of codes. It goes on with the orders all the same.
func TestGiftsAfterAnOlderServer(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(f *shopFixture, o Order)
		cash int64 // of the buyer afterwards, who had 10000 left
		paid int64 // what counts as paid
	}{
		{"delivered", func(f *shopFixture, o Order) {
			f.readyCard("one", "plus")
			f.dispatch()
		}, 10000, 10000},
		{"cancelled", func(f *shopFixture, o Order) {
			exclusiveOK(f.t, f.st.CancelOrder(o.ID, "", "tenant:"+o.TenantID, ""))
		}, 20000, 0},
		{"delivered and refunded", func(f *shopFixture, o Order) {
			f.readyCard("one", "plus")
			f.dispatch()
			f.now = f.now.Add(7 * 24 * time.Hour)
			_, err := f.st.RefundOrder(o.ID, "", "platform")
			exclusiveOK(f.t, err)
		}, 17500, 2500},
		{"refunded while it stood still", func(f *shopFixture, o Order) {
			card := f.readyCard("one", "plus")
			f.dispatch()
			f.now = f.now.Add(7 * 24 * time.Hour)
			f.renewTokens()
			f.breakCard(card.ID)
			f.now = f.now.Add(7 * 24 * time.Hour)
			_, err := f.st.RefundOrder(o.ID, "", "platform")
			exclusiveOK(f.t, err)
		}, 17500, 2500},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newShop(t)
			f.openGifts(FeatureOn)
			boss := f.quickUser("boss")
			alice, bob := f.friend(boss, "alice"), f.quickUser("bob")
			p := f.plus(10000)
			f.fund(alice, 20000, 0)
			o := f.redeem(bob, f.buyGift(alice, p).Code)
			// While it runs, the code looks like nothing to it.
			var id string
			exclusiveOK(t, f.st.db.QueryRow(`SELECT id FROM gift_codes`).Scan(&id))
			exclusiveOK(t, f.exec(`UPDATE gift_codes SET status='open',order_id=NULL WHERE id=?`, id))
			c.do(f, o)
			exclusiveOK(t, f.exec(`UPDATE gift_codes SET status='redeemed',order_id=? WHERE id=?`, o.ID, id))
			f.wallet(alice, 10000, 0)
			for range 2 {
				f.pass()
				f.wallet(alice, c.cash, 0)
				if got, err := spentTx(f.st.db, alice); err != nil || got != c.paid {
					t.Fatal(got, err)
				}
				f.giftBooks()
			}
			f.now = f.now.Add(30 * 24 * time.Hour)
			f.pass()
			f.wallet(boss, 0, c.paid/10)
			f.wallet(bob, 0, 0)
		})
	}
}

// Nobody can read a code but its buyer, wherever they look.
// An older server has delivered, and this one pays back before it has caught up.
func TestGiftPaidBackBeforeItWasBooked(t *testing.T) {
	for _, c := range []struct {
		days       int
		cash, paid int64
	}{{7, 17500, 2500}, {0, 20000, 0}} {
		t.Run(fmt.Sprint(c.days, " days"), func(t *testing.T) {
			run := func(late bool) string {
				f := newShop(t)
				f.openGifts(FeatureOn)
				boss := f.quickUser("boss")
				alice, bob := f.friend(boss, "alice"), f.quickUser("bob")
				p := f.plus(10000)
				f.fund(alice, 20000, 0)
				f.readyCard("one", "plus")
				o := f.redeem(bob, f.buyGift(alice, p).Code)
				if late { // as the older one leaves it
					exclusiveOK(t, f.exec(`UPDATE gift_codes SET delivered_at=0`))
					exclusiveOK(t, f.exec(`DELETE FROM rebates`))
					exclusiveOK(t, f.exec(`DELETE FROM invite_codes WHERE tenant_id=?`, alice))
				}
				f.now = f.now.Add(time.Duration(c.days) * 24 * time.Hour)
				_, err := f.st.RefundOrder(o.ID, "", "platform")
				exclusiveOK(t, err)
				for range 3 {
					f.pass()
					f.wallet(alice, c.cash, 0)
					f.giftBooks()
				}
				f.now = f.now.Add(30 * 24 * time.Hour)
				for range 2 {
					f.pass()
					f.wallet(boss, 0, c.paid/10)
				}
				f.wallet(bob, 0, 0)
				if got, err := spentTx(f.st.db, alice); err != nil || got != c.paid {
					t.Fatal(got, err)
				}
				var due, codes int64
				exclusiveOK(t, f.st.db.QueryRow(`SELECT COALESCE((SELECT sum(amount) FROM rebates WHERE status<>'void'),0),(SELECT count(*) FROM invite_codes WHERE tenant_id=?)`, alice).Scan(&due, &codes))
				return fmt.Sprint(due, " ", codes)
			}
			if late, once := run(true), run(false); late != once || late != fmt.Sprint(c.paid/10, " 1") {
				t.Fatal(late, once)
			}
		})
	}
}

func TestGiftCodesAreNowhereToBeRead(t *testing.T) {
	f := newShop(t)
	f.openGifts(FeatureOn)
	alice, bob := f.quickUser("alice"), f.quickUser("bob")
	p := f.plus(1000)
	f.fund(alice, 10000, 0)
	var codes []string
	for range 3 {
		codes = append(codes, f.buyGift(alice, p).Code)
	}
	list, err := f.st.Gifts(alice)
	exclusiveOK(t, err)
	f.redeem(bob, codes[0])
	exclusiveOK(t, f.st.ReturnGift(list[1].ID, alice, "tenant:"+alice))
	_, _, err = f.st.Register(RegisterInput{Username: "carol", Password: "correct horse", Gift: codes[2]})
	exclusiveOK(t, err)
	_, more := f.batch(p, 2)
	all := strings.ToUpper(strings.Join(f.rows(), "\n"))
	for _, code := range append(codes, more...) {
		plain := plainGift(code)
		for _, form := range []string{code, plain, fmt.Sprintf("%X", plain)} {
			if strings.Contains(all, form) {
				t.Fatal("a code can be read")
			}
		}
	}
	if s := fmt.Sprintf("%v %+v %#v", RegisterInput{Gift: codes[0]}, RegisterInput{Gift: codes[0]}, RegisterInput{Gift: codes[0]}); strings.Contains(s, codes[0]) {
		t.Fatal(s)
	}
}

func TestShopWithoutGiftsIsAsBefore(t *testing.T) {
	f := newShop(t)
	alice := f.quickUser("alice")
	p := f.plus(1000)
	f.readyCard("one", "plus")
	f.fund(alice, 5000, 0)
	f.buy(alice, p, "")
	f.pass()
	var n int
	exclusiveOK(t, f.st.db.QueryRow(`SELECT (SELECT count(*) FROM gift_codes)+(SELECT count(*) FROM gift_batches)+(SELECT count(*) FROM shop_settings WHERE key LIKE 'gift%')`).Scan(&n))
	if n != 0 {
		t.Fatal(n, "rows")
	}
	if v, err := f.st.Shop(alice); err != nil || v.Gifts || v.GiftCodes || v.Redeem {
		t.Fatal(v, err)
	}
	for what, ask := range map[string]func() (bool, error){"known": f.st.GiftsKnown, "to redeem": f.st.GiftsToRedeem, "open": func() (bool, error) { return f.st.CodesOpen(alice) }} {
		if yes, err := ask(); err != nil || yes {
			t.Fatal(what, yes, err)
		}
	}
}
