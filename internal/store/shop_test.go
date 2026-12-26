package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type shopFixture struct {
	*poolFixture
	n int
}

func newShop(t *testing.T) *shopFixture { return &shopFixture{poolFixture: newPoolFixture(t)} }

// readyCard is one that the shop can sell. The one of poolFixture has 7 days.
func (f *shopFixture) readyCard(label, plan string) ExclusiveCard {
	f.t.Helper()
	id := f.poolFixture.readyCard(label, plan).ID
	f.days(id, DefaultServiceDays)
	return loadExclusiveTest(f.t, f.st, id)
}

func (f *shopFixture) days(card string, days int64) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.EditExclusive(card, ExclusiveEdit{ValidDays: &days}, "platform"))
}

func (f *shopFixture) product(p Product) Product {
	f.t.Helper()
	p.Listed = true
	if p.Name == "" {
		p.Name = p.Effect + p.Plan
	}
	if p.RebateBP == 0 {
		p.RebateBP = -1
	}
	id, err := f.st.SaveProduct(p, false, "platform")
	exclusiveOK(f.t, err)
	list, err := f.st.Products(true)
	exclusiveOK(f.t, err)
	return list[slices.IndexFunc(list, func(p Product) bool { return p.ID == id })]
}

func (f *shopFixture) plus(price int64) Product {
	return f.product(Product{Effect: EffectExclusive, Plan: "plus", Price: price, AllowQueue: true})
}

func (f *shopFixture) user(name, invite string) string {
	f.t.Helper()
	if invite == "" {
		var err error
		invite, err = f.st.CreateInvite(InviteInput{Note: name}, "platform")
		exclusiveOK(f.t, err)
	}
	id, _, err := f.st.Register(RegisterInput{Username: name, Password: "correct horse " + name, Invite: invite})
	exclusiveOK(f.t, err)
	return id
}

func (f *shopFixture) fund(user string, cash, bonus int64) {
	f.t.Helper()
	f.n++
	_, err := f.st.AdjustWallet(user, cash, bonus, "test", fmt.Sprint("fund", f.n), "platform")
	exclusiveOK(f.t, err)
}

func (f *shopFixture) buy(user string, p Product, parent string) Order {
	f.t.Helper()
	f.n++
	o, err := f.st.PlaceOrder(user, OrderRequest{ProductID: p.ID, Price: p.Price, ParentID: parent, Idem: fmt.Sprint("buy", f.n)})
	exclusiveOK(f.t, err)
	return o
}

func (f *shopFixture) topup(user string, amount int64, idem string) (Topup, error) {
	v, err := f.st.Checkout(Buyer{Tenant: user}, "zpay", Checkout{Idem: idem, Amount: amount})
	if err != nil {
		return Topup{}, err
	}
	return *v.Topup, nil
}

func (f *shopFixture) order(id string) Order {
	f.t.Helper()
	o, err := orderTx(f.st.db, id)
	exclusiveOK(f.t, err)
	return o
}

func (f *shopFixture) wallet(user string, cash, bonus int64) {
	f.t.Helper()
	w, err := f.st.Wallet(user)
	exclusiveOK(f.t, err)
	if w.Cash != cash || w.Bonus != bonus {
		f.t.Fatalf("wallet %d/%d, want %d/%d", w.Cash, w.Bonus, cash, bonus)
	}
	bad, err := f.st.WalletMismatches()
	exclusiveOK(f.t, err)
	if len(bad) != 0 {
		f.t.Fatal("ledger mismatch", bad)
	}
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var c *CodedError
	if !errors.As(err, &c) || c.Code != code {
		t.Fatalf("error %v, want %s", err, code)
	}
}

func (f *shopFixture) breakCard(id string) {
	f.t.Helper()
	_, err := f.st.SaveExclusiveQuota(loadExclusiveTest(f.t, f.st, id), "plus", QuotaSnapshot{}, "授权已失效，请重新授权", true)
	exclusiveOK(f.t, err)
}

func (f *shopFixture) relogin(id string) {
	f.t.Helper()
	a := loadExclusiveTest(f.t, f.st, id)
	f.n++
	in := AccountUpsertInput{Email: a.Email, ChatGPTAccountID: a.AccountID, ChatGPTUserID: a.UserID, PlanType: "plus", ATExpiresAt: f.unix(time.Hour), SourceKind: "login", Actor: "platform"}
	in.Bundle.ChatGPTAccountID, in.Bundle.AccessToken, in.Bundle.RefreshToken = a.AccountID, "at", fmt.Sprint("again", f.n)
	exclusiveOK(f.t, f.st.SaveExclusiveLogin(id, a.Generation, in))
}

const day = 24 * time.Hour

// renewTokens keeps test cards deliverable after the clock moved on.
func (f *shopFixture) renewTokens() {
	_, err := f.st.db.Exec(`UPDATE exclusive_accounts SET at_expires_at=? WHERE generation>0`, f.unix(time.Hour))
	exclusiveOK(f.t, err)
}

func TestShopDeliversFromStockWithFullTerm(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	d := f.device(u)
	old := f.readyCard("old", "plus").ID
	f.now = f.now.Add(time.Minute)
	f.readyCard("new", "plus")
	f.readyCard("pro", "pro")
	f.now = f.now.Add(40 * day) // cards in stock do not age
	f.renewTokens()
	p := f.plus(10000)
	if p.Stock != 2 || p.Waiting != 0 {
		t.Fatal(p.Stock, p.Waiting)
	}
	_, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: p.Price, Idem: "poor"})
	wantCode(t, err, "insufficient_balance")
	if !strings.Contains(err.Error(), "100.00") {
		t.Fatal(err)
	}
	f.fund(u, 12000, 0)
	_, err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: 1, Idem: "cheap"})
	wantCode(t, err, "price_changed")
	o := f.buy(u, p, "")
	if o.Status != OrderActive || o.CardID != old || o.ends != f.unix(28*day) {
		t.Fatalf("%+v", o)
	}
	if a := loadExclusiveTest(t, f.st, old); a.TenantID != u || a.EndsAt != FormatTime(f.unix(28*day)) {
		t.Fatal(a.TenantID, a.EndsAt)
	}
	if g := f.activeGrant(d); g == nil || g.AccountID != old || g.EndsAt != o.ends {
		t.Fatal("not delivered to the computer")
	}
	f.wallet(u, 2000, 0)
	f.now = f.now.Add(28 * day)
	exclusiveOK(t, f.st.ShopPass())
	if o = f.order(o.ID); o.Status != OrderEnded {
		t.Fatal(o.Status)
	}
}

func TestShopRaceAndIdempotency(t *testing.T) {
	f := newShop(t)
	a, b := f.user("alice", ""), f.user("bob", "")
	f.fund(a, 10000, 0)
	f.fund(b, 10000, 0)
	f.readyCard("one", "plus")
	p := f.plus(1000)
	var wg sync.WaitGroup
	for range 20 {
		for _, u := range []string{a, b} {
			wg.Go(func() {
				if _, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: 1000, Idem: "same"}); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	f.wallet(a, 9000, 0)
	f.wallet(b, 9000, 0)
	all, _, err := f.st.Orders("", "", 0, 50)
	exclusiveOK(t, err)
	states := map[string]int{}
	for _, o := range all {
		states[o.Status]++
	}
	if len(all) != 2 || states[OrderActive] != 1 || states[OrderQueued] != 1 {
		t.Fatal(states)
	}
}

func TestShopQueueOrderCancelAndSuspension(t *testing.T) {
	f := newShop(t)
	p := f.plus(1000)
	var users []string
	var orders []Order
	for i := range 4 {
		u := f.user(fmt.Sprint("user", i), "")
		f.fund(u, 600, 900)
		users, orders = append(users, u), append(orders, f.buy(u, p, ""))
	}
	list, _, err := f.st.Orders(users[2], "", 0, 10)
	exclusiveOK(t, err)
	if list[0].Status != OrderQueued || list[0].Ahead != 2 || list[0].TenantID != "" {
		t.Fatalf("%+v", list[0])
	}
	f.wallet(users[0], 500, 0) // rebates are spent first
	exclusiveOK(t, f.st.CancelOrder(orders[0].ID, users[0], "tenant", ""))
	exclusiveOK(t, f.st.CancelOrder(orders[0].ID, users[0], "tenant", ""))
	f.wallet(users[0], 600, 900)
	if err := f.st.CancelOrder(orders[1].ID, users[0], "tenant", ""); !errors.Is(err, ErrNotFound) {
		t.Fatal("cancelled another user's order", err)
	}
	exclusiveOK(t, f.st.UpdateTenant(users[1], TenantInput{Name: "user1", Status: "suspended", MaxDevices: 3}, "platform"))
	card := f.readyCard("late", "plus").ID
	exclusiveOK(t, f.st.DispatchShop())
	if f.order(orders[1].ID).Status != OrderQueued || f.order(orders[2].ID).CardID != card || f.order(orders[3].ID).Status != OrderQueued {
		t.Fatal("wrong order served")
	}
	wantCode(t, f.st.CancelOrder(orders[2].ID, users[2], "tenant", ""), "not_cancellable")
	exclusiveOK(t, f.st.UpdateTenant(users[1], TenantInput{Name: "user1", Status: "active", MaxDevices: 3}, "platform"))
	f.readyCard("later", "plus")
	exclusiveOK(t, f.st.DispatchShop())
	if f.order(orders[1].ID).Status != OrderActive || f.order(orders[3].ID).Status != OrderQueued {
		t.Fatal("a resumed user lost their place")
	}
}

func TestShopCancelRacesDelivery(t *testing.T) {
	for range 20 {
		f := newShop(t)
		u := f.user("alice", "")
		f.fund(u, 1000, 0)
		o := f.buy(u, f.plus(1000), "")
		f.readyCard("card", "plus")
		var wg sync.WaitGroup
		wg.Go(func() { _ = f.st.CancelOrder(o.ID, u, "tenant", "") })
		wg.Go(func() { _ = f.st.DispatchShop() })
		wg.Wait()
		card := loadExclusiveTest(t, f.st, func() (id string) {
			exclusiveOK(t, f.st.db.QueryRow(`SELECT id FROM exclusive_accounts`).Scan(&id))
			return
		}())
		switch f.order(o.ID).Status {
		case OrderCancelled:
			f.wallet(u, 1000, 0)
			if card.TenantID != "" {
				t.Fatal("refunded and delivered")
			}
		case OrderActive:
			f.wallet(u, 0, 0)
			if card.TenantID != u {
				t.Fatal("charged without a card")
			}
		default:
			t.Fatal("undecided")
		}
	}
}

func TestShopAftersalePausesAndReissues(t *testing.T) {
	f := newShop(t)
	u, next := f.user("alice", ""), f.user("bob", "")
	d := f.device(u)
	f.fund(u, 1000, 0)
	f.fund(next, 1000, 0)
	card := f.readyCard("card", "plus").ID
	p := f.plus(1000)
	o := f.buy(u, p, "")
	f.now = f.now.Add(8 * day)
	f.breakCard(card)
	if got := f.order(o.ID); got.Status != OrderAftersale || got.PausedAt == "" || f.activeGrant(d) != nil {
		t.Fatal("not paused", got.Status)
	}
	f.now = f.now.Add(30 * day) // longer than the term that is left
	exclusiveOK(t, f.st.ShopPass())
	f.relogin(card)
	if got := f.order(o.ID); got.Status != OrderActive || got.ends != f.unix(20*day) || loadExclusiveTest(t, f.st, card).EndsAt != got.EndsAt {
		t.Fatal("paused time lost", got.Status, got.EndsAt)
	}
	if f.activeGrant(d) == nil {
		t.Fatal("not delivered again")
	}
	f.breakCard(card)
	waiting := f.buy(next, p, "")
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	f.now = f.now.Add(day)
	fresh := f.readyCard("fresh", "plus").ID
	exclusiveOK(t, f.st.DispatchShop())
	if got := f.order(o.ID); got.CardID != fresh || got.Status != OrderActive || got.ends != f.unix(20*day) || got.started != o.started {
		t.Fatalf("%+v", got)
	}
	if f.order(waiting.ID).Status != OrderQueued {
		t.Fatal("a new order overtook the replacement")
	}
	if a := loadExclusiveTest(t, f.st, card); a.Status != "expired" {
		t.Fatal("old card still usable", a.Status)
	}
	if g := f.activeGrant(d); g == nil || g.AccountID != fresh {
		t.Fatal("replacement not delivered")
	}
}

// oldRenewal is what a renewal was up to 0.6.0. It extends the card at once.
func (f *shopFixture) oldRenewal(o Order, price int64) Order {
	f.t.Helper()
	r := f.buy(o.TenantID, f.product(Product{Effect: EffectRenew, Plan: o.Plan, Price: price}), o.ID)
	tx, err := f.st.db.Begin()
	exclusiveOK(f.t, err)
	defer tx.Rollback()
	ends := o.ends + r.Days*86400
	for _, q := range []string{
		`UPDATE exclusive_accounts SET ends_at=?2 WHERE id=?3`, `UPDATE shop_orders SET ends_at=?2 WHERE id=?1`,
		`UPDATE shop_orders SET status='ended',card_id=?3,started_at=?4,ends_at=?2,closed_at=?5 WHERE id=?6`,
	} {
		_, err = tx.Exec(q, o.ID, ends, o.CardID, o.ends, f.unix(0), r.ID)
		exclusiveOK(f.t, err)
	}
	exclusiveOK(f.t, f.st.completePurchaseTx(tx, r, f.unix(0)))
	exclusiveOK(f.t, tx.Commit())
	return f.order(r.ID)
}

func TestShopRefundSplitsRenewalsAndRebates(t *testing.T) {
	f := newShop(t)
	host := f.user("host", "")
	exclusiveOK(t, func() error { _, err := f.st.CreateInvite(InviteInput{TenantID: host}, "platform"); return err }())
	v, err := f.st.Invite(host)
	exclusiveOK(t, err)
	u := f.user("guest", strings.ToLower(v.Code[:5]+"-"+v.Code[5:]))
	f.fund(u, 28000, 2800)
	f.readyCard("card", "plus")
	o := f.buy(u, f.plus(28000), "") // 2800 bonus + 25200 cash
	r := f.oldRenewal(o, 2800)
	f.now = f.now.Add(7*day - time.Second)
	exclusiveOK(t, f.st.ShopPass())
	f.wallet(host, 0, 0)
	f.now = f.now.Add(time.Second)
	exclusiveOK(t, f.st.ShopPass())
	exclusiveOK(t, f.st.ShopPass())
	f.wallet(host, 0, 2520+280)
	// The host spends most of it before the guest is refunded on day 14.
	f.fund(host, 0, -2700)
	f.now = f.now.Add(7 * day)
	q, err := f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	if q.Cash != 12600+2800 || q.Bonus != 1400 {
		t.Fatalf("%+v", q)
	}
	f.wallet(u, 15400, 1400)
	w, _ := f.st.Wallet(host)
	if w.Bonus != 0 || w.Owed != 1260+280-100 {
		t.Fatalf("%+v", w)
	}
	if f.order(o.ID).Status != OrderRefunded || f.order(r.ID).Status != OrderRefunded {
		t.Fatal("not closed")
	}
	if _, err = f.st.RefundOrder(o.ID, "", "platform"); err == nil {
		t.Fatal("refunded twice")
	}
	// The next rebate first settles what is owed.
	f.readyCard("two", "plus")
	f.fund(u, 28000-15400, -1400)
	f.buy(u, f.product(Product{Name: "again", Effect: EffectExclusive, Plan: "plus", Price: 28000, AllowQueue: true}), "")
	f.now = f.now.Add(8 * day)
	exclusiveOK(t, f.st.ShopPass())
	f.wallet(host, 0, 2800-1440)
}

func TestInviteShareCode(t *testing.T) {
	f := newShop(t)
	owner := f.user("owner", "")
	check := func(code, share string) {
		t.Helper()
		v, err := f.st.Invite(owner)
		exclusiveOK(t, err)
		if v.Code != code || v.ShareCode != share {
			t.Fatalf("code %q, share %q, want %q and %q", v.Code, v.ShareCode, code, share)
		}
	}
	check("", "")
	code, err := f.st.CreateInvite(InviteInput{TenantID: owner, MaxUses: 1}, "platform")
	exclusiveOK(t, err)
	check(code, code)
	f.user("friend", code)
	check(code, "")
	exclusiveOK(t, f.st.UpdateInvite(code, InviteInput{}, false, "platform"))
	check(code, "")
	exclusiveOK(t, f.st.UpdateInvite(code, InviteInput{ExpiresAt: f.unix(day)}, true, "platform"))
	check(code, code)
	f.now = f.now.Add(day)
	check(code, "")
	replacement, err := f.st.CreateInvite(InviteInput{TenantID: owner}, "platform")
	exclusiveOK(t, err)
	check(replacement, replacement)
}

func TestShopInviteRules(t *testing.T) {
	f := newShop(t)
	code, err := f.st.CreateInvite(InviteInput{MaxUses: 1, ExpiresAt: f.unix(day)}, "platform")
	exclusiveOK(t, err)
	reg := func(name, pass, code string) error {
		_, _, err := f.st.Register(RegisterInput{Username: name, Password: pass, Invite: code})
		return err
	}
	for _, bad := range []string{"", "ABCDEFGHJK", "' OR 1=1"} {
		if err := reg("alice", "long enough secret", bad); !IsInviteError(err) {
			t.Fatal(bad, err)
		}
	}
	for _, pass := range []string{"short", "1234567890", "aaaaaaaaaaaa", "aliceliddell", "aliceliddell2024"} {
		if err := reg("aliceliddell", pass, code); !errors.Is(err, ErrInvalid) || IsInviteError(err) {
			t.Fatal(pass, err)
		}
	}
	exclusiveOK(t, reg("alice", "long enough secret", code))
	if err := reg("bob", "long enough secret", code); !IsInviteError(err) {
		t.Fatal("limit ignored", err)
	}
	exclusiveOK(t, f.st.UpdateInvite(code, InviteInput{ExpiresAt: f.unix(day)}, true, "platform"))
	if err := reg("Alice", "long enough secret", code); !errors.Is(err, ErrConflict) {
		t.Fatal("duplicate name", err)
	}
	var used int
	exclusiveOK(t, f.st.db.QueryRow(`SELECT used FROM invite_codes WHERE code=?`, code).Scan(&used))
	if used != 1 {
		t.Fatal("a failed signup used the code", used)
	}
	f.now = f.now.Add(2 * day)
	if err := reg("bob", "long enough secret", code); !IsInviteError(err) {
		t.Fatal("expired code accepted", err)
	}

	// A personal code comes with the first order that was paid with money.
	u := f.user("buyer", "")
	manual := f.product(Product{Effect: EffectManual, Price: 100})
	f.fund(u, 1000, 100)
	first := f.buy(u, manual, "")
	exclusiveOK(t, f.st.CompleteOrder(first.ID, "", "platform"))
	if v, _ := f.st.Invite(u); v.Code != "" {
		t.Fatal("a rebate-only order opened a code")
	}
	second := f.buy(u, manual, "")
	if v, _ := f.st.Invite(u); v.Code != "" {
		t.Fatal("code before completion")
	}
	exclusiveOK(t, f.st.CompleteOrder(second.ID, "", "platform"))
	v, _ := f.st.Invite(u)
	if len(v.Code) != 10 || v.MaxUses != 0 {
		t.Fatalf("%+v", v)
	}
	third := f.buy(u, manual, "")
	exclusiveOK(t, f.st.CompleteOrder(third.ID, "", "platform"))
	if again, _ := f.st.Invite(u); again.Code != v.Code {
		t.Fatal("code changed")
	}
}

func TestShopKindsExcludeEachOther(t *testing.T) {
	f := newShop(t)
	pool := f.pool("p", f.account("a", GrantShare))
	u := f.tenant("pooluser", TenantPoolInput{PoolID: pool})
	f.fund(u, 5000, 0)
	p := f.plus(1000)
	_, err := f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: 1000, Idem: "a"})
	wantCode(t, err, "kind_conflict")
	f.wallet(u, 5000, 0)
	f.setPools(u, "pooluser")
	o := f.buy(u, p, "")
	if o.Status != OrderQueued {
		t.Fatal(o.Status)
	}
	if err := f.st.UpdateTenant(u, TenantInput{Name: "pooluser", UserKind: UserKindPool, MaxDevices: 3}, "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal("left the queue by changing kind", err)
	}
	exclusiveOK(t, f.st.CancelOrder(o.ID, u, "tenant", ""))
	exclusiveOK(t, f.st.UpdateTenant(u, TenantInput{Name: "pooluser", UserKind: UserKindPool, MaxDevices: 3}, "platform"))
}

func TestShopDeletingASoldCard(t *testing.T) {
	for action, want := range map[string]string{"reissue": OrderAftersale, "refund": OrderRefunded, "none": OrderEnded} {
		t.Run(action, func(t *testing.T) {
			f := newShop(t)
			u := f.user("alice", "")
			f.device(u)
			f.fund(u, 2800, 0)
			card := f.readyCard("card", "plus").ID
			o := f.buy(u, f.plus(2800), "")
			f.now = f.now.Add(14 * day)
			p, err := f.st.PreviewAccountDeletion(card)
			exclusiveOK(t, err)
			if p.Order == nil || p.Order.ID != o.ID || f.order(o.ID).Status != OrderActive {
				t.Fatal("preview")
			}
			if _, err = f.st.ConfirmAccountDeletion(card, "platform", DeletionInput{ImpactVersion: p.ImpactVersion}); !errors.Is(err, ErrInvalid) {
				t.Fatal("deleted a sold card without a decision", err)
			}
			_, err = f.st.ConfirmAccountDeletion(card, "platform", DeletionInput{ImpactVersion: p.ImpactVersion, OrderAction: action})
			exclusiveOK(t, err)
			if got := f.order(o.ID); got.Status != want {
				t.Fatal(got.Status)
			}
			if action == "refund" {
				f.wallet(u, 1400, 0)
				return
			}
			f.wallet(u, 0, 0)
			f.now = f.now.Add(day)
			fresh := f.readyCard("fresh", "plus").ID
			exclusiveOK(t, f.st.DispatchShop())
			if got := f.order(o.ID); action == "reissue" && (got.CardID != fresh || got.ends != f.unix(14*day)) {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestTopupsCreditOnce(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	top := func(idem string) Topup {
		t.Helper()
		v, err := f.topup(u, 5000, idem)
		exclusiveOK(t, err)
		return v
	}
	a := top("a")
	if !IsTopupNo(a.No) || IsTopupNo(a.No[:18]) || top("a").No != a.No {
		t.Fatal(a.No)
	}
	pay := Payment{No: a.No, Provider: "zpay", ProviderNo: "Z1", Amount: 5000}
	wrong := pay
	wrong.Amount = 4999
	_, err := f.st.CreditTopup(wrong)
	wantCode(t, err, "payment_mismatch")
	f.wallet(u, 0, 0)
	var credited atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			ok, err := f.st.CreditTopup(pay)
			if err != nil {
				t.Error(err)
			}
			if ok {
				credited.Add(1)
			}
		})
	}
	wg.Wait()
	if credited.Load() != 1 {
		t.Fatal(credited.Load())
	}
	f.wallet(u, 5000, 0)
	pay.ProviderNo = "Z2"
	_, err = f.st.CreditTopup(pay)
	wantCode(t, err, "payment_mismatch")

	// The same payment never pays for two records.
	b := top("b")
	if _, err = f.st.CreditTopup(Payment{No: b.No, Provider: "zpay", ProviderNo: "Z1", Amount: 5000}); err == nil {
		t.Fatal("payment reused")
	}
	f.wallet(u, 5000, 0)

	// A payment after the time limit still counts.
	for _, at := range []time.Duration{time.Minute, 3 * time.Minute, 10 * time.Minute, 30 * time.Minute} {
		f.now = time.Unix(b.created, 0).Add(at)
		due, err := f.st.DueTopups(10)
		exclusiveOK(t, err)
		if !slices.ContainsFunc(due, func(v Topup) bool { return v.No == b.No }) {
			t.Fatal("not asked after", at)
		}
		exclusiveOK(t, f.st.TopupChecked(b, ""))
	}
	if v, _ := f.st.Topup(b.No, u); v.Status != TopupExpired {
		t.Fatal(v.Status)
	}
	if ok, err := f.st.CreditTopup(Payment{No: b.No, Provider: "zpay", ProviderNo: "Z3", Amount: 5000}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.wallet(u, 10000, 0)
	if _, err = f.st.Topup(b.No, f.user("bob", "")); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}

	// A refund needs the whole amount and holds it until the verdict.
	_, err = f.st.BeginTopupRefund(b.No, "付重复了", "platform")
	exclusiveOK(t, err)
	f.wallet(u, 5000, 0)
	exclusiveOK(t, f.st.FinishTopupRefund(b.No, false, "refused", "platform"))
	f.wallet(u, 10000, 0)
	f.fund(u, -6000, 0)
	_, err = f.st.BeginTopupRefund(b.No, "付重复了", "platform")
	wantCode(t, err, "already_spent")

	for i := range maxOpenTopups {
		top(fmt.Sprint("open", i))
	}
	_, err = f.topup(u, 5000, "more")
	wantCode(t, err, "too_many_topups")
}

func TestWalletLedgerIsFixed(t *testing.T) {
	f := newShop(t)
	u := f.user("alice", "")
	f.fund(u, 100, 0)
	for _, q := range []string{`UPDATE wallet_entries SET cash=1`, `DELETE FROM wallet_entries`, `UPDATE wallets SET cash=-1`} {
		if _, err := f.st.db.Exec(q); err == nil {
			t.Fatal("allowed", q)
		}
	}
	if _, err := f.st.AdjustWallet(u, -101, 0, "too much", "k", "platform"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	for range 2 {
		_, err := f.st.AdjustWallet(u, 50, 0, "again", "same", "platform")
		exclusiveOK(t, err)
	}
	f.wallet(u, 150, 0)
}

func (f *shopFixture) price(user, product string) (int64, bool) {
	f.t.Helper()
	list, err := f.st.ProductsFor(user)
	exclusiveOK(f.t, err)
	p := list[slices.IndexFunc(list, func(p Product) bool { return p.ID == product })]
	return p.Price, p.Special
}

func (f *shopFixture) group(name string, prices map[string]int64, members ...string) string {
	f.t.Helper()
	id, err := f.st.SavePriceGroup(PriceGroup{Name: name, Prices: prices}, "platform")
	exclusiveOK(f.t, err)
	if len(members) > 0 {
		n, err := f.st.AddGroupMembers(id, GroupMembers{IDs: members}, "platform")
		exclusiveOK(f.t, err)
		if n != int64(len(members)) {
			f.t.Fatal(n)
		}
	}
	return id
}

func TestPriceGroupsFixWhatMembersPay(t *testing.T) {
	f := newShop(t)
	old, fresh := f.user("old", ""), f.user("fresh", "")
	f.fund(old, 50000, 0)
	f.fund(fresh, 50000, 0)
	p := f.plus(12000)
	renew := f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 12000})
	g := f.group("老用户", map[string]int64{p.ID: 9000}, old)
	groups, err := f.st.PriceGroups()
	exclusiveOK(t, err)
	if len(groups) != 1 || groups[0].Members != 1 || !slices.Equal(groups[0].Missing, []string{renew.Name}) {
		t.Fatalf("%+v", groups)
	}
	_, err = f.st.SavePriceGroup(PriceGroup{ID: g, Version: 1, Name: "老用户", Prices: map[string]int64{p.ID: 9000, renew.ID: 8000}}, "platform")
	exclusiveOK(t, err)
	if groups, _ = f.st.PriceGroups(); groups[0].Missing != nil {
		t.Fatal(groups[0].Missing)
	}
	if v, special := f.price(old, p.ID); v != 9000 || !special {
		t.Fatal(v, special)
	}
	if v, special := f.price(fresh, p.ID); v != 12000 || special {
		t.Fatal(v, special)
	}
	// Naming another group's price buys nothing, in either direction.
	for u, price := range map[string]int64{fresh: 9000, old: 12000} {
		_, err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: price, Idem: "wrong"})
		wantCode(t, err, "price_changed")
	}
	f.readyCard("a", "plus")
	f.readyCard("b", "plus")
	p.Price = 9000
	a := f.buy(old, p, "")
	p.Price = 12000
	b := f.buy(fresh, p, "")
	if a.Cash != 9000 || a.GroupName != "老用户" || b.Cash != 12000 || b.GroupName != "" {
		t.Fatal(a.Cash, a.GroupName, b.Cash, b.GroupName)
	}
	list, _, err := f.st.Orders(old, "", 0, 5)
	exclusiveOK(t, err)
	if list[0].GroupName != "" {
		t.Fatal("group shown to the user")
	}
	renew.Price = 8000
	f.buy(old, renew, a.ID)
	f.wallet(old, 50000-17000, 0)

	// The normal price rises. Members still pay theirs, however long they pause.
	p.Price, p.Version = 20000, 1
	_, err = f.st.SaveProduct(p, false, "platform")
	exclusiveOK(t, err)
	f.now = f.now.Add(400 * day)
	if v, _ := f.price(old, p.ID); v != 9000 {
		t.Fatal(v)
	}
	if v, _ := f.price(fresh, p.ID); v != 20000 {
		t.Fatal(v)
	}
}

func TestPriceGroupSnapshotSurvivesRemoval(t *testing.T) {
	f := newShop(t)
	host := f.user("host", "")
	code, err := f.st.CreateInvite(InviteInput{TenantID: host}, "platform")
	exclusiveOK(t, err)
	u := f.user("alice", code)
	f.fund(u, 20000, 0)
	p := f.plus(12000)
	g := f.group("老用户", map[string]int64{p.ID: 5600}, u, host)
	f.readyCard("card", "plus")
	p.Price = 5600
	o := f.buy(u, p, "")
	n, err := f.st.RemoveGroupMembers(g, []string{u}, "platform")
	exclusiveOK(t, err)
	if v, special := f.price(u, p.ID); n != 1 || v != 12000 || special {
		t.Fatal(n, v, special)
	}
	f.now = f.now.Add(14 * day)
	exclusiveOK(t, f.st.ShopPass())
	f.wallet(host, 0, 560) // 10% of what was paid
	exclusiveOK(t, f.st.DeletePriceGroup(g, "platform"))
	q, err := f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	if q.Cash != 2800 {
		t.Fatal(q)
	}
	if got := f.order(o.ID); got.GroupName != "老用户" {
		t.Fatal("snapshot lost")
	}
}

func TestPriceGroupInvitations(t *testing.T) {
	f := newShop(t)
	p := f.plus(12000)
	host := f.user("host", "")
	g := f.group("老用户", map[string]int64{p.ID: 9000}, host)
	own, err := f.st.CreateInvite(InviteInput{TenantID: host}, "platform")
	exclusiveOK(t, err)
	if v, _ := f.price(f.user("friend", own), p.ID); v != 12000 {
		t.Fatal("a personal invitation passed the price on", v)
	}
	for _, bad := range []InviteInput{{PriceGroup: g}, {PriceGroup: g, MaxUses: 5}, {PriceGroup: g, ExpiresAt: f.unix(day)},
		{PriceGroup: g, MaxUses: 5, ExpiresAt: f.unix(day), TenantID: host}, {PriceGroup: "nope", MaxUses: 5, ExpiresAt: f.unix(day)}} {
		if _, err := f.st.CreateInvite(bad, "platform"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v %v", bad, err)
		}
	}
	good := InviteInput{PriceGroup: g, MaxUses: 5, ExpiresAt: f.unix(day)}
	code, err := f.st.CreateInvite(good, "platform")
	exclusiveOK(t, err)
	if v, _ := f.price(f.user("veteran", code), p.ID); v != 9000 {
		t.Fatal(v)
	}
	if err = f.st.UpdateInvite(own, good, true, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal("bound a personal code", err)
	}
	good.MaxUses = 0
	if err = f.st.UpdateInvite(code, good, true, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal("lifted the limit of a bound code", err)
	}
	wantCode(t, f.st.DeletePriceGroup(g, "platform"), "group_in_use")
	good.MaxUses = 5
	exclusiveOK(t, f.st.UpdateInvite(code, good, false, "platform"))
	exclusiveOK(t, f.st.DeletePriceGroup(g, "platform"))
}

func TestPriceGroupBulkAndKeepingOldPrices(t *testing.T) {
	f := newShop(t)
	p := f.plus(10000)
	other := f.product(Product{Name: "other", Effect: EffectManual, Price: 700})
	early := f.user("early", "")
	cut := f.unix(time.Hour)
	f.now = f.now.Add(2 * time.Hour)
	late, vip := f.user("late", ""), f.user("vip", "")
	special := f.group("VIP", map[string]int64{other.ID: 500}, vip)
	g := f.group("早期用户", map[string]int64{p.ID: 8000})
	n, err := f.st.AddGroupMembers(g, GroupMembers{RegisteredTo: cut}, "platform")
	exclusiveOK(t, err)
	if v, _ := f.price(early, p.ID); n != 1 || v != 8000 {
		t.Fatal(n, v)
	}
	if n, err = f.st.AddGroupMembers(g, GroupMembers{RegisteredFrom: 1}, "platform"); err != nil || n != 1 {
		t.Fatal("a selection by time moved a member of another group", n, err)
	}
	_, err = f.st.RemoveGroupMembers(g, []string{late}, "platform")
	exclusiveOK(t, err)
	for _, bad := range []GroupMembers{{}, {IDs: []string{late}, RegisteredTo: cut}, {RegisteredFrom: 9, RegisteredTo: 8}} {
		if _, err = f.st.AddGroupMembers(g, bad, "platform"); !errors.Is(err, ErrInvalid) {
			t.Fatal(bad, err)
		}
	}

	p.Price = 15000
	_, err = f.st.SaveProduct(p, true, "platform")
	exclusiveOK(t, err)
	newcomer := f.user("newcomer", "")
	for u, want := range map[string]int64{early: 8000, late: 10000, vip: 10000, newcomer: 15000} {
		if v, _ := f.price(u, p.ID); v != want {
			t.Fatal(u, v, want)
		}
	}
	if v, _ := f.price(vip, other.ID); v != 500 {
		t.Fatal("left the other group", v)
	}
	groups, err := f.st.PriceGroups()
	exclusiveOK(t, err)
	if len(groups) != 3 || groups[slices.IndexFunc(groups, func(g PriceGroup) bool { return g.ID == special })].Prices[p.ID] != 10000 {
		t.Fatalf("%+v", groups)
	}
	// A stale edit changes neither the price nor the groups.
	p.Price = 30000
	_, err = f.st.SaveProduct(p, true, "platform")
	wantCode(t, err, "product_changed")
	if again, _ := f.st.PriceGroups(); len(again) != 3 {
		t.Fatal("groups changed")
	}
}

func TestShopHelpRequest(t *testing.T) {
	f := newShop(t)
	u, other := f.user("asks", ""), f.user("other", "")
	f.fund(u, 50000, 0)
	f.readyCard("help1", "plus")
	f.readyCard("help2", "plus")
	p := f.plus(10000)
	o := f.buy(u, p, "")
	if err := f.st.RequestHelp(o.ID, other, "不是我的"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, bad := range []string{" ", strings.Repeat("长", 201)} {
		if err := f.st.RequestHelp(o.ID, u, bad); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
	exclusiveOK(t, f.st.RequestHelp(o.ID, u, "无法登录"))
	wantCode(t, f.st.RequestHelp(o.ID, u, "再次"), "help_open")
	if got := f.order(o.ID); got.Status != OrderActive || got.EndsAt != o.EndsAt || got.Help != "无法登录" {
		t.Fatal(got)
	}
	if v, err := f.st.ShopOverview(0); err != nil || v.Help != 1 {
		t.Fatal(v.Help, err)
	}
	exclusiveOK(t, f.st.AnswerHelp(o.ID, 1, "请重启客户端", "admin:a"))
	wantCode(t, f.st.AnswerHelp(o.ID, 1, "", "admin:a"), "help_closed")
	if got := f.order(o.ID); got.Help != "" || got.HelpReply != "请重启客户端" {
		t.Fatal(got)
	}
	// The end of the term does not hide who still waits for an answer.
	exclusiveOK(t, f.st.RequestHelp(o.ID, u, "快到期了"))
	// Another administrator still has the first request open.
	wantCode(t, f.st.AnswerHelp(o.ID, 1, "迟到的回复", "admin:b"), "help_closed")
	if got := f.order(o.ID); got.Help != "快到期了" || got.HelpNo != 2 || got.HelpReply != "" {
		t.Fatal(got)
	}
	_, err := f.st.db.Exec(`UPDATE shop_orders SET status='ended' WHERE id=?`, o.ID)
	exclusiveOK(t, err)
	if v, err := f.st.ShopOverview(0); err != nil || v.Help != 1 {
		t.Fatal(v.Help, err)
	}
	exclusiveOK(t, f.st.AnswerHelp(o.ID, 2, "", "admin:a"))
	_, err = f.st.db.Exec(`UPDATE shop_orders SET status='active' WHERE id=?`, o.ID)
	exclusiveOK(t, err)
	// A replacement settles the request by itself.
	exclusiveOK(t, f.st.RequestHelp(o.ID, u, "还是不行"))
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "admin:a"))
	exclusiveOK(t, f.st.DispatchShop())
	if got := f.order(o.ID); got.Help != "" || got.Status != OrderActive || got.CardID == o.CardID {
		t.Fatal(got)
	}
	open, _, err := f.st.Orders(u, OrderActive, 0, 1)
	if err != nil || len(open) != 1 || open[0].ID != o.ID {
		t.Fatal(open, err)
	}
	_, err = f.st.RefundOrder(o.ID, "", "admin:a")
	exclusiveOK(t, err)
	wantCode(t, f.st.RequestHelp(o.ID, u, "太晚"), "not_delivered")
}
