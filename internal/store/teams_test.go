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

func (f *shopFixture) teamAdmin() TeamAdmin {
	f.t.Helper()
	v, err := f.st.TeamAdmin()
	exclusiveOK(f.t, err)
	return v
}

func (f *shopFixture) openTeams(open int64) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.OpenTeams(open, f.teamAdmin().Version, "platform"))
}

func (f *shopFixture) offer(p Product, in TeamOfferInput) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.SaveTeamOffer(p.ID, in, f.teamAdmin().Version, "platform"))
}

// teams opens them to everybody, three at 90.00 instead of 100.00 within a day.
func (f *shopFixture) teams() Product {
	f.t.Helper()
	p := f.plus(10000)
	f.openTeams(FeatureOn)
	f.offer(p, TeamOfferInput{Active: true, Price: 9000, Need: 3, Hours: 24})
	return p
}

func teamBuy(p Product, price int64, code string) Checkout {
	return Checkout{Buy: &OrderRequest{ProductID: p.ID, Price: price, Team: &TeamClaim{Code: code}}}
}

func (f *shopFixture) tryTeam(user string, p Product, price int64, code string) (TeamView, error) {
	v, err := f.request(Buyer{Tenant: user}, teamBuy(p, price, code))
	if err != nil {
		return TeamView{}, err
	}
	return *v.Team, nil
}

// team starts one (without a code) or joins it, from the balance.
func (f *shopFixture) team(user string, p Product, code string) TeamView {
	f.t.Helper()
	v, err := f.tryTeam(user, p, 9000, code)
	exclusiveOK(f.t, err)
	return v
}

func (f *shopFixture) payTeam(user string, p Product, amount int64, code string) Topup {
	f.t.Helper()
	c := teamBuy(p, 9000, code)
	c.Amount = amount
	v, err := f.request(Buyer{Tenant: user}, c)
	exclusiveOK(f.t, err)
	return *v.Topup
}

func (f *shopFixture) rich(names ...string) (ids []string) {
	f.t.Helper()
	for _, n := range names {
		id := f.quickUser(n)
		f.fund(id, 9000, 1000)
		ids = append(ids, id)
	}
	return ids
}

func (f *shopFixture) teamIs(id, status string, people int) TeamRow {
	f.t.Helper()
	list, err := f.st.TeamList("", 0, 100)
	exclusiveOK(f.t, err)
	i := slices.IndexFunc(list, func(r TeamRow) bool { return r.ID == id })
	if i < 0 || list[i].Status != status || len(list[i].People) != people {
		f.t.Fatalf("%+v, want %s with %d", list, status, people)
	}
	return list[i]
}

// teamMoneySQL is in docs/shop/group-buy.md for release scripts. It only names tables
// that every server has.
const teamMoneySQL = `SELECT EXISTS(SELECT 1 FROM wallet_entries e WHERE e.kind='order' AND e.ref LIKE 'ord\_%' ESCAPE '\'
 AND NOT EXISTS(SELECT 1 FROM shop_orders o WHERE o.id=e.ref)
 AND NOT EXISTS(SELECT 1 FROM wallet_entries r WHERE r.tenant_id=e.tenant_id AND r.kind='order_refund' AND r.ref=e.ref))`

// teamBooks holds whatever has happened: places, money and orders belong together.
func (f *shopFixture) teamBooks() {
	f.t.Helper()
	for what, q := range map[string]string{
		"a place that was not paid once": `SELECT s.id FROM team_seats s WHERE (SELECT count(*) FROM wallet_entries e WHERE e.ref=s.id AND e.kind='order' AND e.tenant_id=s.tenant_id AND e.cash=-s.cash AND e.bonus=-s.bonus)<>1`,
		"a place whose money is not where it belongs": `SELECT s.id FROM team_seats s LEFT JOIN shop_orders o ON o.id=s.id
 WHERE (SELECT COALESCE(sum(e.cash),0) FROM wallet_entries e WHERE e.ref=s.id AND e.kind IN ('order','order_refund'))<>CASE s.status WHEN 'waiting' THEN -s.cash WHEN 'done' THEN o.refunded_cash-s.cash ELSE 0 END
 OR (SELECT COALESCE(sum(e.bonus),0) FROM wallet_entries e WHERE e.ref=s.id AND e.kind IN ('order','order_refund'))<>CASE s.status WHEN 'waiting' THEN -s.bonus WHEN 'done' THEN o.refunded_bonus-s.bonus ELSE 0 END`,
		"a place that was paid back twice":   `SELECT ref FROM wallet_entries WHERE kind='order_refund' AND ref IN (SELECT id FROM team_seats) GROUP BY ref HAVING count(*)>1`,
		"a team that is not full or empty":   `SELECT b.id FROM team_buys b WHERE (SELECT count(*) FROM team_seats s WHERE s.team_id=b.id AND s.status='done')<>CASE b.status WHEN 'done' THEN b.need ELSE 0 END`,
		"a place that waits for nothing":     `SELECT s.id FROM team_seats s JOIN team_buys b ON b.id=s.team_id WHERE s.status='waiting' AND b.status<>'waiting'`,
		"a full team that waits":             `SELECT b.id FROM team_buys b WHERE b.status='waiting' AND (SELECT count(*) FROM team_seats s WHERE s.team_id=b.id AND s.status='waiting') NOT BETWEEN 1 AND b.need-1`,
		"a place and its order do not fit":   `SELECT s.id FROM team_seats s JOIN team_buys b ON b.id=s.team_id LEFT JOIN shop_orders o ON o.id=s.id AND o.tenant_id=s.tenant_id AND o.cash=s.cash AND o.bonus=s.bonus AND o.name=b.name AND o.plan=b.plan AND o.days=b.days AND o.rebate_bp=b.rebate_bp WHERE (s.status='done')<>(o.id IS NOT NULL)`,
		"an order of a team without a place": `SELECT id FROM shop_orders WHERE idem LIKE 'team:%' AND id NOT IN (SELECT id FROM team_seats WHERE status='done')`,
		"a place at another price":           `SELECT s.id FROM team_seats s JOIN team_buys b ON b.id=s.team_id LEFT JOIN price_quotes q ON q.ref=s.id WHERE q.ref IS NULL OR q.pay<>s.cash+s.bonus OR q.pay<>b.price OR q.kind<>'team' OR q.kind_id<>b.id OR q.coupon_id<>''`,
		"more sold than there was":           `SELECT o.product_id FROM team_offers o WHERE o.total>0 AND (SELECT sum(b.need) FROM team_buys b WHERE b.product_id=o.product_id AND b.status<>'failed')>o.total`,
	} {
		ids, err := f.st.queryIDs(q)
		exclusiveOK(f.t, err)
		if len(ids) > 0 {
			f.t.Fatal(what, ids)
		}
	}
	var asked, waits bool
	exclusiveOK(f.t, f.st.db.QueryRow(teamMoneySQL).Scan(&asked))
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM team_seats WHERE status='waiting')`).Scan(&waits))
	if asked != waits {
		f.t.Fatal("the question of the release scripts", asked, waits)
	}
	bad, err := f.st.WalletMismatches()
	exclusiveOK(f.t, err)
	if len(bad) > 0 {
		f.t.Fatal("ledger mismatch", bad)
	}
}

func TestTeamFillsUp(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	boss := f.quickUser("boss")
	alice := f.friend(boss, "alice")
	f.fund(alice, 9000, 1000)
	others := f.rich("bob", "carol")
	f.readyCard("one", "plus")
	f.readyCard("two", "plus")

	shop, err := f.st.Shop(alice)
	exclusiveOK(t, err)
	if d := shop.Products[0].Team; d == nil || *d != (TeamDeal{Price: 9000, Need: 3, Hours: 24, Base: 10000, BaseName: "普通价"}) || shop.Products[0].Price != 10000 {
		t.Fatalf("%+v", d)
	}
	v := f.team(alice, p, "")
	if v.Status != TeamWaiting || !v.In || !v.Started || len(v.People) != 1 || !v.People[0].Me || v.People[0].Name != "alice" || len(v.Code) != 12 || v.EndsAt != FormatTime(f.unix(24*time.Hour)) || v.Order != "" {
		t.Fatalf("%+v", v)
	}
	f.wallet(alice, 1000, 0)
	f.orders(alice, 0)
	f.spent(alice, 0, 0)
	f.teamBooks()
	if shop, _ = f.st.Shop(alice); len(shop.Teams) != 1 || !shop.HasTeams || shop.LastOrder != "" {
		t.Fatalf("%+v", shop.Teams)
	}

	// The one who has it cannot join twice, not even in a team of their own.
	_, err = f.tryTeam(alice, p, 9000, v.Code)
	wantCode(t, err, "team_mine")
	_, err = f.tryTeam(alice, p, 9000, "")
	wantCode(t, err, "team_mine")
	_, err = f.tryTeam(others[0], p, 9000, "AAAAAAAAAAAA")
	wantCode(t, err, "team_invalid")
	_, err = f.tryTeam(others[0], p, 8000, v.Code)
	wantCode(t, err, "price_changed")

	look, err := f.st.LookTeam(others[0], strings.ToLower(v.Code))
	exclusiveOK(t, err)
	if look.In || look.Own != 10000 || look.Deal == nil || look.Deal.Price != 9000 || look.People[0] != (TeamPerson{Name: "a"}) || look.Order != "" || look.At != "" {
		t.Fatalf("%+v", look)
	}
	cover, err := f.st.LookTeam("", v.Code)
	exclusiveOK(t, err)
	if cover.ID != "" || cover.List != 10000 || cover.Own != 0 || cover.Deal != nil || cover.People[0].Name != "a" || cover.In {
		t.Fatalf("%+v", cover)
	}

	f.team(others[0], p, v.Code)
	f.orders(others[0], 0)
	last := f.team(others[1], p, v.Code)
	if last.Status != TeamDone || len(last.People) != 3 || last.Order == "" {
		t.Fatalf("%+v", last)
	}
	f.teamBooks()
	f.dispatch()
	// Two cards: whoever has paid first gets one, the third waits like everybody.
	for i, u := range append([]string{alice}, others...) {
		o := f.orders(u, 1)[0]
		want := OrderActive
		if i == 2 {
			want = OrderQueued
		}
		if o.Status != want || o.Cash+o.Bonus != 9000 || o.Bonus != 1000 {
			t.Fatalf("%d %+v", i, o)
		}
	}
	f.spent(alice, 8000, 0)
	if list, err := f.st.queryIDs(`SELECT tenant_id||' '||amount FROM rebates`); err != nil || len(list) != 1 || list[0] != boss+" 800" {
		t.Fatal(list, err)
	}
	_, err = f.st.LookTeam(boss, v.Code)
	exclusiveOK(t, err)
	_, err = f.tryTeam(f.rich("dave")[0], p, 9000, v.Code)
	wantCode(t, err, "team_full")
	// What becomes of one order does not matter to the others.
	third := f.orders(others[1], 1)[0]
	exclusiveOK(t, f.st.CancelOrder(third.ID, others[1], "tenant:"+others[1], ""))
	f.wallet(others[1], 9000, 1000)
	f.teamIs(v.ID, TeamDone, 3)
	f.teamBooks()
	wantCode(t, f.st.LeaveTeam(v.ID, alice), "team_done")
	wantCode(t, f.st.EndTeam(v.ID, "platform"), "team_done")
}

func TestTeamThatDoesNotFillUp(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob", "carol")
	v := f.team(u[0], p, "")
	f.team(u[1], p, v.Code)
	f.now = f.now.Add(24*time.Hour - time.Second)
	exclusiveOK(t, f.st.SettleTeams())
	f.teamIs(v.ID, TeamWaiting, 2)
	f.now = f.now.Add(time.Second)
	_, err := f.tryTeam(u[2], p, 9000, v.Code)
	wantCode(t, err, "team_over")
	exclusiveOK(t, f.st.SettleTeams())
	exclusiveOK(t, f.st.SettleTeams())
	if r := f.teamIs(v.ID, TeamFailed, 2); r.Reason != teamLate || r.Paid != 18000 {
		t.Fatalf("%+v", r)
	}
	for _, id := range u[:2] {
		f.wallet(id, 9000, 1000) // both balances as they were
		f.orders(id, 0)
	}
	f.teamBooks()
	exclusiveOK(t, f.st.LeaveTeam(v.ID, u[0]))
	exclusiveOK(t, f.st.EndTeam(v.ID, "platform"))
	f.wallet(u[0], 9000, 1000)
	if list, _ := f.st.Teams(u[1]); len(list) != 1 || list[0].Status != TeamFailed || !list[0].In || list[0].Started {
		t.Fatalf("%+v", list)
	}
	// And again.
	if next := f.team(u[0], p, ""); next.ID == v.ID {
		t.Fatal("the same team")
	}
	f.teamBooks()
}

func TestLeavingATeam(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob", "carol", "dave")
	v := f.team(u[0], p, "")
	f.team(u[1], p, v.Code)
	if err := f.st.LeaveTeam(v.ID, u[2]); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for range 2 {
		exclusiveOK(t, f.st.LeaveTeam(v.ID, u[0]))
	}
	f.wallet(u[0], 9000, 1000)
	f.teamIs(v.ID, TeamWaiting, 1)
	f.teamBooks()
	if list, _ := f.st.Teams(u[0]); !list[0].Left || list[0].In || list[0].Status != TeamWaiting {
		t.Fatalf("%+v", list)
	}
	// They may come back. The others never lost their place.
	f.team(u[0], p, v.Code)
	f.team(u[2], p, v.Code)
	f.teamIs(v.ID, TeamDone, 3)
	f.teamBooks()
	if list, _ := f.st.Teams(u[0]); list[0].Status != TeamDone || !list[0].In || list[0].Order == "" {
		t.Fatalf("%+v", list)
	}

	w := f.team(u[3], p, "")
	exclusiveOK(t, f.st.LeaveTeam(w.ID, u[3]))
	if r := f.teamIs(w.ID, TeamFailed, 0); r.Reason != teamLeft {
		t.Fatalf("%+v", r)
	}
	f.teamBooks()
}

func TestAdministratorEndsATeam(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob")
	v := f.team(u[0], p, "")
	f.team(u[1], p, v.Code)
	exclusiveOK(t, f.st.EndTeam(v.ID, "platform"))
	f.teamIs(v.ID, TeamFailed, 2)
	f.wallet(u[0], 9000, 1000)
	f.wallet(u[1], 9000, 1000)
	f.teamBooks()
	if list, _ := f.st.Teams(u[0]); !list[0].Ended {
		t.Fatalf("%+v", list)
	}
}

// What was agreed when a team was started holds for everybody in it.
func TestTeamKeepsItsTerms(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	f.levelPrices(p, 8500, 0, 0, 0)
	u := f.rich("alice", "bob", "carol", "dave")
	v := f.team(u[0], p, "")
	f.offer(p, TeamOfferInput{Active: true, Price: 8800, Need: 2, Hours: 1})
	f.levelPrices(p, 9500, 0, 0, 0)
	f.team(u[1], p, v.Code) // still 90.00, below the new floor
	f.openTeams(FeatureOff)
	f.discontinue(p)
	if look, err := f.st.LookTeam(u[2], v.Code); err != nil || look.Deal == nil || look.Deal.Price != 9000 || look.Own != 0 {
		t.Fatalf("%+v %v", look, err)
	}
	if !f.kept(p) {
		t.Fatal("the product is gone, with a team that waits for it")
	}
	f.team(u[2], p, v.Code)
	f.teamIs(v.ID, TeamDone, 3)
	f.teamBooks()
	for _, id := range u[:3] {
		if o := f.orders(id, 1)[0]; o.Cash+o.Bonus != 9000 || o.Name != p.Name {
			t.Fatalf("%+v", o)
		}
	}
	_, err := f.tryTeam(u[3], p, 8800, "")
	if !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestWhoCanStartATeam(t *testing.T) {
	f := newShop(t)
	p := f.plus(10000)
	u := f.rich("alice", "bob", "carol")
	in := TeamOfferInput{Active: true, Price: 9000, Need: 3, Hours: 24}
	refused := func(code string) {
		t.Helper()
		_, err := f.tryTeam(u[0], p, 9000, "")
		wantCode(t, err, code)
		if shop, _ := f.st.Shop(u[0]); shop.Products[0].Team != nil {
			t.Fatal("offered")
		}
		f.wallet(u[0], 9000, 1000)
	}
	refused("teams_closed")
	f.openTeams(FeatureInsiders)
	f.offer(p, in)
	refused("teams_closed")
	f.openTeams(FeatureOn)
	in.Active = false
	f.offer(p, in)
	refused("team_gone")
	in.Active = true

	for _, bad := range []TeamOfferInput{{Price: 10000, Need: 3, Hours: 24}, {Price: 0, Need: 3, Hours: 24}, {Price: 9000, Need: 1, Hours: 24}, {Price: 9000, Need: 11, Hours: 24}, {Price: 9000, Need: 3, Hours: 73}, {Price: 9000, Need: 3, Hours: 24, Total: 2}} {
		if err := f.st.SaveTeamOffer(p.ID, bad, f.teamAdmin().Version, "platform"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v %v", bad, err)
		}
	}
	f.levelPrices(p, 9100, 0, 0, 0)
	if err := f.st.SaveTeamOffer(p.ID, in, f.teamAdmin().Version, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	f.levelPrices(p, 0, 0, 0, 0)
	wantCode(t, f.st.SaveTeamOffer(p.ID, in, f.teamAdmin().Version-1, "platform"), "teams_changed")

	// Four can be sold, so only one team of three.
	in.Total = 4
	f.offer(p, in)
	v := f.team(u[0], p, "")
	_, err := f.tryTeam(u[1], p, 9000, "")
	wantCode(t, err, "team_gone")
	if a := f.teamAdmin(); a.Offers[0].Held != 3 || a.Offers[0].Sold != 0 || a.Waiting != 1 {
		t.Fatalf("%+v", a)
	}
	exclusiveOK(t, f.st.LeaveTeam(v.ID, u[0]))
	f.team(u[1], p, "") // the places are free again
	f.teamBooks()

	// Not for less than what it costs them anyway, and nobody else hears of it.
	f.group("old", map[string]int64{p.ID: 8000}, u[2])
	in.Total = 0
	f.offer(p, in)
	_, err = f.tryTeam(u[2], p, 9000, "")
	wantCode(t, err, "team_no_use")
	list, _ := f.st.Teams(u[1])
	look, err := f.st.LookTeam(u[2], list[0].Code)
	if err != nil || look.Deal != nil || look.Own != 8000 || look.List != 0 {
		t.Fatalf("%+v %v", look, err)
	}
	_, err = f.tryTeam(u[2], p, 9000, list[0].Code)
	wantCode(t, err, "team_no_use")
	f.group("higher", map[string]int64{p.ID: 9500}, u[0])
	if shop, _ := f.st.Shop(u[0]); *shop.Products[0].Team != (TeamDeal{Price: 9000, Need: 3, Hours: 24, Base: 9500, BaseName: "原价"}) {
		t.Fatalf("%+v", shop.Products[0].Team)
	}
	// Computers, coupons, renewals and gift codes have nothing to do with teams.
	c := teamBuy(p, 9000, "")
	c.Buy.Coupon = "x"
	_, err = f.request(Buyer{Tenant: u[0]}, c)
	wantCode(t, err, "offer_conflict")
	renew := f.renewal(9000)
	_, err = f.tryTeam(u[0], renew, 8000, "")
	wantCode(t, err, "team_gone")
	wantCode(t, f.st.SaveTeamOffer(renew.ID, in, f.teamAdmin().Version, "platform"), "team_gone")
}

func TestTeamPrices(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob", "carol")
	f.openLevels(FeatureOn)
	f.levelPrices(p, 0, 9700, 9400, 9000)
	for rank, want := range []bool{true, true, true, false} {
		f.give(u[0], rank)
		shop, err := f.st.Shop(u[0])
		exclusiveOK(t, err)
		d := shop.Products[0].Team
		if (d != nil) != want || d != nil && (d.Price != 9000 || d.Base != 10000 || d.BaseName != "普通价") {
			t.Fatalf("rank %d %+v", rank, d)
		}
	}
	// The group pays more than the normal price, and must not learn that.
	f.group("dear", map[string]int64{p.ID: 12000}, u[1])
	if shop, _ := f.st.Shop(u[1]); *shop.Products[0].Team != (TeamDeal{Price: 9000, Need: 3, Hours: 24}) {
		t.Fatalf("%+v", shop.Products[0].Team)
	}
	for name, c := range map[string]struct {
		p Product
		o offer
	}{"coupon": {p, offer{team: &teamOffer{price: 1}, coupon: &couponOffer{amount: 1}}}, "gift": {p, offer{team: &teamOffer{price: 1}, gift: true}}, "renewal": {f.renewal(100), offer{team: &teamOffer{price: 1}}}} {
		if _, err := (pricing{}).quote(c.p, c.o); DenialCode(err) != "offer_conflict" {
			t.Fatal(name, err)
		}
	}
}

func TestPayingForATeam(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("rich")
	poor := []string{f.quickUser("alice"), f.quickUser("bob"), f.quickUser("carol"), f.quickUser("dave")}
	top := f.payTeam(poor[0], p, 9000, "")
	if q := f.purchase(top); q.Team != TeamNew || q.Price != 9000 {
		t.Fatalf("%+v", q)
	}
	f.teamBooks()
	if list, _ := f.st.Teams(poor[0]); len(list) != 0 {
		t.Fatal("there before it is paid")
	}
	// The same again is the same payment.
	if again := f.payTeam(poor[0], p, 9000, ""); again.No != top.No {
		t.Fatal(again.No, top.No)
	}
	f.arrive(top)
	exclusiveOK(t, f.st.SettlePurchases())
	list, err := f.st.Teams(poor[0])
	exclusiveOK(t, err)
	if q := f.purchase(top); len(list) != 1 || q.Status != PurchasePlaced || q.Team != list[0].Code {
		t.Fatalf("%+v %+v", list, q)
	}
	f.wallet(poor[0], 0, 0)
	code := list[0].Code

	// Two go to pay for the last place. The money of the slower one stays.
	f.team(u[0], p, code)
	a, b := f.payTeam(poor[1], p, 9000, code), f.payTeam(poor[2], p, 9000, code)
	f.arrive(b)
	f.arrive(a)
	f.wallet(poor[1], 9000, 0)
	f.wallet(poor[2], 0, 0)
	if q := f.purchase(a); q.Status != PurchaseFailed || q.Reason != "这个团已经满了" || q.Team != code {
		t.Fatalf("%+v", q)
	}
	f.orders(poor[1], 0)
	f.orders(poor[2], 1)
	f.teamBooks()

	// A payment for the product alone gives way to one for a team, and the other way.
	alone, err := f.payFor(poor[3], p, "", 10000)
	exclusiveOK(t, err)
	team := f.payTeam(poor[3], p, 9000, "")
	if q := f.purchase(alone); q.Status != PurchaseFailed {
		t.Fatalf("%+v", q)
	}
	f.arrive(alone)
	f.orders(poor[3], 0)
	f.arrive(team)
	f.wallet(poor[3], 10000, 0)
	f.teamBooks()
}

func TestPaymentAroundTheEndOfATeam(t *testing.T) {
	for name, c := range map[string]struct {
		paid, settled time.Duration // after the end
		in            bool
	}{"in time": {5 * time.Minute, 0, true}, "too late": {11 * time.Minute, 11 * time.Minute, false}, "never": {0, 11 * time.Minute, false}} {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			p := f.teams()
			u := f.rich("alice", "bob")
			poor := f.quickUser("carol")
			v := f.team(u[0], p, "")
			f.team(u[1], p, v.Code)
			end := f.now.Add(24 * time.Hour)
			f.now = end.Add(-time.Second)
			top := f.payTeam(poor, p, 9000, v.Code)
			f.now = end
			exclusiveOK(t, f.st.SettleTeams())
			f.teamIs(v.ID, TeamWaiting, 2) // for that payment
			if list, _ := f.st.Teams(u[0]); !list[0].Closing {
				t.Fatal("not closing")
			}
			_, err := f.request(Buyer{Tenant: f.rich("late")[0]}, teamBuy(p, 9000, v.Code))
			wantCode(t, err, "team_over")
			if c.settled > 0 {
				f.now = end.Add(c.settled)
				exclusiveOK(t, f.st.SettleTeams())
				f.teamIs(v.ID, TeamFailed, 2)
			}
			if c.paid > 0 {
				f.now = end.Add(c.paid)
				f.arrive(top)
			}
			if c.in {
				f.teamIs(v.ID, TeamDone, 3)
				f.wallet(poor, 0, 0)
			} else if c.paid > 0 {
				f.wallet(poor, 9000, 0)
			}
			f.teamBooks()
		})
	}
}

// A page that was opened long ago and never paid keeps no team from ending.
func TestOldPaymentDoesNotHoldATeam(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	v := f.team(f.rich("alice")[0], p, "")
	f.payTeam(f.quickUser("bob"), p, 9000, v.Code)
	f.now = f.now.Add(24 * time.Hour)
	exclusiveOK(t, f.st.SettleTeams())
	f.teamIs(v.ID, TeamFailed, 1)
	f.teamBooks()
}

func TestTeamPaymentKeepsWhatWasAgreed(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*shopFixture, Product)
		reason string
	}{
		"nothing": {func(*shopFixture, Product) {}, ""},
		"dearer team": {func(f *shopFixture, p Product) {
			f.offer(p, TeamOfferInput{Active: true, Price: 9500, Need: 5, Hours: 2})
		}, ""},
		"higher floor":   {func(f *shopFixture, p Product) { f.levelPrices(p, 9500, 0, 0, 0) }, ""},
		"dearer product": {func(f *shopFixture, p Product) { f.reprice(p, 11000) }, ""},
		"cheap product":  {func(f *shopFixture, p Product) { f.reprice(p, 8000) }, "你的价格更低，请直接购买"},
		"no team":        {func(f *shopFixture, p Product) { f.offer(p, TeamOfferInput{Price: 9000, Need: 3, Hours: 24}) }, "这件商品现在不能拼团"},
		"closed":         {func(f *shopFixture, p Product) { f.openTeams(FeatureOff) }, "拼团还没有开放"},
		"deleted":        {func(f *shopFixture, p Product) { f.discontinue(p) }, "商品不存在或已下架"},
		"another plan":   {func(f *shopFixture, p Product) { f.turnIntoPro(p) }, "商品有变动，请重新选择"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			p := f.teams()
			u := f.quickUser("alice")
			top := f.payTeam(u, p, 9000, "")
			c.change(f, p)
			f.arrive(top)
			q := f.purchase(top)
			if q.Reason != c.reason || (q.Status == PurchasePlaced) != (c.reason == "") {
				t.Fatalf("%+v", q)
			}
			if c.reason != "" {
				f.wallet(u, 9000, 0)
			} else if list, _ := f.st.Teams(u); list[0].Code != q.Team {
				t.Fatalf("%+v", list)
			} else if r := f.teamIs(list[0].ID, TeamWaiting, 1); r.Need != 3 || r.EndsAt != FormatTime(f.unix(24*time.Hour)) || r.Paid != 9000 {
				t.Fatalf("%+v", r)
			}
			f.teamBooks()
		})
	}
}

func TestTeamWhileTheShopIsClosed(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob")
	v := f.team(u[0], p, "")
	w := f.team(u[1], p, "")
	poor := f.quickUser("carol")
	f.now = f.now.Add(24*time.Hour - time.Minute)
	top := f.payTeam(poor, p, 9000, v.Code)
	pause := func(on bool) {
		t.Helper()
		set, err := f.st.ShopSettings()
		exclusiveOK(t, err)
		set.Paused = on
		exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
	}
	pause(true)
	_, err := f.tryTeam(f.rich("dave")[0], p, 9000, v.Code)
	wantCode(t, err, "shop_paused")
	exclusiveOK(t, f.st.LeaveTeam(w.ID, u[1])) // the money can always go back
	f.now = f.now.Add(20 * time.Minute)
	exclusiveOK(t, f.st.SettleTeams())
	f.arrive(top)
	f.teamIs(v.ID, TeamWaiting, 1)
	pause(false)
	if r := f.teamIs(v.ID, TeamWaiting, 1); r.EndsAt != FormatTime(f.unix(30*time.Minute)) {
		t.Fatalf("%+v", r)
	}
	exclusiveOK(t, f.st.SettlePurchases())
	exclusiveOK(t, f.st.SettleTeams())
	f.teamIs(v.ID, TeamWaiting, 2)
	f.teamBooks()
}

func TestTeamWithSomebodyWhoIsGone(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob", "carol", "dave", "erin")
	v := f.team(u[0], p, "")
	f.team(u[1], p, v.Code)
	f.setStatus(u[0], "suspended")
	if got := f.team(u[2], p, v.Code); got.Status != TeamWaiting || len(got.People) != 2 {
		t.Fatalf("%+v", got)
	}
	f.wallet(u[0], 9000, 1000)
	f.teamBooks()
	f.team(u[3], p, v.Code)
	f.teamIs(v.ID, TeamDone, 3)
	f.teamBooks()
	_, err := f.tryTeam(u[0], p, 9000, "")
	if DenialCode(err) != "account_suspended" {
		t.Fatal(err)
	}
}

func TestTeamStockAndLimits(t *testing.T) {
	f := newShop(t)
	f.openTeams(FeatureOn)
	p := f.product(Product{Effect: EffectExclusive, Plan: "plus", Price: 10000, MaxPerUser: 1})
	f.offer(p, TeamOfferInput{Active: true, Price: 9000, Need: 2, Hours: 24})
	u := f.rich("alice", "bob")
	_, err := f.tryTeam(u[0], p, 9000, "")
	wantCode(t, err, "sold_out")
	if shop, _ := f.st.Shop(u[0]); shop.Products[0].Team != nil {
		t.Fatal("offered without stock")
	}
	f.readyCard("one", "plus")
	v := f.team(u[0], p, "")
	f.fund(u[0], 10000, 0)
	// A place counts like an order, and holds no card.
	_, err = f.st.PlaceOrder(u[0], OrderRequest{ProductID: p.ID, Price: 10000, Idem: "more"})
	wantCode(t, err, "limit_reached")
	f.team(u[1], p, v.Code)
	f.dispatch()
	if f.orders(u[0], 1)[0].Status != OrderActive || f.orders(u[1], 1)[0].Status != OrderQueued {
		t.Fatal("not in the order in which they paid")
	}
	_, err = f.tryTeam(u[0], p, 9000, "")
	wantCode(t, err, "limit_reached")
	f.teamBooks()
}

func TestRegisteringWithATeam(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	f.openCoupons(FeatureOn)
	alice := f.rich("alice")[0]
	v := f.team(alice, p, "")
	sign := func(name string) (string, error) {
		id, _, err := f.st.Register(RegisterInput{Username: name, Password: "correct horse " + name, Team: v.Code})
		return id, err
	}
	invited := func(id string) (by, code string) {
		t.Helper()
		exclusiveOK(t, f.st.db.QueryRow(`SELECT invited_by,invite_code FROM tenants WHERE id=?`, id).Scan(&by, &code))
		return by, code
	}
	bob, err := sign("bob")
	exclusiveOK(t, err)
	if by, code := invited(bob); by != alice || code != "" {
		t.Fatal(by, code)
	}
	if list, _ := f.st.Teams(bob); len(list) != 0 {
		t.Fatal("nobody joins without paying")
	}
	if c, err := couponsOf(f.st.db, bob); err != nil || len(c) == 0 && len(f.couponAdmin().Kinds) > 0 && slices.ContainsFunc(f.couponAdmin().Kinds, func(k CouponKind) bool { return k.Way == "signup" && k.Active }) {
		t.Fatal("no coupon for a new user", err)
	}
	_, err = sign("bob")
	wantCode(t, err, "username_taken")
	// With a code of their own, it counts for that.
	mine, err := f.st.CreateInvite(InviteInput{TenantID: alice, MaxUses: 1}, "platform")
	exclusiveOK(t, err)
	carol, err := sign("carol")
	exclusiveOK(t, err)
	if by, code := invited(carol); by != alice || code != mine {
		t.Fatal(by, code)
	}
	_, err = sign("dave")
	wantCode(t, err, "team_no_signup")
	exclusiveOK(t, f.st.UpdateInvite(mine, InviteInput{}, true, "platform"))
	for i := range teamSignups - 2 {
		_, err = sign(fmt.Sprint("many", i))
		exclusiveOK(t, err)
	}
	_, err = sign("toomany")
	wantCode(t, err, "team_no_signup")
	if r := f.teamIs(v.ID, TeamWaiting, 1); r.Signups != teamSignups {
		t.Fatalf("%+v", r)
	}
	exclusiveOK(t, f.st.EndTeam(v.ID, "platform"))
	_, err = sign("late")
	wantCode(t, err, "team_over")
	_, _, err = f.st.Register(RegisterInput{Username: "wrong", Password: "correct horse", Team: "ABC"})
	if !IsInviteError(err) {
		t.Fatal(err)
	}

	// Whoever is stopped from inviting cannot do it like this either.
	erin := f.rich("erin")[0]
	theirs, err := f.st.CreateInvite(InviteInput{TenantID: erin}, "platform")
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.UpdateInvite(theirs, InviteInput{}, false, "platform"))
	v = f.team(erin, p, "")
	_, err = sign("frank")
	wantCode(t, err, "team_no_signup")
}

// Rewards for inviting count what was paid, and nothing before it is delivered.
func TestTeamAndInviteRewards(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	f.openGoal(FeatureOn)
	alice := f.quickUser("alice")
	f.fund(alice, 9000, 0)
	bob, carol := f.friend(alice, "bob"), f.friend(alice, "carol")
	f.fund(bob, 9000, 0)
	f.fund(carol, 9000, 0)
	v := f.team(alice, p, "")
	f.team(bob, p, v.Code)
	f.now = f.now.Add(8 * day)
	f.pass()
	f.invited(alice, 0)
	f.now = f.now.Add(-8 * day)
	f.team(carol, p, v.Code)
	for i := range 3 {
		f.readyCard(fmt.Sprint("card", i), "plus")
	}
	f.dispatch()
	f.now = f.now.Add(8 * day)
	f.pass()
	f.invited(alice, 2, 1)
	f.teamBooks()
}

func TestManyJoinATeam(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	var names []string
	for i := range 20 {
		names = append(names, fmt.Sprint("u", i))
	}
	u := f.rich(append(names, "alice", "bob")...)
	v := f.team(u[20], p, "")
	f.team(u[21], p, v.Code)
	var wg sync.WaitGroup
	results := make([]error, 20)
	for i := range results {
		wg.Go(func() { _, results[i] = f.tryTeam(u[i], p, 9000, v.Code) })
	}
	wg.Go(func() { _ = f.st.DispatchShop() })
	wg.Wait()
	in := 0
	for _, err := range results {
		if err == nil {
			in++
		} else {
			wantCode(t, err, "team_full")
		}
	}
	if in != 1 {
		t.Fatal(in, "got the last place")
	}
	f.teamIs(v.ID, TeamDone, 3)
	f.teamBooks()
}

// Everything that can end a place at the same time. One of them wins.
func TestTeamEndsOnce(t *testing.T) {
	for round := range 12 {
		f := newShop(t)
		p := f.teams()
		u := f.rich("alice", "bob", "carol")
		v := f.team(u[0], p, "")
		f.team(u[1], p, v.Code)
		var poor Topup
		if round%2 == 0 {
			f.now = f.now.Add(24*time.Hour - time.Second)
			poor = f.payTeam(f.quickUser("dave"), p, 9000, v.Code)
			f.now = f.now.Add(11 * time.Minute)
		}
		var wg sync.WaitGroup
		for _, do := range []func(){
			func() { _, _ = f.tryTeam(u[2], p, 9000, v.Code) },
			func() { _ = f.st.LeaveTeam(v.ID, u[1]) },
			func() { _ = f.st.SettleTeams() },
			func() {
				if round%3 == 0 {
					_ = f.st.EndTeam(v.ID, "platform")
				}
			},
			func() {
				if poor.No != "" {
					_, _ = f.st.CreditTopup(Payment{No: poor.No, Provider: "zpay", ProviderNo: "Z", Amount: poor.Amount})
				}
			},
		} {
			wg.Go(do)
		}
		wg.Wait()
		f.teamBooks()
	}
}

func TestTeamAskedTwice(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob")
	c := teamBuy(p, 9000, "")
	c.Idem = newIdem()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if v, err := f.st.Checkout(Buyer{Tenant: u[0]}, "zpay", c); err != nil || v.Team == nil {
				t.Error(v, err)
			}
		})
	}
	wg.Wait()
	f.wallet(u[0], 1000, 0)
	list, _ := f.st.Teams(u[0])
	if len(list) != 1 {
		t.Fatal(len(list))
	}
	// The same number for something else.
	other := teamBuy(p, 9000, list[0].Code)
	other.Idem = c.Idem
	_, err := f.st.Checkout(Buyer{Tenant: u[0]}, "zpay", other)
	wantCode(t, err, "order_reused")
	if v, err := f.st.CloseRequest(Buyer{Tenant: u[0]}, c.Idem); err != nil || v.Team == nil || v.Team.ID != list[0].ID {
		t.Fatal(v, err)
	}
	f.teamBooks()
}

// Nothing about the shop changes while teams are closed.
func TestShopWithoutTeams(t *testing.T) {
	f := newShop(t)
	p := f.plus(10000)
	f.offer(p, TeamOfferInput{Active: true, Price: 9000, Need: 3, Hours: 24})
	u := f.rich("alice")[0]
	shop, err := f.st.Shop(u)
	exclusiveOK(t, err)
	if shop.HasTeams || shop.Teams != nil || shop.Products[0].Team != nil {
		t.Fatalf("%+v", shop)
	}
	client, err := f.st.ClientShop(u)
	exclusiveOK(t, err)
	if client.Products[0].Team != nil {
		t.Fatal("clients do not know about teams")
	}
	top, err := f.payFor(f.quickUser("bob"), p, "", 10000)
	exclusiveOK(t, err)
	if q := f.purchase(top); q.Team != "" {
		t.Fatalf("%+v", q)
	}
	exclusiveOK(t, f.st.SettleTeams())
	f.buy(u, p, "")
	f.teamBooks()
}
