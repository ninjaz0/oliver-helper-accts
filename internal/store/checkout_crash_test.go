package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Every statement, commit, message and answer of a purchase fails once, in turn.
// Then the server and the client go on like after a restart, and the books must
// be right: one order, one charge, nothing left open.

var errInjected = errors.New("injected fault")

// faults counts what happens and lets one of it fail.
type faults struct {
	n, at int
	crash bool // the server is gone afterwards, or it was only this once
	hit   bool
	dead  bool
	also  int // a second fault, if not 0
}

func (f *faults) trips() bool {
	f.n++
	if f.at == 0 || f.n != f.at {
		return false
	}
	f.hit = true
	f.at, f.also = f.also, 0
	return true
}

// step is something the server does.
func (f *faults) step() error {
	if f.dead {
		return errInjected
	}
	if f.trips() {
		f.dead = f.crash
		return errInjected
	}
	return nil
}

type faultConnector struct {
	dsn    string
	driver driver.Driver
	faults *faults
}

func (c faultConnector) Driver() driver.Driver { return c.driver }
func (c faultConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	return &faultConn{conn, c.faults}, err
}

type faultConn struct {
	driver.Conn
	faults *faults
}

func (c *faultConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.faults.step(); err != nil {
		return nil, err
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c *faultConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.faults.step(); err != nil {
		return nil, err
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c *faultConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	if err := c.faults.step(); err != nil {
		return nil, err
	}
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
	return &faultTx{tx, c.faults}, err
}

type faultTx struct {
	driver.Tx
	faults *faults
}

func (t *faultTx) Commit() error {
	if err := t.faults.step(); err != nil {
		if !t.faults.dead {
			_ = t.Tx.Rollback()
		}
		return err
	}
	if err := t.Tx.Commit(); err != nil {
		return err
	}
	return t.faults.step() // saved, but nobody hears about it
}

func (t *faultTx) Rollback() error {
	if t.faults.dead {
		return errInjected // the file is left as after a power cut
	}
	return t.Tx.Rollback()
}

// crashWorld is a server on a database file, and a client that lives on.
type crashWorld struct {
	*shopFixture
	path   string
	key    *vault.Vault
	faults *faults
	buyer  Buyer
	made   []Checkout      // every request that was ever sent
	codes  map[string]bool // in the memory of the server
	noCode bool            // the provider makes none
	paid   string          // the provider knows that somebody has paid this

	coupons []string // of the buyer, in the order in which they were given
}

func (w *crashWorld) boot() {
	w.t.Helper()
	w.faults.dead = false
	w.codes = map[string]bool{}
	hold := *w.faults
	w.faults.at = 0 // a start is not part of this
	st, err := Open(w.path, w.key)
	exclusiveOK(w.t, err)
	exclusiveOK(w.t, st.db.Close())
	plain, err := sql.Open("sqlite", "")
	exclusiveOK(w.t, err)
	defer plain.Close()
	st.db = sql.OpenDB(faultConnector{w.path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate", plain.Driver(), w.faults})
	st.db.SetMaxOpenConns(1)
	st.SetClock(func() time.Time { return w.now })
	exclusiveOK(w.t, st.Ping())
	w.st = st
	w.faults.n, w.faults.at = hold.n, hold.at
}

// after looks at an error: whether the answer is unknown. A dead server starts again.
func (w *crashWorld) after(err error) (lost bool) {
	w.t.Helper()
	if w.faults.dead {
		_ = w.st.db.Close()
		w.boot()
		return true
	}
	if err == nil {
		return w.faults.trips() // the answer gets lost on the way
	}
	var open *OpenPaymentError
	if DenialCode(err) != "" || errors.As(err, &open) {
		return false
	}
	if !w.faults.hit {
		w.t.Fatal("unexpected error:", err)
	}
	return true
}

func newIdem() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// submit is what a client does: it sends a request, and if it hears nothing it
// asks what became of it before it sends another.
func (w *crashWorld) submit(c Checkout) (CheckoutResult, error) {
	w.t.Helper()
	for range 20 {
		c.Idem = newIdem()
		if !w.faults.trips() { // or it dies with the request written down, but not sent
			w.made = append(w.made, c)
			v, err, lost := w.serve(c)
			if !lost {
				return v, err
			}
		}
		for {
			v, err := w.st.CloseRequest(payer(w.buyer, c), c.Idem)
			if w.after(err) {
				continue
			}
			exclusiveOK(w.t, err)
			if v.Ended {
				break // buy again
			}
			return v, nil
		}
	}
	w.t.Fatal("the client never got an answer")
	return CheckoutResult{}, nil
}

// serve is what the server does with a request. The provider knows of one payment
// at most.
func (w *crashWorld) serve(c Checkout) (v CheckoutResult, err error, lost bool) {
	w.t.Helper()
	c.Fresh = func(no string) bool { return w.codes[no] }
	for {
		v, err = w.st.Checkout(payer(w.buyer, c), "zpay", c)
		if w.after(err) {
			return v, err, true
		}
		var open *OpenPaymentError
		if errors.As(err, &open) {
			if c.ask(open); open.No != w.paid {
				continue
			}
			t, err := w.st.Topup(open.No, "")
			if err == nil {
				_, err = w.st.CreditTopup(Payment{No: t.No, Provider: "zpay", ProviderNo: "Z" + t.No, Amount: t.Amount, For: c.Note(w.buyer)})
			}
			if w.after(err) {
				return v, err, true
			}
			continue
		}
		if err != nil || !v.Reserved {
			return v, err, false
		}
		if v.Instead != "" {
			c.Instead = v.Instead
		}
		c.Checked, c.Asked = nil, nil // making a code takes time, so the server asks again
		if c.NoCode = w.noCode; !c.NoCode {
			c.Made, w.codes[v.Topup.No] = v.Topup.No, true
		}
	}
}

// pay lets the money of a payment arrive. The provider repeats its notice.
func (w *crashWorld) pay(t *Topup) {
	w.t.Helper()
	for range 20 {
		_, err := w.st.CreditTopup(Payment{No: t.No, Provider: "zpay", ProviderNo: "Z" + t.No, Amount: t.Amount})
		if !w.after(err) {
			exclusiveOK(w.t, err)
			return
		}
	}
	w.t.Fatal("never credited")
}

// background is what the server does every few seconds.
func (w *crashWorld) background() {
	w.t.Helper()
	for w.after(w.st.SettlePurchases()) {
	}
	for w.after(w.st.SettleTeamPayments()) {
	}
	for w.after(w.st.DispatchShop()) {
	}
}

// finish checks what holds after every purchase, whatever failed.
func (w *crashWorld) finish(orders int, cash, bonus int64) {
	w.t.Helper()
	w.faults.at = 0
	// Copies of all requests arrive late. None of them does anything.
	for _, c := range w.made {
		v, err := w.st.Checkout(payer(w.buyer, c), "zpay", c)
		if err != nil {
			wantCode(w.t, err, "request_ended")
		} else if v.Order == nil && v.Topup == nil && v.Team == nil {
			w.t.Fatal("a request without a result")
		}
	}
	w.background()
	w.orders(w.buyer.Tenant, orders)
	w.wallet(w.buyer.Tenant, cash, bonus)
	w.checkRenewalOrders()
	for what, q := range map[string]string{
		"a purchase that still waits":               `SELECT p.topup_no FROM topup_purchases p JOIN topups u ON u.no=p.topup_no WHERE p.status='waiting' AND u.status='paid'`,
		"two open payments for one thing":           `SELECT p.product_id FROM topup_purchases p JOIN topups u ON u.no=p.topup_no WHERE p.status='waiting' GROUP BY u.tenant_id,p.parent_id,CASE WHEN p.parent_id='' THEN p.product_id END HAVING count(*)>1`,
		"a payment credited twice":                  `SELECT ref FROM wallet_entries WHERE kind='topup' GROUP BY ref HAVING count(*)>1`,
		"a trial that left something":               `SELECT idem FROM shop_orders WHERE idem LIKE 'try:%' UNION SELECT ref FROM wallet_entries WHERE ref LIKE 'try:%'`,
		"an order nobody asked for":                 `SELECT o.id FROM shop_orders o WHERE o.idem NOT LIKE 'topup:%' AND o.idem NOT LIKE 'team:%' AND o.idem<>'before' AND NOT EXISTS(SELECT 1 FROM client_requests r WHERE r.order_id=o.id) AND NOT EXISTS(SELECT 1 FROM gift_codes g WHERE g.order_id=o.id)`,
		"a payment nobody asked for":                `SELECT u.no FROM topups u WHERE (u.status<>'expired' OR u.idem NOT LIKE 'code:%') AND NOT EXISTS(SELECT 1 FROM client_requests r WHERE r.topup_no=u.no)`,
		"a request with two results":                `SELECT idem FROM client_requests WHERE order_id<>'' AND topup_no<>''`,
		"an order at another price than was agreed": `SELECT o.id FROM shop_orders o LEFT JOIN price_quotes q ON q.ref=o.id WHERE (q.ref IS NULL OR q.pay<>o.cash+o.bonus) AND NOT EXISTS(SELECT 1 FROM gift_codes g WHERE g.order_id=o.id)`,
		"a payment at another price":                `SELECT p.topup_no FROM topup_purchases p LEFT JOIN price_quotes q ON q.ref=p.topup_no WHERE q.ref IS NULL OR q.pay<>p.price`,
		"a coupon in two orders":                    `SELECT coupon_id FROM coupon_uses WHERE returned_at=0 GROUP BY coupon_id HAVING count(*)>1`,
		"an order that says too much of a coupon":   `SELECT o.id FROM shop_orders o LEFT JOIN price_quotes q ON q.ref=o.id LEFT JOIN coupon_uses u ON u.order_id=o.id WHERE COALESCE(q.coupon_id,'')<>COALESCE(u.coupon_id,'')`,
		"a coupon that did not come back":           `SELECT o.id FROM shop_orders o JOIN coupon_uses u ON u.order_id=o.id WHERE (o.status='cancelled')<>(u.returned_at<>0)`,
		"a coupon that waits for two payments":      `SELECT q.coupon_id FROM topup_purchases p JOIN price_quotes q ON q.ref=p.topup_no JOIN topups u ON u.no=p.topup_no WHERE q.coupon_id<>'' AND p.status='waiting' GROUP BY q.coupon_id HAVING count(*)>1`,
		"a quote for nothing":                       `SELECT ref FROM price_quotes WHERE ref NOT IN (SELECT id FROM shop_orders UNION SELECT topup_no FROM topup_purchases UNION SELECT id FROM gift_codes UNION SELECT id FROM team_seats)`,
		"a payment for a team without its terms":    `SELECT m.topup_no FROM team_payments m WHERE NOT EXISTS(SELECT 1 FROM topup_purchases p WHERE p.topup_no=m.topup_no AND p.price=m.price)`,
		"a place nobody asked for":                  `SELECT s.id FROM team_seats s WHERE s.idem NOT LIKE 'topup:%' AND NOT EXISTS(SELECT 1 FROM client_requests r WHERE r.order_id=s.id)`,
	} {
		ids, err := w.st.queryIDs(q)
		exclusiveOK(w.t, err)
		if len(ids) > 0 {
			w.t.Fatal(what, ids)
		}
	}
	w.giftBooks()
	w.teamBooks()
}

type crashCase struct {
	name string
	// before builds the shop once, run is tried with every fault.
	before func(*shopFixture, string) []Product
	run    func(*crashWorld, []Product)
}

func (c Checkout) with(p Product, parent string) Checkout {
	c.Buy = &OrderRequest{ProductID: p.ID, ParentID: parent, Price: p.Price}
	return c
}

func crashCases() []crashCase {
	stocked := func(cash, bonus int64) func(*shopFixture, string) []Product {
		return func(f *shopFixture, u string) []Product {
			f.readyCard("one", "plus")
			f.readyCard("two", "plus")
			if cash+bonus > 0 {
				f.fund(u, cash, bonus)
			}
			return []Product{f.plus(10000)}
		}
	}
	owned := func(cash int64) func(*shopFixture, string) []Product {
		return func(f *shopFixture, u string) []Product {
			f.readyCard("one", "plus")
			f.readyCard("two", "plus")
			p := f.plus(10000)
			f.fund(u, 10000+cash, 0)
			_, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: p.Price, Idem: "before"})
			exclusiveOK(f.t, err)
			return []Product{f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 9000})}
		}
	}
	replace := func(paid ...int) func(*crashWorld, []Product) {
		return func(w *crashWorld, p []Product) {
			a, err := w.submit(Checkout{Amount: 10000}.with(p[0], ""))
			exclusiveOK(w.t, err)
			w.more(1000)
			b, err := w.submit(Checkout{Amount: 9000}.with(p[0], ""))
			exclusiveOK(w.t, err)
			for _, i := range paid {
				w.pay([]*Topup{a.Topup, b.Topup}[i])
				w.background()
			}
			switch {
			case len(paid) == 2:
				w.finish(1, 10000, 0)
			case paid[0] == 0:
				w.finish(0, 11000, 0)
			default:
				w.finish(1, 0, 0)
			}
		}
	}
	// The buyer has a level, and the products cost 3.00 less at it.
	levelled := func(before func(*shopFixture, string) []Product) func(*shopFixture, string) []Product {
		return func(f *shopFixture, u string) []Product {
			list := before(f, u)
			f.levelPrices(list[0], 0, list[0].Price-300, list[0].Price-500, 0)
			f.openLevels(FeatureOn)
			f.give(u, 1)
			list[0].Price -= 300
			return list
		}
	}
	// The buyer has some coupons for 10.00 each.
	couponed := func(before func(*shopFixture, string) []Product, n int) func(*shopFixture, string) []Product {
		return func(f *shopFixture, u string) []Product {
			list := before(f, u)
			f.openCoupons(FeatureOn)
			for range n {
				f.coupon(u, 1000, 0, 14)
			}
			return list
		}
	}
	// Codes can be bought, and Bob is there to redeem them.
	gifted := func(before func(*shopFixture, string) []Product) func(*shopFixture, string) []Product {
		return func(f *shopFixture, u string) []Product {
			list := before(f, u)
			f.quickUser("bob")
			f.openGifts(FeatureOn)
			return list
		}
	}
	// Three people pay 90.00 instead of 100.00. Bob and Carol have the money for it.
	teamed := func(before func(*shopFixture, string) []Product) func(*shopFixture, string) []Product {
		return func(f *shopFixture, u string) []Product {
			list := before(f, u)
			f.rich("bob", "carol")
			f.openTeams(FeatureOn)
			f.offer(list[0], TeamOfferInput{Active: true, Price: 9000, Need: 3, Hours: 24})
			return list
		}
	}
	couple := func(f *shopFixture, u string) []Product {
		f.readyCard("one", "plus")
		return []Product{f.plus(10000), f.product(Product{Effect: EffectManual, Price: 3000})}
	}
	return []crashCase{
		{"balance at a level price", levelled(stocked(12000, 500)), func(w *crashWorld, p []Product) {
			_, err := w.submit(Checkout{}.with(p[0], ""))
			exclusiveOK(w.t, err)
			w.finish(1, 2800, 0)
		}},
		{"level reached while paying", levelled(stocked(2000, 500)), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 7200}.with(p[0], ""))
			exclusiveOK(w.t, err)
			w.promote(2)
			w.pay(v.Topup)
			w.finish(1, 0, 0)
		}},
		{"renewal at a level price, then lost", levelled(owned(0)), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 8700}.with(p[0], w.parent()))
			exclusiveOK(w.t, err)
			w.promote(0)
			w.pay(v.Topup)
			w.finish(2, 0, 0)
		}},
		{"balance with a coupon", couponed(stocked(12000, 500), 1), func(w *crashWorld, p []Product) {
			_, err := w.submit(Checkout{}.with(p[0], "").using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			w.finish(1, 3500, 0)
			w.couponIs(0, CouponUsed)
		}},
		{"payment with a coupon that runs out", couponed(stocked(2000, 500), 1), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 6500}.with(p[0], "").using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			w.takeBack(w.coupons[0])
			w.pay(v.Topup)
			w.finish(1, 0, 0)
			w.couponIs(0, CouponUsed)
		}},
		{"renewal paid with a coupon", couponed(owned(0), 1), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 8000}.with(p[0], w.parent()).using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			w.pay(v.Topup)
			w.finish(2, 0, 0)
			w.couponIs(0, CouponUsed)
		}},
		{"coupon moved to the balance, then the payment arrives", couponed(couple, 1), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 9000}.with(p[0], "").using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			w.more(2000)
			_, err = w.submit(Checkout{}.with(p[1], "").using(p[1], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			w.pay(v.Topup)
			w.finish(1, 9000, 0)
			w.couponIs(0, CouponUsed)
		}},
		{"balance instead of the payment that has the coupon", couponed(couple, 1), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 9000}.with(p[0], "").using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			w.more(9000)
			_, err = w.submit(Checkout{}.with(p[0], "").using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			w.pay(v.Topup)
			w.finish(1, 9000, 0)
			w.couponIs(0, CouponUsed)
		}},
		{"coupon moved to another payment, both paid", couponed(couple, 1), func(w *crashWorld, p []Product) {
			a, err := w.submit(Checkout{Amount: 9000}.with(p[0], "").using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			b, err := w.submit(Checkout{Amount: 2000}.with(p[1], "").using(p[1], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			w.pay(b.Topup)
			w.pay(a.Topup)
			w.finish(1, 9000, 0)
			w.couponIs(0, CouponUsed)
		}},
		{"two payments make room for one", couponed(couple, 2), func(w *crashWorld, p []Product) {
			_, err := w.submit(Checkout{Amount: 9000}.with(p[0], "").using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			_, err = w.submit(Checkout{Amount: 2000}.with(p[1], "").using(p[1], w.coupons[1], 1000))
			exclusiveOK(w.t, err)
			c, err := w.submit(Checkout{Amount: 9000}.with(p[0], "").using(p[0], w.coupons[1], 1000))
			exclusiveOK(w.t, err)
			w.pay(c.Topup)
			w.finish(1, 0, 0)
			w.couponIs(0, CouponOpen)
			w.couponIs(1, CouponUsed)
		}},
		{"team started, then left", teamed(stocked(8000, 3000)), func(w *crashWorld, p []Product) {
			v := w.joined("", p[0], "")
			w.until(func() error { return w.st.LeaveTeam(v.ID, v.Seat, w.buyer.Tenant) })
			w.finish(0, 8000, 3000)
		}},
		{"team filled up", teamed(stocked(8000, 3000)), func(w *crashWorld, p []Product) {
			v := w.joined("", p[0], "")
			w.joined("bob", p[0], v.Code)
			w.joined("carol", p[0], v.Code)
			w.finish(1, 2000, 0)
			w.teamIs(v.ID, TeamDone, 3)
			w.orders(w.named("bob"), 1)
			w.orders(w.named("carol"), 1)
		}},
		{"team started with a payment, then filled up", teamed(stocked(2000, 500)), func(w *crashWorld, p []Product) {
			w.pay(w.teamPayment(p[0], 6500, ""))
			w.background()
			var v TeamView
			w.calm(func() { list, _ := w.st.Teams(w.buyer.Tenant); v = list[0] })
			w.joined("bob", p[0], v.Code)
			w.joined("carol", p[0], v.Code)
			w.finish(1, 0, 0)
			w.teamIs(v.ID, TeamDone, 3)
		}},
		{"last place in a team with a payment", teamed(stocked(2000, 500)), func(w *crashWorld, p []Product) {
			v := w.joined("bob", p[0], "")
			w.joined("carol", p[0], v.Code)
			w.pay(w.teamPayment(p[0], 6500, v.Code))
			w.finish(1, 0, 0)
			w.teamIs(v.ID, TeamDone, 3)
		}},
		{"last place taken while paying", teamed(stocked(2000, 500)), func(w *crashWorld, p []Product) {
			v := w.joined("bob", p[0], "")
			w.joined("carol", p[0], v.Code)
			t := w.teamPayment(p[0], 6500, v.Code)
			w.calm(func() { w.team(w.rich("dave")[0], p[0], v.Code) })
			w.pay(t)
			w.finish(0, 8500, 500)
			w.teamIs(v.ID, TeamDone, 3)
		}},
		{"team that is late, with a payment on its way", teamed(stocked(2000, 500)), func(w *crashWorld, p []Product) {
			v := w.joined("bob", p[0], "")
			w.calm(func() { w.now = w.now.Add(24*time.Hour - time.Minute) })
			t := w.teamPayment(p[0], 6500, v.Code)
			w.calm(func() { w.now = w.now.Add(5 * time.Minute) })
			w.until(func() error { return w.st.SettleTeams() })
			w.pay(t)
			w.background()
			w.until(func() error { return w.st.SettleTeams() })
			w.finish(0, 8500, 500)
			w.teamIs(v.ID, TeamFailed, 2)
			w.wallet(w.named("bob"), 9000, 1000)
		}},
		{"money in time, the order late", teamed(stocked(2000, 500)), func(w *crashWorld, p []Product) {
			v := w.joined("bob", p[0], "")
			w.joined("carol", p[0], v.Code)
			w.calm(func() { w.now = w.now.Add(24*time.Hour - time.Minute) })
			t := w.teamPayment(p[0], 6500, v.Code)
			w.calm(func() {
				w.now = w.now.Add(5 * time.Minute)
				w.credit(*t)
				w.now = w.now.Add(time.Hour)
			})
			w.until(func() error { return w.st.SettleTeams() })
			w.background()
			w.until(func() error { return w.st.SettleTeams() })
			w.finish(1, 0, 0)
			w.teamIs(v.ID, TeamDone, 3)
		}},
		{"money came first, somebody else is quicker", teamed(stocked(2000, 500)), func(w *crashWorld, p []Product) {
			v := w.joined("bob", p[0], "")
			w.joined("carol", p[0], v.Code)
			mine := w.teamPayment(p[0], 6500, v.Code)
			var other Topup
			w.calm(func() {
				other = w.payTeam(w.quickUser("dave"), p[0], 9000, v.Code)
				w.credit(*mine)
			})
			w.pay(&other)
			w.finish(1, 0, 0)
			w.teamIs(v.ID, TeamDone, 3)
			w.wallet(w.named("dave"), 9000, 0)
		}},
		{"money in time, the order never works", teamed(stocked(2000, 500)), func(w *crashWorld, p []Product) {
			v := w.joined("bob", p[0], "")
			w.joined("carol", p[0], v.Code)
			mine := w.teamPayment(p[0], 6500, v.Code)
			var next Topup
			w.calm(func() {
				next = w.payTeam(w.quickUser("dave"), p[0], 9000, v.Code)
				w.breakSeats(w.buyer.Tenant)
				w.credit(*mine)
				w.credit(next)
			})
			settle := func() {
				err := w.st.SettleTeamPayments()
				if err == nil || w.faults.dead || !strings.Contains(err.Error(), "broken") {
					w.after(err)
				}
			}
			waits := func() (yes bool) {
				w.calm(func() { yes = w.purchase(*mine).Status == PurchaseWaiting })
				return yes
			}
			for i := 0; i < 5 && waits(); i++ { // a server that starts again counts anew
				settle()
				w.calm(func() { w.now = w.now.Add(10 * time.Minute) })
				settle()
			}
			w.finish(0, 8500, 500)
			w.purchaseIs(*mine, PurchaseFailed, gaveUp)
			w.teamIs(v.ID, TeamDone, 3)
			w.wallet(w.named("dave"), 0, 0)
			if w.givenUp(*mine) != 1 {
				w.t.Fatal("not told once")
			}
		}},
		{"team ended by the administrator", teamed(stocked(8000, 3000)), func(w *crashWorld, p []Product) {
			v := w.joined("", p[0], "")
			w.joined("bob", p[0], v.Code)
			w.until(func() error { return w.st.EndTeam(v.ID, "platform") })
			w.finish(0, 8000, 3000)
			w.wallet(w.named("bob"), 9000, 1000)
		}},
		{"gift, redeemed at once", gifted(stocked(8000, 3000)), func(w *crashWorld, p []Product) {
			g := w.giftCode(p[0])
			o := w.redeemed("bob", g.Code)
			w.finish(0, 1000, 0)
			if len(w.orders(w.named("bob"), 1)) != 1 || w.order(o.ID).Status != OrderActive {
				w.t.Fatal("not delivered")
			}
			w.wallet(w.named("bob"), 0, 0)
		}},
		{"gift that waits, delivered and refunded", gifted(func(f *shopFixture, u string) []Product { f.fund(u, 9000, 2000); return []Product{f.plus(10000)} }), func(w *crashWorld, p []Product) {
			o := w.redeemed("bob", w.giftCode(p[0]).Code)
			w.calm(func() { w.readyCard("late", "plus") })
			w.background()
			w.calm(func() { w.now = w.now.Add(14 * 24 * time.Hour) })
			w.until(func() error { _, err := w.st.RefundOrder(o.ID, "", "platform"); return err }, "not_refundable")
			w.finish(0, 5000, 1000)
		}},
		{"gift returned", gifted(stocked(8000, 3000)), func(w *crashWorld, p []Product) {
			g := w.giftCode(p[0])
			w.until(func() error { return w.st.ReturnGift(g.ID, w.buyer.Tenant, "tenant:"+w.buyer.Tenant) })
			w.until(func() error { _, err := w.st.RedeemGift(w.named("bob"), g.Code); return err }, "gift_returned")
			w.finish(0, 8000, 3000)
			w.orders(w.named("bob"), 0)
		}},
		{"gift cancelled in the queue", gifted(func(f *shopFixture, u string) []Product { f.fund(u, 9000, 2000); return []Product{f.plus(10000)} }), func(w *crashWorld, p []Product) {
			o := w.redeemed("bob", w.giftCode(p[0]).Code)
			w.until(func() error { return w.st.CancelOrder(o.ID, "", "platform", "") })
			w.finish(0, 9000, 2000)
			w.wallet(w.named("bob"), 0, 0)
		}},
		{"gift for somebody who registers with it", gifted(stocked(10000, 0)), func(w *crashWorld, p []Product) {
			g := w.giftCode(p[0])
			var id string
			w.until(func() (err error) {
				in := RegisterInput{Username: "carol", Password: "correct horse", Gift: g.Code}
				if id, _, err = w.st.ResumeGiftSignup(in); id == "" && err == nil { // as signup does
					id, _, err = w.st.Register(in)
				}
				return err
			})
			w.finish(0, 0, 0)
			if o := w.orders(id, 1)[0]; id != w.named("carol") || o.Status != OrderActive {
				w.t.Fatalf("%s %+v", id, o)
			}
		}},
		{"gift bought beside an open payment", gifted(stocked(12000, 0)), func(w *crashWorld, p []Product) {
			w.calm(func() { w.reprice(p[0], 13000) })
			p[0].Price = 13000
			v, err := w.submit(Checkout{Amount: 1000}.with(p[0], ""))
			exclusiveOK(w.t, err)
			w.more(1000)
			w.giftCode(p[0])
			w.pay(v.Topup)
			w.finish(0, 1000, 0) // the money was spent on the gift, so the payment stays in the balance
		}},
		{"cancelled in the queue", couponed(func(f *shopFixture, u string) []Product { f.fund(u, 9000, 0); return []Product{f.plus(10000)} }, 1), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{}.with(p[0], "").using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			for w.after(w.st.CancelOrder(v.Order.ID, w.buyer.Tenant, "tenant:"+w.buyer.Tenant, "")) {
			}
			w.faults.at = 0
			w.wallet(w.buyer.Tenant, 9000, 0)
			w.couponIs(0, CouponOpen)
			v, err = w.submit(Checkout{}.with(p[0], "").using(p[0], w.coupons[0], 1000))
			exclusiveOK(w.t, err)
			w.finish(2, 0, 0)
			w.couponIs(0, CouponUsed)
		}},
		{"balance", stocked(12000, 500), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{}.with(p[0], ""))
			exclusiveOK(w.t, err)
			if v.Order == nil || v.Order.Status != OrderActive {
				w.t.Fatalf("%+v", v.Order)
			}
			w.finish(1, 2500, 0)
		}},
		{"queue", func(f *shopFixture, u string) []Product { f.fund(u, 10000, 0); return []Product{f.plus(10000)} }, func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{}.with(p[0], ""))
			exclusiveOK(w.t, err)
			if v.Order == nil || v.Order.Status != OrderQueued {
				w.t.Fatalf("%+v", v.Order)
			}
			w.finish(1, 0, 0)
		}},
		{"topup", stocked(100, 0), func(w *crashWorld, _ []Product) {
			v, err := w.submit(Checkout{Amount: 5000})
			exclusiveOK(w.t, err)
			w.pay(v.Topup)
			w.finish(0, 5100, 0)
		}},
		{"code", stocked(100, 0), func(w *crashWorld, _ []Product) {
			v := w.code("")
			w.pay(v)
			w.finish(0, 5100, 0)
		}},
		{"code run out, then paid", stocked(0, 0), func(w *crashWorld, _ []Product) {
			a := w.code("")
			clear(w.codes)
			w.paid = a.No // nobody knows yet
			if b := w.code(a.No); b.No != a.No || b.Status != TopupPaid {
				w.t.Fatalf("another payment: %+v", b)
			}
			w.pay(a)
			w.finish(0, 5000, 0)
		}},
		{"code run out, both paid", stocked(0, 0), func(w *crashWorld, _ []Product) {
			a := w.code("")
			clear(w.codes)
			b := w.code(a.No)
			if a.No == b.No {
				w.t.Fatal("shown again after it has run out")
			}
			w.pay(b)
			w.pay(a)
			w.finish(0, 10000, 0)
		}},
		{"no code", stocked(0, 0), func(w *crashWorld, _ []Product) {
			w.noCode = true
			p := w.code("")
			if p.ByCode {
				w.t.Fatal("a code from nowhere")
			}
			w.pay(p)
			w.finish(0, 5000, 0)
		}},
		{"direct", stocked(2000, 500), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 7500}.with(p[0], ""))
			exclusiveOK(w.t, err)
			w.pay(v.Topup)
			w.finish(1, 0, 0)
		}},
		{"renew from the balance", owned(9100), func(w *crashWorld, p []Product) {
			_, err := w.submit(Checkout{}.with(p[0], w.parent()))
			exclusiveOK(w.t, err)
			w.finish(2, 100, 0)
		}},
		{"renew with a payment", owned(0), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 9000}.with(p[0], w.parent()))
			exclusiveOK(w.t, err)
			w.pay(v.Topup)
			w.finish(2, 0, 0)
		}},
		{"replaced, new paid", stocked(0, 0), replace(1)},
		{"replaced, old paid", stocked(0, 0), replace(0)},
		{"replaced, old then new paid", stocked(0, 0), replace(0, 1)},
		{"replaced, new then old paid", stocked(0, 0), replace(1, 0)},
		{"paid while the provider is asked", stocked(0, 0), func(w *crashWorld, p []Product) {
			a, err := w.submit(Checkout{Amount: 10000}.with(p[0], ""))
			exclusiveOK(w.t, err)
			w.more(1000)
			c := Checkout{Amount: 9000, Idem: newIdem()}.with(p[0], "")
			var open *OpenPaymentError
			for {
				_, err = w.st.Checkout(payer(w.buyer, c), "zpay", c)
				if !w.after(err) {
					break
				}
			}
			if !errors.As(err, &open) || open.No != a.Topup.No {
				w.t.Fatal("expected the earlier payment", err)
			}
			w.made = append(w.made, c)
			w.pay(a.Topup) // there is no second one then, and the client is told so
			for {
				v, err := w.st.CloseRequest(w.buyer, c.Idem)
				if w.after(err) {
					continue
				}
				if err != nil || !v.Ended {
					w.t.Fatal("something came of it", v, err)
				}
				break
			}
			w.finish(1, 1000, 0)
		}},
		{"deleted before the money arrives", stocked(0, 0), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 10000}.with(p[0], ""))
			exclusiveOK(w.t, err)
			w.discontinue(p[0])
			w.pay(v.Topup)
			w.finish(0, 10000, 0)
		}},
		{"deleted while a renewal is paid", owned(0), func(w *crashWorld, p []Product) {
			v, err := w.submit(Checkout{Amount: 9000}.with(p[0], w.parent()))
			exclusiveOK(w.t, err)
			w.discontinue(p[0])
			w.pay(v.Topup)
			w.finish(2, 0, 0)
		}},
		{"payment, then from the balance", stocked(9000, 0), func(w *crashWorld, p []Product) {
			a, err := w.submit(Checkout{Amount: 1000}.with(p[0], ""))
			exclusiveOK(w.t, err)
			more, err := w.submit(Checkout{Amount: 1000})
			exclusiveOK(w.t, err)
			w.pay(more.Topup)
			_, err = w.submit(Checkout{}.with(p[0], ""))
			exclusiveOK(w.t, err)
			w.pay(a.Topup) // the money stays in the balance
			w.finish(1, 1000, 0)
		}},
	}
}

func (w *crashWorld) code(instead string) *Topup {
	w.t.Helper()
	v, err := w.submit(Checkout{Amount: 5000, Way: WayCode, Instead: instead})
	exclusiveOK(w.t, err)
	if v.Topup == nil || v.Topup.Amount != 5000 {
		w.t.Fatalf("%+v", v)
	}
	return v.Topup
}

// more is money that has nothing to do with the purchase.
func (w *crashWorld) more(cash int64) {
	w.t.Helper()
	idem := newIdem()
	for {
		_, err := w.st.AdjustWallet(w.buyer.Tenant, cash, 0, "test", idem, "platform")
		if !w.after(err) {
			exclusiveOK(w.t, err)
			return
		}
	}
}

// discontinue deletes a product, and asks again if the answer gets lost.
func (w *crashWorld) discontinue(p Product) {
	w.t.Helper()
	for {
		err := w.st.DeleteProduct(p.ID, p.Version, "platform")
		if w.after(err) {
			continue
		}
		if DenialCode(err) != "product_deleted" {
			exclusiveOK(w.t, err)
		}
		return
	}
}

// promote gives the buyer a level. If the answer gets lost, it may have worked.
func (w *crashWorld) promote(rank int) {
	w.t.Helper()
	for {
		_, version, err := levelsOf(w.st.db)
		if err == nil {
			err = w.st.SetUserLevel(w.buyer.Tenant, rank, version, "platform")
		}
		if !w.after(err) {
			exclusiveOK(w.t, err)
			return
		}
	}
}

// until repeats something that can be repeated, as long as the answer gets lost. It
// may end with one of these refusals: then it went through before.
func (w *crashWorld) until(do func() error, refusals ...string) {
	w.t.Helper()
	for range 20 {
		err := do()
		if w.after(err) {
			continue
		}
		if err == nil || !slices.Contains(refusals, DenialCode(err)) {
			exclusiveOK(w.t, err)
		}
		return
	}
	w.t.Fatal("never answered")
}

// calm does something that is no part of what is tried.
func (w *crashWorld) calm(do func()) {
	hold := *w.faults
	w.faults.at = 0
	do()
	w.faults.n, w.faults.at = hold.n, hold.at
}

func (w *crashWorld) named(user string) (id string) {
	w.t.Helper()
	w.calm(func() { id = w.shopFixture.named(user) })
	return id
}

// joined takes a place from the balance: the buyer as a client does it, anybody else
// with the same number again and again.
func (w *crashWorld) joined(user string, p Product, code string) TeamView {
	w.t.Helper()
	var c Checkout
	w.calm(func() { c = w.teamBuy(p, 9000, code) })
	if user == "" {
		v, err := w.submit(c)
		exclusiveOK(w.t, err)
		return *v.Team
	}
	var v CheckoutResult
	b := Buyer{Tenant: w.named(user)}
	c.Idem = newIdem()
	w.until(func() (err error) { v, err = w.st.Checkout(b, "zpay", c); return err })
	return *v.Team
}

func (w *crashWorld) teamPayment(p Product, amount int64, code string) *Topup {
	w.t.Helper()
	var c Checkout
	w.calm(func() { c = w.teamBuy(p, 9000, code) })
	c.Amount = amount
	v, err := w.submit(c)
	exclusiveOK(w.t, err)
	return v.Topup
}

func (w *crashWorld) giftCode(p Product) (g Gift) {
	w.t.Helper()
	var in GiftRequest
	w.calm(func() { in = w.giftRequest(p, p.Price) })
	in.Card = &GiftCard{Cover: "moon", Text: "一路顺风"}
	w.until(func() (err error) { g, err = w.st.BuyGift(Buyer{Tenant: w.buyer.Tenant}, in); return err })
	if g.Card == nil || *g.Card != *in.Card {
		w.t.Fatal("gift lost its card")
	}
	return g
}

func (w *crashWorld) redeemed(user, code string) (o Order) {
	w.t.Helper()
	id := w.named(user)
	w.until(func() (err error) { o, err = w.st.RedeemGift(id, code); return err })
	return o
}

func (w *crashWorld) parent() string {
	ids, err := w.st.queryIDs(`SELECT id FROM shop_orders WHERE idem='before'`)
	w.t.Helper()
	if w.after(err) {
		return w.parent()
	}
	return ids[0]
}

func TestCheckoutSurvivesEveryFault(t *testing.T) {
	for _, c := range crashCases() {
		t.Run(c.name, func(t *testing.T) {
			// One shop, copied for every try: making users is slow on purpose.
			key := make([]byte, 32)
			rand.Read(key)
			v, err := vault.New(key)
			exclusiveOK(t, err)
			dir := t.TempDir()
			base := filepath.Join(dir, "base.db")
			st, err := Open(base, v)
			exclusiveOK(t, err)
			now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
			f := &shopFixture{poolFixture: &poolFixture{t: t, st: st, now: now}}
			st.SetClock(func() time.Time { return f.now })
			exclusiveOK(t, st.setClientShop(ClientShopOn))
			exclusiveOK(t, st.setClientCodes(1))
			u := f.quickUser("alice")
			b := f.buyer(u)
			products := c.before(f, u)
			exclusiveOK(t, st.Close())
			image, err := os.ReadFile(base)
			exclusiveOK(t, err)

			try := func(plan faults) (hit bool, steps int) {
				w := &crashWorld{shopFixture: &shopFixture{poolFixture: &poolFixture{t: t, now: f.now}}, path: filepath.Join(dir, "try.db"), key: v, faults: &plan, buyer: b}
				for _, end := range []string{"", "-wal", "-shm"} {
					_ = os.Remove(w.path + end)
				}
				exclusiveOK(t, os.WriteFile(w.path, image, 0o600))
				w.boot()
				at := plan.at
				plan.at = 0
				w.coupons, err = w.st.queryIDs(`SELECT id FROM coupons ORDER BY rowid`)
				exclusiveOK(t, err)
				plan.n, plan.at = 0, at
				defer func() { _ = w.st.db.Close() }()
				defer func() {
					if t.Failed() {
						t.Logf("with %+v", plan)
					}
				}()
				c.run(w, products)
				return plan.hit, plan.n
			}
			// The race detector makes this many times slower and finds nothing in it,
			// as only one thing happens at a time. There, some steps have to do.
			stride := 1
			if raceEnabled {
				stride = 13
			} else if runtime.GOOS == "windows" {
				stride = 5
			}
			_, steps := try(faults{})
			for i, crash := range []bool{true, false} {
				for at := 1 + i*stride/2; ; at += stride {
					hit, _ := try(faults{at: at, crash: crash})
					if !hit {
						break
					}
				}
			}
			tried := 0
			if os.Getenv("ACCTS_FAULT_PAIRS") != "" {
				// Another one while it recovers, right after or a while later. This
				// takes minutes, so it is for changes to these functions.
				for at := 1; at <= steps; at++ {
					for _, gap := range []int{1, 2, 3, 5, 8, 13, 21, 34, 55} {
						try(faults{at: at, also: at + gap, crash: (at+gap)%2 == 0})
						tried++
					}
				}
			}
			t.Logf("%d steps, one in %d failed, %d pairs", steps, stride, tried)
		})
	}
}

// buyer is a computer whose user has just confirmed the password.
func (f *shopFixture) buyer(user string) Buyer {
	f.t.Helper()
	d, _, _, err := f.st.BindDevice(user, "Mac", "darwin", "arm64", "h", AppInfo{})
	exclusiveOK(f.t, err)
	b := Buyer{Tenant: user, Device: d.ID, TokenHash: d.TokenHash, ConfirmedUntil: f.unix(10 * time.Minute)}
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT key_version FROM tenants WHERE id=?`, user).Scan(&b.KeyVersion))
	return b
}

func (s *Store) setClientCodes(n int) error {
	_, err := s.db.Exec(`INSERT INTO shop_settings(key,value) VALUES('client_codes',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, n)
	return err
}

func (s *Store) setClientShop(n int) error {
	_, err := s.db.Exec(`INSERT INTO shop_settings(key,value) VALUES('client_shop',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, fmt.Sprint(n))
	return err
}
