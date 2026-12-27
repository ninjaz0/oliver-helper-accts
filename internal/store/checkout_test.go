package store

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func (f *shopFixture) checkout(b Buyer, c Checkout) (CheckoutResult, error) {
	if c.Idem == "" {
		c.Idem = newIdem()
	}
	return f.st.Checkout(payer(b, c), "zpay", c)
}

// payer is who can make a request: only the website pays for a product directly and
// knows about teams.
func payer(b Buyer, c Checkout) Buyer {
	if c.Buy != nil && (c.Amount > 0 || c.Buy.Team != nil) {
		return Buyer{Tenant: b.Tenant}
	}
	return b
}

// request is a checkout whose earlier payments nobody has paid, as the provider says.
func (f *shopFixture) request(b Buyer, c Checkout) (v CheckoutResult, err error) {
	var open *OpenPaymentError
	for range 4 {
		if v, err = f.checkout(b, c); !errors.As(err, &open) {
			break
		}
		c.ask(open)
	}
	return v, err
}

// ask notes that the provider was asked about a payment, as the server does.
func (c *Checkout) ask(open *OpenPaymentError) {
	if c.Checked != nil {
		c.Asked = append(c.Asked, c.Checked.No)
	}
	c.Checked = open
}

func (f *shopFixture) mustCheckout(b Buyer, c Checkout) CheckoutResult {
	f.t.Helper()
	v, err := f.request(b, c)
	exclusiveOK(f.t, err)
	return v
}

// seeing is a purchase by somebody who has just read the shop.
func (f *shopFixture) seeing(b Buyer, c Checkout) Checkout {
	f.t.Helper()
	v, err := f.st.Shop(b.Tenant)
	exclusiveOK(f.t, err)
	buy := *c.Buy
	for _, p := range v.Products {
		if p.ID == buy.ProductID {
			buy.Seen = &SeenShop{After: v.LastOrder, Version: p.Version}
		}
	}
	c.Buy = &buy
	return c
}

func (f *shopFixture) version(user string) (n int64) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT key_version FROM tenants WHERE id=?`, user).Scan(&n))
	return n
}

func (f *shopFixture) setStatus(user, status string) {
	f.t.Helper()
	var name string
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT name FROM tenants WHERE id=?`, user).Scan(&name))
	exclusiveOK(f.t, f.st.UpdateTenant(user, TenantInput{Name: name, Status: status, MaxDevices: 5, MaxSharedGrants: 5, MaxLeases: 1}, "platform"))
}

func newClientShop(t *testing.T) (*shopFixture, Buyer, Product) {
	f := newShop(t)
	exclusiveOK(t, f.st.setClientShop(ClientShopOn))
	return f, f.buyer(f.quickUser("alice")), f.plus(10000)
}

// quickUser has the password that every one has. Making a hash is slow on purpose.
func (f *shopFixture) quickUser(name string) string {
	f.t.Helper()
	hash, err := quickHash()
	exclusiveOK(f.t, err)
	id := NewID("ten")
	_, err = f.st.db.Exec(`INSERT INTO tenants(id,name,username,password_hash,created_at) VALUES(?,?,?,?,?)`, id, name, name, hash, f.unix(0))
	exclusiveOK(f.t, err)
	return id
}

const quickPassword = "correct horse everybody"

var quickHash = sync.OnceValues(func() (string, error) { return HashPassword(quickPassword) })

func TestCheckoutChecksTheBuyer(t *testing.T) {
	f, b, p := newClientShop(t)
	f.fund(b.Tenant, 50000, 0)
	buy, top := Checkout{}.with(p, ""), Checkout{Amount: 5000}
	refused := func(b Buyer, code string, list ...Checkout) {
		t.Helper()
		for _, c := range list {
			_, err := f.checkout(b, c)
			wantCode(t, err, code)
			if !errors.Is(err, ErrForbidden) {
				t.Fatal(err)
			}
		}
	}
	// Whoever only has the login of the computer can top up, no more.
	old := b
	old.ConfirmedUntil, old.KeyVersion = 0, 0
	refused(old, "confirm_required", buy)
	f.mustCheckout(old, top)
	late := b
	late.ConfirmedUntil = f.unix(0)
	refused(late, "confirm_required", buy)
	changed := b
	changed.KeyVersion++
	refused(changed, "confirm_required", buy)
	other := b
	other.TokenHash = "of an earlier login"
	refused(other, "device_ended", buy, top)
	stranger := b
	stranger.Tenant = f.quickUser("bob")
	refused(stranger, "device_ended", buy, top)

	for _, x := range []struct{ off, on, code string }{
		{`UPDATE tenants SET temp_password_until=1 WHERE id=?`, `UPDATE tenants SET temp_password_until=0 WHERE id=?`, "password_change_required"},
		{`UPDATE tenants SET is_admin=1 WHERE id=?`, `UPDATE tenants SET is_admin=0 WHERE id=?`, "admin_cannot_buy"},
		{`UPDATE tenants SET status='suspended' WHERE id=?`, `UPDATE tenants SET status='active' WHERE id=?`, "account_suspended"},
	} {
		_, err := f.st.db.Exec(x.off, b.Tenant)
		exclusiveOK(t, err)
		refused(b, x.code, buy, top)
		_, err = f.st.db.Exec(x.on, b.Tenant)
		exclusiveOK(t, err)
	}
	exclusiveOK(t, f.st.setClientShop(ClientShopOff))
	refused(b, "client_shop_off", buy, top)
	exclusiveOK(t, f.st.setClientShop(ClientShopInsiders))
	refused(b, "client_shop_off", buy, top)
	_, err := f.st.db.Exec(`UPDATE tenants SET insider=1 WHERE id=?`, b.Tenant)
	exclusiveOK(t, err)
	done := Checkout{Idem: newIdem()}.with(p, "")
	first := f.mustCheckout(b, done)

	// The same request again only repeats the answer, even without a valid
	// confirmation. A suspended user still learns what came of it.
	if again := f.mustCheckout(old, done); again.Order.ID != first.Order.ID {
		t.Fatal("bought again")
	}
	f.setStatus(b.Tenant, "suspended")
	if v, err := f.st.CloseRequest(b, done.Idem); err != nil || v.Order == nil || v.Order.ID != first.Order.ID {
		t.Fatal(v, err)
	}
	lost := newIdem()
	if v, err := f.st.CloseRequest(b, lost); err != nil || !v.Ended {
		t.Fatal(v, err)
	}
	// Back again, but the password has to be entered again too.
	f.setStatus(b.Tenant, "active")
	refused(b, "confirm_required", buy)
	b.KeyVersion = f.version(b.Tenant)
	buy.Idem = lost
	_, err = f.checkout(b, buy)
	wantCode(t, err, "request_ended")
	_, err = f.st.RevokeDevice(b.Device, "", "", "platform")
	exclusiveOK(t, err)
	refused(b, "device_ended", buy, top, done)
	if _, err = f.st.CloseRequest(b, done.Idem); DenialCode(err) != "device_ended" {
		t.Fatal(err)
	}
	// The user signs in again, with a new device, and learns the answer there.
	if v, err := f.st.CloseRequest(f.buyer(b.Tenant), done.Idem); err != nil || v.Order == nil || v.Order.ID != first.Order.ID {
		t.Fatal(v, err)
	}
	f.orders(b.Tenant, 1)
	f.wallet(b.Tenant, 40000, 0)
}

func TestCheckoutRefusesOddRequests(t *testing.T) {
	f, b, p := newClientShop(t)
	f.fund(b.Tenant, 2000, 0)
	for _, c := range []Checkout{
		{Idem: "topup:861", Amount: 5000}, {Idem: "try:1", Amount: 5000}, {Idem: "ABCDEF" + newIdem()[6:], Amount: 5000},
		{Idem: newIdem(), Amount: -1}, Checkout{Idem: newIdem(), Amount: 8000}.with(p, ""), {Idem: newIdem()}, {Idem: newIdem(), Amount: 50}, {Idem: newIdem(), Buy: &OrderRequest{Price: p.Price}},
	} {
		if _, err := f.st.Checkout(b, "zpay", c); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	for _, id := range []string{"", " ", "a b", "a:1", "订单", strings.Repeat("a", 65)} {
		if _, err := f.st.Checkout(Buyer{Tenant: b.Tenant}, "zpay", Checkout{Idem: id, Amount: 5000}); !errors.Is(err, ErrInvalid) {
			t.Fatal("took", id, err)
		}
	}
	for _, c := range []Checkout{{Amount: 5000, Way: "x"}, Checkout{Amount: p.Price, Way: WayCode}.with(p, ""), {Amount: 0, Way: WayCode}} {
		if _, err := f.checkout(b, c); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	if _, err := f.checkout(Buyer{Tenant: b.Tenant}, Checkout{Amount: 5000, Way: WayCode}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	first := Checkout{Idem: newIdem(), Amount: 8000}.with(p, "")
	a := f.mustCheckout(b, first)
	for _, change := range []func(*Checkout){
		func(c *Checkout) { c.Amount = 8001 }, func(c *Checkout) { c.Buy = nil }, func(c *Checkout) { *c = c.with(p, "ord_1") },
	} {
		c := first
		change(&c)
		_, err := f.checkout(b, c)
		wantCode(t, err, "order_reused")
	}
	// If another one is refused, the first stays as it was.
	_, err := f.request(b, Checkout{Amount: 7999}.with(p, ""))
	wantCode(t, err, "amount_changed")
	if got, err := f.st.Topup(a.Topup.No, b.Tenant); err != nil || got.Status != TopupPending || got.Purchase.Status != PurchaseWaiting {
		t.Fatalf("%+v %v", got, err)
	}
	f.wallet(b.Tenant, 2000, 0)
	f.orders(b.Tenant, 0)
}

// The website and a client look at the same payments. A product has one that is
// open, and the provider is asked before another takes its place.
func TestCheckoutAcrossWebsiteAndClient(t *testing.T) {
	f, b, p := newClientShop(t)
	web := Buyer{Tenant: b.Tenant}
	a := f.mustCheckout(web, Checkout{Amount: 10000}.with(p, ""))
	if v := f.mustCheckout(b, Checkout{Amount: 10000}.with(p, "")); v.Topup.No != a.Topup.No {
		t.Fatal("two payments for one thing")
	}
	f.fund(b.Tenant, 1000, 0)
	c := Checkout{Amount: 9000, Idem: newIdem()}.with(p, "")
	var open *OpenPaymentError
	if _, err := f.checkout(b, c); !errors.As(err, &open) || open.No != a.Topup.No {
		t.Fatal(err)
	}
	c.Checked = open
	next := f.mustCheckout(b, c)
	if next.Topup.No == a.Topup.No || next.Topup.Amount != 9000 {
		t.Fatalf("%+v", next.Topup)
	}
	// The question was about the first one, not about what came after it.
	f.fund(b.Tenant, 1000, 0)
	stale := Checkout{Amount: 8000, Checked: open}.with(p, "")
	if _, err := f.checkout(web, stale); !errors.As(err, &open) || open.No != next.Topup.No {
		t.Fatal(err)
	}
	last := f.mustCheckout(web, stale)
	for _, no := range []string{a.Topup.No, next.Topup.No} {
		got, err := f.st.Topup(no, "")
		exclusiveOK(t, err)
		if got.Status != TopupExpired || got.Purchase.Status != PurchaseFailed || got.Purchase.Reason != "已换成新的付款单" {
			t.Fatalf("%+v %+v", got, got.Purchase)
		}
	}
	// Whoever asks what became of an earlier request hears about that one.
	if v, err := f.st.CloseRequest(b, c.Idem); err != nil || v.Topup.No != next.Topup.No || v.Topup.Status != TopupExpired {
		t.Fatal(v, err)
	}
	// Those that ended do not use up the three open payments.
	f.mustCheckout(b, Checkout{Amount: 100})
	f.mustCheckout(b, Checkout{Amount: 200})
	_, err := f.checkout(b, Checkout{Amount: 300})
	wantCode(t, err, "too_many_topups")
	f.arrive(*last.Topup)
	f.orders(b.Tenant, 1)
	f.wallet(b.Tenant, 0, 0)
}

// Whoever closes the window of an unpaid top-up on the computer and asks for the
// same again gets that one. The website lists them, there each click makes one.
func TestClientGoesOnWithTopup(t *testing.T) {
	f, b, p := newClientShop(t)
	first := f.mustCheckout(b, Checkout{Amount: 10000}).Topup.No
	f.mustCheckout(b, Checkout{Amount: 10000}.with(p, "")) // of the website, it buys something
	for range 5 {
		if v := f.mustCheckout(b, Checkout{Amount: 10000}); v.Topup.No != first {
			t.Fatal("another payment for the same")
		}
	}
	// Too little time is left to pay it.
	f.now = f.now.Add((topupTTL - topupReuse) * time.Second)
	late := f.mustCheckout(b, Checkout{Amount: 10000}).Topup
	if late.No == first {
		t.Fatal("about to run out")
	}
	f.arrive(*late)
	if v := f.mustCheckout(b, Checkout{Amount: 10000}); v.Topup.No == late.No {
		t.Fatal("paid already")
	}
	f.now = f.now.Add(topupTTL * time.Second)
	f.mustCheckout(b, Checkout{Amount: 4000})
	if v := f.mustCheckout(b, Checkout{Amount: 3000}); v.Topup.Amount != 3000 {
		t.Fatal("another amount")
	}
	f.wallet(b.Tenant, 10000, 0)
}

// topupBy is an unpaid payment whose time is over.
func topupBy(t *testing.T, f *shopFixture, b Buyer, amount int64) string {
	t.Helper()
	tx, err := f.st.db.Begin()
	exclusiveOK(t, err)
	set, err := shopSettings(tx)
	exclusiveOK(t, err)
	v, err := f.st.createTopupTx(tx, set, b.Tenant, "zpay", amount, "", nil, TopupExpired, "")
	exclusiveOK(t, err)
	exclusiveOK(t, tx.Commit())
	return v.No
}

// A payment is scanned or paid on a page. Neither takes the place of the other
// before the provider has been asked.
func TestCodesAndPages(t *testing.T) {
	f, b, _ := newClientShop(t)
	ask := func(c Checkout) (CheckoutResult, error) {
		if c.Idem == "" {
			c.Idem = newIdem()
		}
		return f.st.Checkout(b, "zpay", c)
	}
	var open *OpenPaymentError
	want := func(c Checkout, no string) Checkout {
		t.Helper()
		if _, err := ask(c); !errors.As(err, &open) || open.No != no {
			t.Fatalf("%v, want a question about %s", err, no)
		}
		c.Checked = open
		return c
	}
	status := func(no, want string) {
		t.Helper()
		if got, err := f.st.Topup(no, ""); err != nil || got.Status != want {
			t.Fatal(got, err, "want", want)
		}
	}
	page := ""
	code := Checkout{Amount: 5000, Way: WayCode}
	if v, err := ask(code); err != nil || v.Reserved || v.Topup.ByCode || v.Topup.Status != TopupPending {
		t.Fatalf("switched off: %+v %v", v.Topup, err)
	} else {
		page = v.Topup.No
		exclusiveOK(t, f.st.setClientCodes(1))
		code.Idem = newIdem()
		c := want(code, page)
		v, err = ask(c)
		if err != nil || !v.Reserved || v.Topup.No == page || v.Topup.Status != TopupExpired {
			t.Fatalf("%+v %v", v.Topup, err)
		}
		// Nothing is open, and nobody can ask for the reserved number.
		if w, err := f.st.CloseRequest(b, code.Idem); err != nil || !w.Ended {
			t.Fatal(w, err)
		}
		c.Made = v.Topup.No
		_, err = ask(c)
		wantCode(t, err, "request_ended")
		status(v.Topup.No, TopupExpired)
		status(page, TopupPending) // there is nothing in its place yet
	}
	code.Idem = newIdem()
	c := want(code, page)
	v, err := ask(c)
	if err != nil || !v.Reserved || v.Instead != page {
		t.Fatal(v, err)
	}
	c.Made, c.Instead = v.Topup.No, v.Instead
	no := c.Made
	if v, err = ask(c); err != nil || v.Reserved || v.Topup.No != no || !v.Topup.ByCode || v.Topup.Status != TopupPending {
		t.Fatalf("%+v %v", v.Topup, err)
	}
	status(page, TopupExpired)
	if v, err = ask(code); err != nil || v.Topup.No != no {
		t.Fatal("the same request", v, err)
	}
	other := code
	other.Way = ""
	_, err = ask(other)
	wantCode(t, err, "order_reused")
	// As long as its code can be shown it is the one, and no other amount.
	fresh := Checkout{Amount: 5000, Way: WayCode, Fresh: func(x string) bool { return x == no }}
	if v, err = ask(fresh); err != nil || v.Topup.No != no {
		t.Fatal(v, err)
	}
	// Another one has run out in front of the user: first of all, was that paid?
	old := topupBy(t, f, b, 5000)
	fresh.Instead = old
	if v, err = ask(want(fresh, old)); err != nil || v.Topup.No != no {
		t.Fatal(v, err)
	}
	fresh.Instead = ""
	fresh.Amount = 6000
	if v, err = ask(fresh); err != nil || !v.Reserved {
		t.Fatal(v, err)
	}
	// An older client wants a page.
	c = want(Checkout{Amount: 5000}, no)
	if v, err = ask(c); err != nil || v.Topup.No == no || v.Topup.ByCode {
		t.Fatalf("%+v %v", v.Topup, err)
	}
	if got, err := f.st.Topup(no, ""); err != nil || got.Status != TopupExpired {
		t.Fatal(got, err)
	}
	// The one that has run out was paid in the last second.
	f.arrive(Topup{No: no, Amount: 5000})
	if v, err = ask(Checkout{Amount: 5000, Way: WayCode, Instead: no}); err != nil || v.Topup.No != no || v.Topup.Status != TopupPaid {
		t.Fatal(v, err)
	}
	// Somebody else's number, or one for another amount, says nothing.
	d := f.buyer(f.quickUser("bob"))
	if v, err = f.st.Checkout(d, "zpay", Checkout{Idem: newIdem(), Amount: 5000, Way: WayCode, Instead: no}); err != nil || !v.Reserved {
		t.Fatal(v, err)
	}
	if v, err = ask(Checkout{Amount: 7000, Way: WayCode, Instead: no}); err != nil || !v.Reserved {
		t.Fatal(v, err)
	}
	f.wallet(b.Tenant, 5000, 0)
}

// Both are paid, whenever the old one arrives: one order, the rest in the balance.
func TestReplacedPaymentsBuyOnce(t *testing.T) {
	for _, renews := range []bool{false, true} {
		for _, wait := range []time.Duration{0, 29 * time.Minute, 35 * time.Minute, 45 * time.Minute, 26 * time.Hour} {
			for _, oldFirst := range []bool{true, false} {
				f, b, p := newClientShop(t)
				f.readyCard("one", "plus")
				parent, had := "", 0
				if renews {
					f.fund(b.Tenant, 10000, 0)
					o := f.mustCheckout(b, Checkout{}.with(p, "")).Order
					p, parent, had = f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 10000}), o.ID, 1
				}
				a := f.mustCheckout(b, Checkout{Amount: 10000}.with(p, parent))
				f.now = f.now.Add(5 * time.Minute)
				f.fund(b.Tenant, 100, 0)
				c := f.mustCheckout(b, Checkout{Amount: 9900}.with(p, parent))
				pay := func(top *Topup) { f.arrive(*top) }
				if !oldFirst {
					pay(c.Topup)
				}
				f.now = f.now.Add(wait)
				f.renewTokens()
				pay(a.Topup)
				if oldFirst {
					pay(c.Topup)
				}
				exclusiveOK(t, f.st.SettlePurchases())
				late := oldFirst && !renews && wait > (topupTTL+purchaseGrace)*time.Second
				if late {
					f.orders(b.Tenant, 0)
					f.wallet(b.Tenant, 20000, 0)
					continue
				}
				f.orders(b.Tenant, had+1)
				f.wallet(b.Tenant, 10000, 0)
				f.checkRenewalOrders()
			}
		}
	}
}

func TestSuspendedUserIsNotChargedLater(t *testing.T) {
	f, b, p := newClientShop(t)
	f.readyCard("one", "plus")
	c := f.mustCheckout(b, Checkout{Amount: 10000}.with(p, ""))
	set, err := f.st.ShopSettings()
	exclusiveOK(t, err)
	set.Paused = true
	exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
	f.setStatus(b.Tenant, "suspended")
	f.arrive(*c.Topup)
	set.Paused = false
	exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
	f.setStatus(b.Tenant, "active")
	exclusiveOK(t, f.st.SettlePurchases())
	f.orders(b.Tenant, 0)
	f.wallet(b.Tenant, 10000, 0)
	if v := f.purchase(*c.Topup); v.Status != PurchaseFailed || v.Reason != "账号已停用" {
		t.Fatalf("%+v", v)
	}
}

// Somebody opens a payment, buys from the balance after all, and then pays anyway.
func TestBalancePurchaseEndsOpenPayment(t *testing.T) {
	f, b, p := newClientShop(t)
	c := f.mustCheckout(b, Checkout{Amount: 10000}.with(p, ""))
	other := f.mustCheckout(b, Checkout{Amount: 500}.with(f.product(Product{Effect: EffectManual, Price: 500}), ""))
	f.fund(b.Tenant, 30000, 0)
	f.mustCheckout(b, Checkout{}.with(p, ""))
	f.arrive(*c.Topup)
	exclusiveOK(t, f.st.SettlePurchases())
	f.orders(b.Tenant, 1)
	f.wallet(b.Tenant, 30000, 0)
	if v := f.purchase(*c.Topup); v.Status != PurchaseFailed || v.Reason != "已用余额购买" {
		t.Fatalf("%+v", v)
	}
	f.arrive(*other.Topup) // was for something else
	f.orders(b.Tenant, 2)
}

// The money of a payment is not spent twice while its order is still to come.
func TestCheckoutWaitsForPaidPurchase(t *testing.T) {
	f, b, p := newClientShop(t)
	f.fund(b.Tenant, 20000, 0)
	q := f.product(Product{Effect: EffectManual, Price: 30000})
	c := f.mustCheckout(b, Checkout{Amount: 10000}.with(q, ""))
	_, err := f.st.creditTopup(Payment{No: c.Topup.No, Provider: "zpay", ProviderNo: "Z1", Amount: 10000}, false)
	exclusiveOK(t, err)
	_, err = f.checkout(b, Checkout{}.with(q, ""))
	wantCode(t, err, "purchase_waiting")
	_, err = f.checkout(b, Checkout{Amount: 100}.with(q, ""))
	wantCode(t, err, "purchase_waiting")
	f.mustCheckout(b, Checkout{}.with(p, "")) // anything else goes on
	exclusiveOK(t, f.st.SettlePurchases())
	f.orders(b.Tenant, 1)
	if v := f.purchase(*c.Topup); v.Status != PurchaseFailed {
		t.Fatalf("%+v", v)
	}
	f.wallet(b.Tenant, 20000, 0)
}

func TestCheckoutRaces(t *testing.T) {
	repeatShopRace(t, func(t *testing.T) {
		f, b, p := newClientShop(t)
		f.readyCard("one", "plus")
		f.fund(b.Tenant, 10000, 0)
		same := Checkout{Idem: newIdem()}.with(p, "")
		var mu sync.Mutex
		seen := map[string]bool{}
		var calls []func() error
		for range 20 {
			calls = append(calls, func() error {
				v, err := f.st.Checkout(b, "zpay", same)
				if err == nil {
					mu.Lock()
					seen[v.Order.ID] = true
					mu.Unlock()
				}
				return err
			})
		}
		exclusiveOK(t, errors.Join(raceShop(calls...)...))
		if len(seen) != 1 {
			t.Fatal(seen)
		}
		f.orders(b.Tenant, 1)
		f.wallet(b.Tenant, 0, 0)

		// A request on its way against the question what became of it.
		f.fund(b.Tenant, 10000, 0)
		c := Checkout{Idem: newIdem()}.with(p, "")
		var asked CheckoutResult
		errs := raceShop(func() error { _, err := f.st.Checkout(b, "zpay", c); return err }, func() (err error) { asked, err = f.st.CloseRequest(b, c.Idem); return err })
		exclusiveOK(t, errs[1])
		if asked.Ended {
			wantCode(t, errs[0], "request_ended")
			f.orders(b.Tenant, 1)
			f.wallet(b.Tenant, 10000, 0)
		} else {
			exclusiveOK(t, errs[0])
			f.orders(b.Tenant, 2)
			f.wallet(b.Tenant, 0, 0)
		}
	})
	// Two ask for another payment while the money of the first arrives.
	repeatShopRace(t, func(t *testing.T) {
		f, b, p := newClientShop(t)
		a := f.mustCheckout(b, f.seeing(b, Checkout{Amount: 10000}.with(p, "")))
		f.fund(b.Tenant, 100, 0)
		c := f.seeing(b, Checkout{Amount: 9900}.with(p, ""))
		var got [2]CheckoutResult
		again := func(i int, b Buyer) func() error {
			return func() (err error) { got[i], err = f.request(b, c); return err }
		}
		errs := raceShop(again(0, b), again(1, Buyer{Tenant: b.Tenant}), func() error {
			_, err := f.st.CreditTopup(Payment{No: a.Topup.No, Provider: "zpay", ProviderNo: "Z1", Amount: 10000})
			return err
		})
		exclusiveOK(t, errs[2])
		paid := int64(10100)
		last := ""
		for i, v := range got {
			if errs[i] != nil {
				if !errors.Is(errs[i], ErrConflict) {
					t.Fatal(errs[i])
				}
			} else if last == "" {
				last = v.Topup.No
				f.arrive(*v.Topup)
				paid += v.Topup.Amount
			} else if v.Topup.No != last {
				t.Fatal("two successors")
			}
		}
		f.orders(b.Tenant, 1)
		f.wallet(b.Tenant, paid-10000, 0)
	})
	// The owner locks somebody out who is buying right now.
	for _, how := range []string{"revoke", "suspend", "suspend and back", "password", "logout"} {
		repeatShopRace(t, func(t *testing.T) {
			f, b, p := newClientShop(t)
			f.fund(b.Tenant, 10000, 0)
			stop := map[string]func() error{
				"revoke":  func() error { _, err := f.st.RevokeDevice(b.Device, "", "", "platform"); return err },
				"suspend": func() error { f.setStatus(b.Tenant, "suspended"); return nil },
				"suspend and back": func() error {
					f.setStatus(b.Tenant, "suspended")
					f.setStatus(b.Tenant, "active")
					return nil
				},
				"password": func() error { return f.st.ChangePassword(b.Tenant, "", quickPassword, "another horse 2") },
				"logout":   func() error { return f.st.LogoutDevice(b.Device) },
			}[how]
			var stopped bool
			var after error
			errs := raceShop(func() error { _, err := f.checkout(b, Checkout{}.with(p, "")); return err }, func() error {
				err := stop()
				stopped = true
				_, after = f.checkout(b, Checkout{}.with(p, ""))
				return err
			})
			exclusiveOK(t, errs[1])
			if !stopped || after == nil || !errors.Is(after, ErrForbidden) {
				t.Fatal("bought after it was over", after)
			}
			if errs[0] == nil {
				f.orders(b.Tenant, 1)
				f.wallet(b.Tenant, 0, 0)
			} else {
				if !errors.Is(errs[0], ErrForbidden) {
					t.Fatal(errs[0])
				}
				f.orders(b.Tenant, 0)
				f.wallet(b.Tenant, 10000, 0)
			}
		})
	}
	// From the website and from a client: the last card, and one renewal.
	repeatShopRace(t, func(t *testing.T) {
		f, b, p := newClientShop(t)
		f.readyCard("one", "plus")
		c := f.buyer(f.quickUser("bob"))
		f.fund(b.Tenant, 20000, 0)
		f.fund(c.Tenant, 10000, 0)
		exclusiveOK(t, errors.Join(raceShop(
			func() error { _, err := f.checkout(b, Checkout{}.with(p, "")); return err },
			func() error {
				_, err := f.st.PlaceOrder(c.Tenant, OrderRequest{ProductID: p.ID, Price: p.Price, Idem: "web"})
				return err
			})...))
		x, y := f.orders(b.Tenant, 1)[0], f.orders(c.Tenant, 1)[0]
		if (x.Status == OrderActive) == (y.Status == OrderActive) || x.Status != OrderQueued && y.Status != OrderQueued {
			t.Fatal(x.Status, y.Status)
		}
		f.wallet(b.Tenant, 10000, 0)
		f.wallet(c.Tenant, 0, 0)
		if x.Status != OrderActive {
			return
		}
		r := f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 5000})
		errs := raceShop(
			func() error { _, err := f.checkout(b, Checkout{}.with(r, x.ID)); return err },
			func() error {
				_, err := f.st.PlaceOrder(b.Tenant, OrderRequest{ProductID: r.ID, Price: r.Price, ParentID: x.ID, Idem: "web"})
				return err
			})
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatal(errs)
		}
		wantCode(t, errors.Join(errs...), "renewal_exists")
		f.wallet(b.Tenant, 5000, 0)
		f.checkRenewalOrders()
	})
}

func TestClientShopTables(t *testing.T) {
	f, b, p := newClientShop(t)
	f.fund(b.Tenant, 10000, 0)
	f.mustCheckout(b, Checkout{}.with(p, ""))
	path := f.path()
	// As 0.7.0 and 0.7.1 left it.
	_, err := f.st.db.Exec("DROP TABLE client_requests")
	exclusiveOK(t, err)
	key := f.st.vault
	exclusiveOK(t, f.st.Close())
	st, err := Open(path, key)
	exclusiveOK(t, err)
	defer st.Close()
	st.SetClock(func() time.Time { return f.now })
	f.st = st
	f.orders(b.Tenant, 1)
	f.wallet(b.Tenant, 0, 0)
	// The order above came before this new purchase, even in the same second.
	next := f.mustCheckout(b, Checkout{Amount: 10000}.with(p, ""))
	f.arrive(*next.Topup)
	f.orders(b.Tenant, 2)
	f.wallet(b.Tenant, 0, 0)
	var version int
	exclusiveOK(t, st.db.QueryRow(`PRAGMA user_version`).Scan(&version))
	if version != 700 {
		t.Fatal("0.7.1 could not open this", version)
	}
}

func (f *shopFixture) path() (file string) {
	f.t.Helper()
	var seq int
	var name string
	exclusiveOK(f.t, f.st.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file))
	return file
}

func TestWebsiteBalanceEndsOpenPayment(t *testing.T) {
	f, b, p := newClientShop(t)
	old := f.mustCheckout(b, Checkout{Amount: p.Price}.with(p, ""))
	f.fund(b.Tenant, p.Price, 0)
	in := OrderRequest{ProductID: p.ID, Price: p.Price, Idem: "web"}
	o, err := f.st.PlaceOrder(b.Tenant, in)
	exclusiveOK(t, err)
	next := f.mustCheckout(b, Checkout{Amount: p.Price}.with(p, ""))
	// A request made by an older server has no entry in client_requests.
	_, err = f.st.db.Exec(`DELETE FROM client_requests WHERE idem='web'`)
	exclusiveOK(t, err)
	again, err := f.st.PlaceOrder(b.Tenant, in)
	exclusiveOK(t, err)
	if again.ID != o.ID || next.Topup.No == old.Topup.No || f.purchase(*next.Topup).Status != PurchaseWaiting {
		t.Fatal("the website left the old purchase open or ended a later one")
	}
	f.arrive(*old.Topup)
	f.orders(b.Tenant, 1)
	f.wallet(b.Tenant, p.Price, 0)
}

func TestWebsiteBalanceWaitsForPaidPurchase(t *testing.T) {
	f, b, p := newClientShop(t)
	old := f.mustCheckout(b, Checkout{Amount: p.Price}.with(p, ""))
	_, err := f.st.creditTopup(Payment{No: old.Topup.No, Provider: "zpay", ProviderNo: "Z1", Amount: p.Price}, false)
	exclusiveOK(t, err)
	_, err = f.st.PlaceOrder(b.Tenant, OrderRequest{ProductID: p.ID, Price: p.Price, Idem: "web"})
	wantCode(t, err, "purchase_waiting")
	exclusiveOK(t, f.st.SettlePurchases())
	f.orders(b.Tenant, 1)
	f.wallet(b.Tenant, 0, 0)
}

func TestCheckoutRenewalFollowsParentAcrossProducts(t *testing.T) {
	f := newShop(t)
	u, _, parent, old := f.payRenewal()
	b := Buyer{Tenant: u}
	other := f.renewal(1200)
	c := Checkout{Amount: other.Price}.with(other, parent.ID)
	var open *OpenPaymentError
	if _, err := f.checkout(b, c); !errors.As(err, &open) || open.No != old.No {
		t.Fatalf("another payment for the same renewal: %v", err)
	}
	next := f.mustCheckout(b, c)
	f.arrive(old)
	f.arrive(*next.Topup)
	if f.purchase(old).Status != PurchaseFailed || f.purchase(*next.Topup).Status != PurchasePlaced {
		t.Fatal("the wrong renewal was purchased")
	}
	f.orders(u, 2)
	f.wallet(u, old.Amount, 0)
}

func TestBalanceEndsOtherRenewalsOfSameOrder(t *testing.T) {
	f := newShop(t)
	u, _, parent, old := f.payRenewal()
	f.fund(u, 1200, 0)
	f.buy(u, f.renewal(1200), parent.ID)
	if f.purchase(old).Status != PurchaseFailed {
		t.Fatal("the other renewal is still open")
	}
}

func TestSuspendedPurchaseSurvivesCreditRetry(t *testing.T) {
	f, b, p := newClientShop(t)
	top := f.mustCheckout(b, Checkout{Amount: p.Price}.with(p, "")).Topup
	f.setStatus(b.Tenant, "suspended")
	// If recording the refusal fails, credit alone must not leave a purchase
	// that can be charged after the user returns.
	_, err := f.st.db.Exec(`CREATE TRIGGER fail_refusal BEFORE UPDATE OF status ON topup_purchases
 WHEN NEW.status='failed' BEGIN SELECT RAISE(ABORT,'cannot record refusal'); END`)
	exclusiveOK(t, err)
	payment := Payment{No: top.No, Provider: "zpay", ProviderNo: "Z1", Amount: p.Price}
	ok, err := f.st.CreditTopup(payment)
	if ok || err == nil {
		t.Fatal("accepted the payment without recording the refusal")
	}
	f.wallet(b.Tenant, 0, 0)
	_, err = f.st.db.Exec("DROP TRIGGER fail_refusal")
	exclusiveOK(t, err)
	ok, err = f.st.creditTopup(payment, false)
	exclusiveOK(t, err)
	if !ok || f.purchase(*top).Status != PurchaseFailed {
		t.Fatal("credit alone left the purchase open")
	}
	f.setStatus(b.Tenant, "active")
	exclusiveOK(t, f.st.SettlePurchases())
	f.orders(b.Tenant, 0)
	f.wallet(b.Tenant, p.Price, 0)
}

func TestAnotherPaymentDoesNotReopenBalancePurchase(t *testing.T) {
	f, b, p := newClientShop(t)
	a := f.mustCheckout(b, Checkout{Amount: p.Price}.with(p, ""))
	f.fund(b.Tenant, 100, 0)
	c := Checkout{Amount: p.Price - 100}.with(p, "")
	var open *OpenPaymentError
	if _, err := f.checkout(b, c); !errors.As(err, &open) {
		t.Fatal(err)
	}
	// While the provider is asked, somebody pays from the balance. This holds for
	// older websites too, which do not say what they have seen.
	f.fund(b.Tenant, p.Price, 0)
	f.buy(b.Tenant, p, "")
	c.Checked = open
	_, err := f.checkout(b, c)
	wantCode(t, err, "already_bought")
	f.arrive(*a.Topup)
	f.orders(b.Tenant, 1)
	f.wallet(b.Tenant, p.Price+100, 0)
}

func TestOlderServerLeftTwoOpenPayments(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		f, b, p := newClientShop(t)
		c := Checkout{Amount: p.Price}.with(p, "")
		a := f.mustCheckout(b, c)
		// The previous server opened another page when less than five
		// minutes remained, without retiring the first one.
		f.now = f.now.Add(26 * time.Minute)
		b.ConfirmedUntil = f.unix(10 * time.Minute)
		tx, err := f.st.db.Begin()
		exclusiveOK(t, err)
		set, err := shopSettings(tx)
		exclusiveOK(t, err)
		later, err := f.st.createTopupTx(tx, set, b.Tenant, "zpay", p.Price, newIdem(), &TopupPurchase{
			ProductID: p.ID, Price: p.Price, Name: p.Name, terms: purchaseTerms{effect: p.Effect, plan: p.Plan, days: p.Days},
		}, TopupPending, "")
		exclusiveOK(t, err)
		exclusiveOK(t, tx.Commit())
		if reuse {
			if got := f.mustCheckout(b, c); got.Topup.No != later.No {
				t.Fatal("did not reuse the newer page")
			}
			if f.purchase(*a.Topup).Status != PurchaseFailed {
				t.Fatal("the other page still buys")
			}
		}
		f.arrive(later)
		f.arrive(*a.Topup)
		f.orders(b.Tenant, 1)
		f.wallet(b.Tenant, p.Price, 0)
	}
}

func (f *shopFixture) earlierWebsiteOrder(b Buyer, p Product, delay time.Duration) Topup {
	t := f.t
	t.Helper()
	c := Checkout{Amount: p.Price}.with(p, "")
	old := f.mustCheckout(b, c)
	// The previous website could take a balance order without retiring
	// the open payment. It did not note requests either.
	_, err := f.st.db.Exec("DELETE FROM client_requests WHERE topup_no=?", old.Topup.No)
	exclusiveOK(t, err)
	f.now = f.now.Add(delay)
	f.fund(b.Tenant, p.Price, 0)
	tx, err := f.st.db.Begin()
	exclusiveOK(t, err)
	defer tx.Rollback()
	_, delivered, err := f.st.placeOrderTx(tx, b.Tenant, OrderRequest{ProductID: p.ID, Price: p.Price, Idem: newIdem()})
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.commitOrder(tx, b.Tenant, delivered))
	return *old.Topup
}

func TestCheckoutAfterEarlierWebsiteOrder(t *testing.T) {
	f, b, p := newClientShop(t)
	old := f.earlierWebsiteOrder(b, p, time.Minute)
	c := Checkout{Amount: p.Price}.with(p, "")
	f.now = f.now.Add(time.Minute)

	next := f.mustCheckout(b, c)
	if next.Topup.No == old.No {
		t.Fatal("reused a payment that can no longer order")
	}
	f.arrive(old)
	f.arrive(*next.Topup)
	f.orders(b.Tenant, 2)
	f.wallet(b.Tenant, p.Price, 0)
}

// Without an order sequence, an order in the same second could have
// happened after this payment opened. Never charge it a second time.
func TestOlderPaymentAndOrderInSameSecond(t *testing.T) {
	f, b, p := newClientShop(t)
	old := f.earlierWebsiteOrder(b, p, 0)
	f.arrive(old)
	f.orders(b.Tenant, 1)
	f.wallet(b.Tenant, p.Price, 0)
}

// The user has the shop in front of them and buys what is not there any more, or
// what they have got meanwhile on another computer.
func TestCheckoutComparesWhatTheUserSaw(t *testing.T) {
	ways := map[string]func(*shopFixture, Buyer, Product) Checkout{
		"balance": func(f *shopFixture, b Buyer, p Product) Checkout {
			f.fund(b.Tenant, 2*p.Price, 0)
			return f.seeing(b, Checkout{}.with(p, ""))
		},
		"payment": func(f *shopFixture, b Buyer, p Product) Checkout {
			return f.seeing(b, Checkout{Amount: p.Price}.with(p, ""))
		},
	}
	for name, decide := range ways {
		t.Run(name, func(t *testing.T) {
			f, b, p := newClientShop(t)
			web := Buyer{Tenant: b.Tenant}
			c := decide(f, b, p)
			// Bought on the website, from the balance.
			f.fund(b.Tenant, p.Price, 0)
			first := f.mustCheckout(web, Checkout{}.with(p, ""))
			_, err := f.request(b, c)
			wantCode(t, err, "already_bought")
			f.orders(b.Tenant, 1)
			// Now they see it, and want another one.
			again := decide(f, b, p)
			f.mustCheckout(b, again)
			// An order that was given back does not stand in the way.
			f2, b2, p2 := newClientShop(t)
			c = decide(f2, b2, p2)
			f2.fund(b2.Tenant, p2.Price, 0)
			o := f2.mustCheckout(Buyer{Tenant: b2.Tenant}, Checkout{}.with(p2, "")).Order
			exclusiveOK(t, f2.st.CancelOrder(o.ID, b2.Tenant, "tenant", ""))
			if c.Amount > 0 {
				_, err = f2.st.AdjustWallet(b2.Tenant, -p2.Price, 0, "test", newIdem(), "platform")
				exclusiveOK(t, err)
			}
			f2.mustCheckout(b2, c)
			// Nobody else's order, and none that never was.
			for _, id := range []string{first.Order.ID, "ord_none"} {
				bad := decide(f2, b2, p2)
				bad.Buy.Seen.After = id
				if _, err = f2.request(b2, bad); !errors.Is(err, ErrInvalid) {
					t.Fatal(id, err)
				}
			}
		})
		t.Run(name+", another product under the same name", func(t *testing.T) {
			f, b, p := newClientShop(t)
			c := decide(f, b, p)
			f.turnIntoPro(p)
			_, err := f.request(b, c)
			wantCode(t, err, "product_changed")
			f.orders(b.Tenant, 0)
			f.mustCheckout(b, decide(f, b, p))
		})
	}
}

func (f *shopFixture) turnIntoPro(p Product) {
	f.t.Helper()
	list, err := f.st.Products(true)
	exclusiveOK(f.t, err)
	for _, x := range list {
		if x.ID == p.ID {
			x.Plan = "pro"
			_, err = f.st.SaveProduct(x, false, "platform")
			exclusiveOK(f.t, err)
		}
	}
}

// The product changes while its buyer is paying. This includes payments of older
// websites. The money stays in the balance.
func TestPaidProductMustBeTheSame(t *testing.T) {
	f, b, p := newClientShop(t)
	top := f.mustCheckout(Buyer{Tenant: b.Tenant}, Checkout{Amount: p.Price}.with(p, "")).Topup
	f.turnIntoPro(p)
	f.arrive(*top)
	f.orders(b.Tenant, 0)
	f.wallet(b.Tenant, p.Price, 0)
	if v := f.purchase(*top); v.Status != PurchaseFailed || v.Reason != "商品有变动，请重新选择" {
		t.Fatalf("%+v", v)
	}
}

// An open payment is used again only for what it says. Otherwise it could still buy
// the earlier product if that comes back.
func TestRenamedProductTakesAnotherPayment(t *testing.T) {
	for _, renews := range []bool{false, true} {
		f, b, p := newClientShop(t)
		parent := ""
		if renews {
			f.readyCard("one", "plus")
			f.fund(b.Tenant, p.Price, 0)
			parent = f.mustCheckout(b, Checkout{}.with(p, "")).Order.ID
			p = f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 9000})
		}
		rename := func(name string) {
			t.Helper()
			list, err := f.st.Products(true)
			exclusiveOK(t, err)
			for _, x := range list {
				if x.ID == p.ID {
					x.Name = name
					_, err = f.st.SaveProduct(x, false, "platform")
					exclusiveOK(t, err)
				}
			}
		}
		rename("甲")
		ask := func() Topup {
			t.Helper()
			c := Checkout{Amount: p.Price}.with(p, parent)
			if !renews {
				c = f.seeing(b, c)
			}
			return *f.mustCheckout(b, c).Topup
		}
		old := ask()
		rename("乙")
		next := ask()
		if next.No == old.No || next.Purchase.Name != "乙" || f.purchase(old).Status != PurchaseFailed {
			t.Fatalf("renews %v: %+v", renews, next.Purchase)
		}
		rename("甲")
		f.arrive(old)
		if v := f.purchase(old); v.Status != PurchaseFailed {
			t.Fatal("bought what was not chosen")
		}
	}
}

// The purchase that decided first wins, whoever comes second is told.
func TestTwoComputersBuyTheSame(t *testing.T) {
	repeatShopRace(t, func(t *testing.T) {
		f, b, p := newClientShop(t)
		f.fund(b.Tenant, 2*p.Price, 0)
		c := f.seeing(b, Checkout{}.with(p, ""))
		errs := raceShop(func() error { _, err := f.checkout(b, c); return err }, func() error { _, err := f.checkout(Buyer{Tenant: b.Tenant}, c); return err })
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatal(errs)
		}
		wantCode(t, errors.Join(errs...), "already_bought")
		f.orders(b.Tenant, 1)
		f.wallet(b.Tenant, p.Price, 0)
	})
}

// A reopened window does not know the old number. The provider said unpaid,
// but a notice reached us before we could reserve a replacement.
func TestClientTopupPaidBetweenQueryAndReservation(t *testing.T) {
	f, b, _ := newClientShop(t)
	exclusiveOK(t, f.st.setClientCodes(1))
	c := Checkout{Idem: newIdem(), Amount: 100, Way: WayCode}
	c.Made = f.mustCheckout(b, c).Topup.No
	old := f.mustCheckout(b, c).Topup
	f.now = f.now.Add(3 * time.Minute)
	next := Checkout{Idem: newIdem(), Amount: old.Amount, Way: WayCode}
	_, err := f.checkout(b, next)
	if !errors.As(err, &next.Checked) || next.Checked.No != old.No {
		t.Fatal(err)
	}
	f.arrive(*old)
	for range 2 {
		v, err := f.checkout(b, next)
		exclusiveOK(t, err)
		if v.Reserved || v.Topup.No != old.No || v.Topup.Status != TopupPaid {
			t.Fatalf("offered another payment: %+v", v.Topup)
		}
		next.Checked = nil
	}
	f.wallet(b.Tenant, 100, 0)
}

// Two computers both saw one place left when they started making codes.
func TestCodeActivationRespectsOpenLimit(t *testing.T) {
	f, b, _ := newClientShop(t)
	exclusiveOK(t, f.st.setClientCodes(1))
	for i := range maxOpenTopups - 1 {
		f.mustCheckout(b, Checkout{Amount: 1000 + int64(i)})
	}
	first := Checkout{Idem: newIdem(), Way: WayCode, Amount: 100}
	second := Checkout{Idem: newIdem(), Way: WayCode, Amount: 200}
	first.Made = f.mustCheckout(b, first).Topup.No
	second.Made = f.mustCheckout(b, second).Topup.No
	f.mustCheckout(b, first)
	_, err := f.checkout(b, second)
	wantCode(t, err, "too_many_topups")
	reserved, err := f.st.Topup(second.Made, b.Tenant)
	exclusiveOK(t, err)
	if reserved.Status != TopupExpired {
		t.Fatal(reserved)
	}
	f.arrive(reserved)
	f.wallet(b.Tenant, 200, 0)
}
