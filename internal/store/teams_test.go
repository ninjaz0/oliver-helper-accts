package store

import (
	"database/sql"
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

// teamBuy is by somebody who has just seen the offer.
func (f *shopFixture) teamBuy(p Product, price int64, code string) Checkout {
	f.t.Helper()
	claim := &TeamClaim{Code: code}
	if code == "" {
		claim.Offer = f.offerVersion(p)
	}
	return Checkout{Buy: &OrderRequest{ProductID: p.ID, Price: price, Team: claim}}
}

func (f *shopFixture) offerVersion(p Product) int64 {
	f.t.Helper()
	sale, err := teamSaleTx(f.st.db, p.ID)
	if !errors.Is(err, errTeamGone) {
		exclusiveOK(f.t, err)
	}
	return sale.version
}

// leave gives up the place that the user has now.
func (f *shopFixture) leave(id, user string) error {
	f.t.Helper()
	return f.st.LeaveTeam(id, f.place(id, user), user)
}

func (f *shopFixture) place(id, user string) string {
	f.t.Helper()
	list, err := f.st.Teams(user)
	exclusiveOK(f.t, err)
	for _, v := range list {
		if v.ID == id {
			return v.Seat
		}
	}
	return ""
}

func (f *shopFixture) tryTeam(user string, p Product, price int64, code string) (TeamView, error) {
	v, err := f.request(Buyer{Tenant: user}, f.teamBuy(p, price, code))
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
	c := f.teamBuy(p, 9000, code)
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

// teamsEverSQL is in docs/shop/group-buy.md for release scripts. It only names a table
// that every server has.
const teamsEverSQL = `SELECT EXISTS(SELECT 1 FROM sqlite_sequence WHERE name IN ('team_buys','team_payments') AND seq>0)`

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
	var asked, ever bool
	exclusiveOK(f.t, f.st.db.QueryRow(teamsEverSQL).Scan(&asked))
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM team_buys) OR EXISTS(SELECT 1 FROM team_payments)`).Scan(&ever))
	if asked != ever {
		f.t.Fatal("the question of the release scripts", asked, ever)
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
	if d := shop.Products[0].Team; d == nil || *d != (TeamDeal{Price: 9000, Need: 3, Hours: 24, Offer: 1, Base: 10000, BaseName: "普通价"}) || shop.Products[0].Price != 10000 {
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
	cover, err := f.st.CoverOfTeam(v.Code)
	exclusiveOK(t, err)
	if cover.List != 10000 || cover.People[0] != (TeamPerson{Name: "a"}) || cover.Status != TeamWaiting {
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
	wantCode(t, f.leave(v.ID, alice), "team_done")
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
	exclusiveOK(t, f.leave(v.ID, u[0]))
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
	first := f.place(v.ID, u[0])
	if err := f.st.LeaveTeam(v.ID, first, u[2]); !errors.Is(err, ErrNotFound) { // the place of somebody else
		t.Fatal(err)
	}
	if err := f.st.LeaveTeam(v.ID, "", u[0]); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for range 2 {
		exclusiveOK(t, f.leave(v.ID, u[0]))
	}
	f.wallet(u[0], 9000, 1000)
	f.teamIs(v.ID, TeamWaiting, 1)
	f.teamBooks()
	if list, _ := f.st.Teams(u[0]); !list[0].Left || list[0].In || list[0].Status != TeamWaiting {
		t.Fatalf("%+v", list)
	}
	// They may come back. The others never lost their place.
	f.team(u[0], p, v.Code)
	// The old request comes once more, late. It was about the place that is gone.
	exclusiveOK(t, f.st.LeaveTeam(v.ID, first, u[0]))
	f.teamIs(v.ID, TeamWaiting, 2)
	f.wallet(u[0], 1000, 0)
	f.team(u[2], p, v.Code)
	f.teamIs(v.ID, TeamDone, 3)
	f.teamBooks()
	wantCode(t, f.leave(v.ID, u[0]), "team_done")
	if list, _ := f.st.Teams(u[0]); list[0].Status != TeamDone || !list[0].In || list[0].Order == "" {
		t.Fatalf("%+v", list)
	}

	w := f.team(u[3], p, "")
	exclusiveOK(t, f.leave(w.ID, u[3]))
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
	exclusiveOK(t, f.leave(v.ID, u[0]))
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
	if err != nil || look.Deal != nil || look.Own != 8000 {
		t.Fatalf("%+v %v", look, err)
	}
	_, err = f.tryTeam(u[2], p, 9000, list[0].Code)
	wantCode(t, err, "team_no_use")
	f.group("higher", map[string]int64{p.ID: 9500}, u[0])
	if shop, _ := f.st.Shop(u[0]); *shop.Products[0].Team != (TeamDeal{Price: 9000, Need: 3, Hours: 24, Offer: 1, Base: 9500, BaseName: "原价"}) {
		t.Fatalf("%+v", shop.Products[0].Team)
	}
	// Computers, coupons, renewals and gift codes have nothing to do with teams.
	c := f.teamBuy(p, 9000, "")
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
	if shop, _ := f.st.Shop(u[1]); *shop.Products[0].Team != (TeamDeal{Price: 9000, Need: 3, Hours: 24, Offer: 1}) {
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
	exclusiveOK(t, f.st.SettleTeamPayments())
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

// Whether a payment is in time depends on when the money came, not on what runs first.
func TestPaymentAroundTheEndOfATeam(t *testing.T) {
	settle := func(f *shopFixture) { exclusiveOK(f.t, f.st.SettleTeamPayments()) }
	end := func(f *shopFixture) { exclusiveOK(f.t, f.st.SettleTeams()) }
	for name, c := range map[string]struct {
		paid  time.Duration // after the end, 0 for never
		later time.Duration // when it is worked off, if that did not happen at once
		order []func(*shopFixture)
		in    bool
	}{
		"in time":                              {5 * time.Minute, 0, []func(*shopFixture){end, settle}, true},
		"the last second":                      {10*time.Minute - time.Second, 0, []func(*shopFixture){end}, true},
		"too late, nobody has looked":          {10 * time.Minute, 0, []func(*shopFixture){settle, end}, false},
		"well too late, nobody has looked":     {11 * time.Minute, 0, []func(*shopFixture){end, settle}, false},
		"in time, interrupted, refunds first":  {5 * time.Minute, 11 * time.Minute, []func(*shopFixture){end, settle, end}, true},
		"in time, interrupted, payments first": {5 * time.Minute, 11 * time.Minute, []func(*shopFixture){settle, end}, true},
		"interrupted for very long":            {5 * time.Minute, 5 * time.Hour, []func(*shopFixture){end, end, settle, end}, true},
		"too late, interrupted, refunds first": {11 * time.Minute, 12 * time.Minute, []func(*shopFixture){end, settle}, false},
		"too late, interrupted, orders first":  {11 * time.Minute, 12 * time.Minute, []func(*shopFixture){settle, end}, false},
		"never":                                {0, 10 * time.Minute, []func(*shopFixture){settle, end}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			p := f.teams()
			u := f.rich("alice", "bob")
			poor := f.quickUser("carol")
			v := f.team(u[0], p, "")
			f.team(u[1], p, v.Code)
			over := f.now.Add(24 * time.Hour)
			f.now = over.Add(-time.Second)
			top := f.payTeam(poor, p, 9000, v.Code)
			f.now = over
			exclusiveOK(t, f.st.SettleTeams())
			f.teamIs(v.ID, TeamWaiting, 2) // for that payment
			if list, _ := f.st.Teams(u[0]); !list[0].Closing {
				t.Fatal("not closing")
			}
			_, err := f.request(Buyer{Tenant: f.rich("late")[0]}, f.teamBuy(p, 9000, v.Code))
			wantCode(t, err, "team_over")
			if c.paid > 0 {
				f.now = over.Add(c.paid)
				if c.later > 0 {
					f.credit(top)
				} else {
					f.arrive(top)
				}
			}
			if c.later > 0 {
				f.now = over.Add(c.later)
			}
			for _, do := range c.order {
				do(f)
			}
			f.teamBooks()
			if c.in {
				f.teamIs(v.ID, TeamDone, 3)
				f.wallet(poor, 0, 0)
				return
			}
			f.teamIs(v.ID, TeamFailed, 2)
			f.wallet(u[0], 9000, 1000)
			if c.paid > 0 {
				f.wallet(poor, 9000, 0)
				if q := f.purchase(top); q.Status != PurchaseFailed || q.Reason != "这个团已经结束" {
					t.Fatalf("%+v", q)
				}
			}
		})
	}
}

// The same for a new team: a delay on our side costs nobody the deal.
func TestLateTurnForANewTeam(t *testing.T) {
	for name, c := range map[string]struct {
		paid, turn time.Duration
		status     string
	}{"interrupted": {30 * time.Minute, 2 * time.Hour, PurchasePlaced}, "late": {41 * time.Minute, 42 * time.Minute, PurchaseFailed}} {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			p := f.teams()
			start := f.now
			top := f.payTeam(f.quickUser("alice"), p, 9000, "")
			f.now = start.Add(c.paid)
			f.credit(top)
			f.now = start.Add(c.turn)
			exclusiveOK(t, f.st.SettleTeamPayments())
			if q := f.purchase(top); q.Status != c.status {
				t.Fatalf("%+v", q)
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
	exclusiveOK(t, f.leave(w.ID, u[1])) // the money can always go back
	f.now = f.now.Add(20 * time.Minute)
	exclusiveOK(t, f.st.SettleTeams())
	f.arrive(top)
	f.teamIs(v.ID, TeamWaiting, 1)
	pause(false)
	if r := f.teamIs(v.ID, TeamWaiting, 1); r.EndsAt != FormatTime(f.unix(30*time.Minute)) {
		t.Fatalf("%+v", r)
	}
	exclusiveOK(t, f.st.SettleTeamPayments())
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
	u := f.rich("alice", "zoe")
	alice := u[0]
	v := f.team(alice, p, "")
	f.team(u[1], p, v.Code)
	sign := func(name string) (string, error) {
		id, _, err := f.st.Register(RegisterInput{Username: name, Password: "correct horse " + name, Team: v.Code})
		return id, err
	}
	invited := func(id, by, code string) {
		t.Helper()
		var gotBy, gotCode string
		exclusiveOK(t, f.st.db.QueryRow(`SELECT invited_by,invite_code FROM tenants WHERE id=?`, id).Scan(&gotBy, &gotCode))
		if gotBy != by || gotCode != code {
			t.Fatalf("invited by %q with %q, want %q with %q", gotBy, gotCode, by, code)
		}
	}
	// Alice has bought nothing yet, so she has no code and earns nothing from friends.
	bob, err := sign("bob")
	exclusiveOK(t, err)
	invited(bob, "", "")
	if list, _ := f.st.Teams(bob); len(list) != 0 {
		t.Fatal("nobody joins without paying")
	}
	got, err := couponsOf(f.st.db, bob)
	exclusiveOK(t, err)
	if slices.ContainsFunc(f.couponAdmin().Kinds, func(k CouponKind) bool { return k.Way == "signup" && k.Active }) != (len(got) > 0) {
		t.Fatal("not the coupons of a new user", got)
	}
	_, err = sign("bob")
	wantCode(t, err, "username_taken")
	// With a code of her own it counts for that, also after she has left.
	mine, err := f.st.CreateInvite(InviteInput{TenantID: alice, MaxUses: 2}, "platform")
	exclusiveOK(t, err)
	carol, err := sign("carol")
	exclusiveOK(t, err)
	invited(carol, alice, mine)
	exclusiveOK(t, f.leave(v.ID, alice))
	dave, err := sign("dave")
	exclusiveOK(t, err)
	invited(dave, alice, mine)
	invited(bob, "", "") // as it was when he came
	_, err = sign("erin")
	wantCode(t, err, "team_no_signup")
	exclusiveOK(t, f.st.UpdateInvite(mine, InviteInput{}, true, "platform"))
	for i := range teamSignups - 3 {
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
	gina := f.rich("gina")[0]
	theirs, err := f.st.CreateInvite(InviteInput{TenantID: gina}, "platform")
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.UpdateInvite(theirs, InviteInput{}, false, "platform"))
	v = f.team(gina, p, "")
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
			func() { _ = f.leave(v.ID, u[1]) },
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
	c := f.teamBuy(p, 9000, "")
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
	other := f.teamBuy(p, 9000, list[0].Code)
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

// The buyer agrees to a price, a number of people and a time. If one of them has changed
// since, nothing is charged.
func TestTeamConditionsAreConfirmed(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice")[0]
	poor := f.quickUser("bob")
	shop, err := f.st.Shop(u)
	exclusiveOK(t, err)
	seen := shop.Products[0].Team
	ask := func(user string, amount int64) error {
		_, err := f.request(Buyer{Tenant: user}, Checkout{Amount: amount, Buy: &OrderRequest{ProductID: p.ID, Price: seen.Price, Team: &TeamClaim{Offer: seen.Offer}}})
		return err
	}
	same := TeamOfferInput{Active: true, Price: 9000, Need: 3, Hours: 24}
	for _, in := range []TeamOfferInput{{Active: true, Price: 9000, Need: 10, Hours: 24}, {Active: true, Price: 9000, Need: 3, Hours: 1}, same} {
		f.offer(p, in)
		wantCode(t, ask(u, 0), "team_changed")
		wantCode(t, ask(poor, 9000), "team_changed")
	}
	f.wallet(u, 9000, 1000)
	shop, _ = f.st.Shop(u)
	seen = shop.Products[0].Team
	// How many can be sold is nothing that the buyer agrees to.
	same.Total = 30
	f.offer(p, same)
	exclusiveOK(t, ask(u, 0))
	exclusiveOK(t, ask(poor, 9000))
	f.teamBooks()
}

func TestTeamPlacesThatAreLeft(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	in := TeamOfferInput{Active: true, Price: 9000, Need: 3, Hours: 24}
	u := f.rich("alice", "bob", "carol", "dave")
	v := f.team(u[0], p, "")
	f.team(u[1], p, v.Code)
	f.team(u[2], p, v.Code)
	f.team(u[3], p, "") // three sold, three held
	save := func(total int64) error {
		in.Total = total
		return f.st.SaveTeamOffer(p.ID, in, f.teamAdmin().Version, "platform")
	}
	for _, total := range []int64{3, 5} {
		if err := save(total); !errors.Is(err, ErrInvalid) {
			t.Fatal(total, err)
		}
	}
	in.Active = false
	if err := save(3); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	in.Active = true
	exclusiveOK(t, save(6))
	exclusiveOK(t, save(9))
	f.teamBooks()

	// Three are left. A payment for three was opened, then teams get bigger.
	top := f.payTeam(f.quickUser("erin"), p, 9000, "")
	in.Need = 5
	exclusiveOK(t, save(9))
	if shop, _ := f.st.Shop(u[0]); shop.Products[0].Team != nil {
		t.Fatal("offered for five")
	}
	f.arrive(top)
	if q := f.purchase(top); q.Status != PurchasePlaced {
		t.Fatalf("%+v", q)
	}
	f.teamBooks()
	// And the other way round: smaller ones now, but this payment is for three.
	exclusiveOK(t, save(12))
	in.Need = 3
	exclusiveOK(t, save(12))
	top = f.payTeam(f.quickUser("frank"), p, 9000, "")
	in.Need = 2
	exclusiveOK(t, save(12))
	f.team(f.rich("gina")[0], p, "")
	f.arrive(top)
	if q := f.purchase(top); q.Status != PurchaseFailed || q.Reason != "这件商品现在不能拼团" {
		t.Fatalf("%+v", q)
	}
	f.teamBooks()
}

// A team delivers what it was started for, whatever became of the product.
func TestTeamAfterItsProductChanged(t *testing.T) {
	for name, change := range map[string]func(*Product){
		"renewal":  func(p *Product) { p.Effect = EffectRenew },
		"manual":   func(p *Product) { p.Effect, p.Plan, p.Days = EffectManual, "", 0 },
		"pro":      func(p *Product) { p.Plan = "pro" },
		"unlisted": func(p *Product) { p.Listed = false },
		"cheaper":  func(p *Product) { p.Effect, p.Price = EffectRenew, 100 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			p := f.teams()
			u := f.rich("alice", "bob")
			poor := f.quickUser("carol")
			v := f.team(u[0], p, "")
			top := f.payTeam(poor, p, 9000, v.Code)
			q := p
			change(&q)
			_, err := f.st.SaveProduct(q, false, "platform")
			exclusiveOK(t, err)
			look, err := f.st.LookTeam(u[1], v.Code)
			if err != nil || look.Own != 0 || look.Deal == nil || look.Deal.Price != 9000 {
				t.Fatalf("%+v %v", look, err)
			}
			if c, err := f.st.CoverOfTeam(v.Code); err != nil || c.List != 0 || c.Plan != "plus" {
				t.Fatalf("%+v %v", c, err)
			}
			f.team(u[1], p, v.Code)
			f.arrive(top)
			f.teamIs(v.ID, TeamDone, 3)
			f.teamBooks()
			f.readyCard("one", "plus")
			f.dispatch()
			if o := f.orders(u[0], 1)[0]; o.Status != OrderActive || o.Effect != EffectExclusive || o.Plan != "plus" || o.Days != 28 {
				t.Fatalf("%+v", o)
			}
		})
	}
}

// Whoever has paid keeps the place, also if fewer are allowed for each user by then.
func TestTeamAfterTheLimitChanged(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob", "carol")
	f.fund(u[0], 10000, 0)
	f.buy(u[0], p, "")
	v := f.team(u[0], p, "")
	p.MaxPerUser = 1
	_, err := f.st.SaveProduct(p, false, "platform")
	exclusiveOK(t, err)
	f.team(u[1], p, v.Code)
	f.team(u[2], p, v.Code)
	f.teamIs(v.ID, TeamDone, 3)
	f.orders(u[0], 2)
	f.teamBooks()
}

// The answer never goes back to no: neither by ending, leaving nor deleting.
func TestThereWereTeams(t *testing.T) {
	asked := func(f *shopFixture) (yes bool) {
		f.t.Helper()
		exclusiveOK(f.t, f.st.db.QueryRow(teamsEverSQL).Scan(&yes))
		return yes
	}
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice")[0]
	if asked(f) {
		t.Fatal("an offer is no team")
	}
	// A trial that is refused leaves no trace.
	_, err := f.request(Buyer{Tenant: f.quickUser("bob")}, func() Checkout { c := f.teamBuy(p, 9000, ""); c.Amount = 1; return c }())
	wantCode(t, err, "amount_changed")
	if asked(f) {
		t.Fatal("a refused request")
	}
	v := f.team(u, p, "")
	exclusiveOK(t, f.leave(v.ID, u))
	f.discontinue(p)
	exclusiveOK(t, f.st.SettleTeams())
	if !asked(f) || f.kept(p) {
		t.Fatal(asked(f), f.kept(p))
	}

	f = newShop(t)
	p = f.teams()
	f.payTeam(f.quickUser("alice"), p, 9000, "") // nobody ever pays it
	f.now = f.now.Add(48 * time.Hour)
	f.discontinue(p)
	if !asked(f) {
		t.Fatal("a payment page is open for good")
	}
	// Before the tables are there.
	exclusiveOK(t, f.exec(`DROP TABLE team_payments`))
	exclusiveOK(t, f.exec(`DROP TABLE team_seats`))
	exclusiveOK(t, f.exec(`DROP TABLE team_buys`))
	if asked(f) {
		t.Fatal("without tables")
	}
}

func TestTeamsAreListedByWhenTheyWereJoined(t *testing.T) {
	f := newShop(t)
	p, q := f.teams(), f.product(Product{Effect: EffectExclusive, Plan: "pro", Price: 10000, AllowQueue: true})
	f.offer(q, TeamOfferInput{Active: true, Price: 9000, Need: 3, Hours: 24})
	u := f.rich("alice", "bob", "carol")
	f.fund(u[2], 20000, 0)
	old, young := f.team(u[0], p, ""), f.team(u[1], q, "")
	f.team(u[2], q, young.Code)
	f.team(u[2], p, old.Code)
	list, err := f.st.Teams(u[2])
	exclusiveOK(t, err)
	if len(list) != 2 || list[0].ID != old.ID || list[1].ID != young.ID {
		t.Fatalf("%+v", list)
	}
}

// Every few seconds the server looks for teams whose time is up. That must not go
// through everything anybody has ever paid.
func TestLateTeamsAmongManyPayments(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice")[0]
	exclusiveOK(t, f.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000)
 INSERT INTO topups(no,tenant_id,provider,amount,status,created_at,next_check_at,idem) SELECT 'old'||i,?1,'zpay',100,'expired',?2,0,'old'||i FROM n`, u, f.unix(-time.Hour)))
	exclusiveOK(t, f.exec(`INSERT INTO topup_purchases(topup_no,product_id,name,price) SELECT no,?1,'x',100 FROM topups`, p.ID))
	exclusiveOK(t, f.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<50)
 INSERT INTO team_buys(id,code,product_id,name,plan,days,rebate_bp,list,price,floor,need,created_at,ends_at) SELECT 'team'||i,'c'||i,?1,'x','plus',28,0,10000,9000,1,3,?2,?3 FROM n`, p.ID, f.unix(-time.Hour), f.unix(-time.Minute)))
	exclusiveOK(t, f.exec(`INSERT INTO team_payments(topup_no,team_id,price,floor,need,hours) SELECT no,'team'||(1+rowid%50),9000,1,3,24 FROM topups`))
	var plan []string
	exclusiveOK(t, eachRow(f.st.db, `EXPLAIN QUERY PLAN SELECT `+teamColumns+` FROM team_buys b `+lateTeamsSQL, func(rows *sql.Rows) error {
		var id, parent, unused int
		var step string
		err := rows.Scan(&id, &parent, &unused, &step)
		plan = append(plan, step)
		return err
	}, f.unix(0)))
	if text := strings.Join(plan, "\n"); strings.Contains(text, "SCAN m") || strings.Contains(text, "SCAN u") || strings.Contains(text, "SCAN p") || !strings.Contains(text, "idx_team_payments") || !strings.Contains(text, "idx_team_waiting") {
		t.Fatal(text)
	}
	start := time.Now()
	due, err := teamsWhere(f.st.db, lateTeamsSQL, f.unix(0))
	if err != nil || len(due) != 50 {
		t.Fatal(len(due), err)
	}
	t.Log("50 teams among 20000 payments:", time.Since(start))
	start = time.Now()
	tx, err := f.st.db.Begin()
	exclusiveOK(t, err)
	defer tx.Rollback()
	if behind, err := teamBehindTx(tx, "team7", p.ID, ""); err != nil || behind {
		t.Fatal(behind, err)
	}
	t.Log("whose turn it is:", time.Since(start))
	exclusiveOK(t, tx.Rollback())
	start = time.Now()
	exclusiveOK(t, f.st.SettleTeamPayments())
	t.Log("a round with nothing to do:", time.Since(start))
}

func (f *shopFixture) pauseShop(on bool) {
	f.t.Helper()
	set, err := f.st.ShopSettings()
	exclusiveOK(f.t, err)
	set.Paused = on
	exclusiveOK(f.t, f.st.SaveShopSettings(set, "platform"))
}

// Money that came first gets the place, also if its order had to wait and somebody else
// is quicker once it goes on.
func TestEarlierMoneyGetsTheLastPlace(t *testing.T) {
	waited := map[string]func(*shopFixture, Topup){
		"maintenance": func(f *shopFixture, first Topup) {
			f.pauseShop(true)
			f.arrive(first)
			f.now = f.now.Add(time.Minute)
			f.pauseShop(false)
		},
		"a fault": func(f *shopFixture, first Topup) { f.credit(first) },
	}
	for name, wait := range waited {
		for _, later := range []string{"payment", "payment within the second", "balance", "payment page"} {
			t.Run(name+", then "+later, func(t *testing.T) {
				f := newShop(t)
				p := f.teams()
				u := f.rich("alice", "bob", "rich")
				one, two := f.quickUser("one"), f.quickUser("two")
				v := f.team(u[0], p, "")
				f.team(u[1], p, v.Code)
				first := f.payTeam(one, p, 9000, v.Code)
				second := f.payTeam(two, p, 9000, v.Code)
				wait(f, first)
				if later != "payment within the second" {
					f.now = f.now.Add(time.Second)
				}
				switch later {
				case "balance":
					_, err := f.tryTeam(u[2], p, 9000, v.Code)
					wantCode(t, err, "purchase_waiting")
					f.wallet(u[2], 9000, 1000)
				case "payment page":
					wantCode(t, f.tryPayTeam(f.quickUser("three"), p, 9000, v.Code), "purchase_waiting")
				default:
					f.arrive(second)
					f.purchaseIs(second, PurchaseWaiting, "")
				}
				exclusiveOK(t, f.st.SettleTeamPayments())
				f.purchaseIs(first, PurchasePlaced, "")
				if strings.HasPrefix(later, "payment w") || later == "payment" {
					f.purchaseIs(second, PurchaseFailed, "这个团已经满了")
					f.wallet(two, 9000, 0)
				}
				f.orders(one, 1)
				f.wallet(one, 0, 0)
				f.teamIs(v.ID, TeamDone, 3)
				f.teamBooks()
			})
		}
	}
}

// The same for the last new team of a product.
func TestEarlierMoneyStartsTheLastTeam(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	f.offer(p, TeamOfferInput{Active: true, Price: 9000, Need: 3, Hours: 24, Total: 3})
	first, second := f.payTeam(f.quickUser("one"), p, 9000, ""), f.payTeam(f.quickUser("two"), p, 9000, "")
	f.credit(first)
	_, err := f.tryTeam(f.rich("rich")[0], p, 9000, "")
	wantCode(t, err, "purchase_waiting")
	f.arrive(second)
	exclusiveOK(t, f.st.SettleTeamPayments())
	f.purchaseIs(first, PurchasePlaced, "")
	if q := f.purchase(second); q.Status != PurchaseFailed {
		t.Fatalf("%+v", q)
	}
	f.teamBooks()
}

func (f *shopFixture) tryPayTeam(user string, p Product, amount int64, code string) error {
	c := f.teamBuy(p, 9000, code)
	c.Amount = amount
	_, err := f.request(Buyer{Tenant: user}, c)
	return err
}

func (f *shopFixture) named(user string) (id string) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT id FROM tenants WHERE username=?`, user).Scan(&id))
	return id
}

// breakSeats lets every order for a place of these users fail until it is mended.
func (f *shopFixture) breakSeats(users ...string) (mend func() error) {
	f.t.Helper()
	exclusiveOK(f.t, f.exec(`CREATE TRIGGER broken BEFORE INSERT ON team_seats WHEN new.tenant_id IN ('`+strings.Join(users, "','")+`') BEGIN SELECT RAISE(ABORT,'broken'); END`))
	return func() error { return f.exec(`DROP TRIGGER broken`) }
}

func (f *shopFixture) settleBroken() {
	f.t.Helper()
	if err := f.st.SettleTeamPayments(); err == nil || !strings.Contains(err.Error(), "broken") {
		f.t.Fatal(err)
	}
}

// givenUp counts what the administrator was told about these payments.
func (f *shopFixture) givenUp(tops ...Topup) (n int) {
	f.t.Helper()
	list, err := f.st.Alerts(1000)
	exclusiveOK(f.t, err)
	for _, a := range list {
		if a.Kind != "team_payment" {
			continue
		}
		n += int(a.Count)
		if !slices.ContainsFunc(tops, func(top Topup) bool { return top.No == a.Subject }) {
			f.t.Fatalf("%+v", a)
		}
	}
	return n
}

func (f *shopFixture) purchaseIs(top Topup, status, reason string) {
	f.t.Helper()
	if q := f.purchase(top); q.Status != status || q.Reason != reason {
		f.t.Fatalf("%+v, want %s %s", q, status, reason)
	}
}

const gaveUp = "下单没有成功"

// An order that fails for ten minutes is given up: the money stays, the next one has the
// place, and the administrator hears of it once.
func TestTeamPaymentIsGivenUp(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob", "rich")
	one, two := f.quickUser("one"), f.quickUser("two")
	v := f.team(u[0], p, "")
	f.team(u[1], p, v.Code)
	f.now = f.now.Add(24*time.Hour - time.Minute)
	first, second := f.payTeam(one, p, 9000, v.Code), f.payTeam(two, p, 9000, v.Code)
	mend := f.breakSeats(one)
	f.arrive(first)
	f.now = f.now.Add(time.Second)
	f.arrive(second)
	f.settleBroken()
	_, err := f.tryTeam(u[2], p, 9000, v.Code)
	wantCode(t, err, "purchase_waiting")
	f.wallet(u[2], 9000, 1000)
	f.now = f.now.Add(10*time.Minute - time.Second)
	f.settleBroken()
	exclusiveOK(t, f.st.SettleTeams())
	f.purchaseIs(first, PurchaseWaiting, "")
	f.purchaseIs(second, PurchaseWaiting, "")
	f.teamIs(v.ID, TeamWaiting, 2)
	if f.givenUp() != 0 {
		t.Fatal("too early")
	}
	f.now = f.now.Add(time.Second)
	f.settleBroken()
	f.purchaseIs(first, PurchaseFailed, gaveUp)
	f.purchaseIs(second, PurchasePlaced, "")
	f.teamIs(v.ID, TeamDone, 3)
	exclusiveOK(t, mend())
	exclusiveOK(t, f.st.MarkAlertsSeen(1<<40))
	f.now = f.now.Add(time.Hour)
	exclusiveOK(t, f.st.SettleTeamPayments())
	if n := f.givenUp(first); n != 1 {
		t.Fatal(n, "alerts")
	}
	f.wallet(one, 9000, 0)
	f.orders(one, 0)
	f.wallet(two, 0, 0)
	f.orders(two, 1)
	f.teamBooks()
	// Nothing holds it: it can be spent.
	f.team(one, p, "")
	f.wallet(one, 0, 0)
	f.teamBooks()
}

// Everybody has ten minutes from their own first try, however long the one before took.
func TestNextPaymentHasItsOwnTenMinutes(t *testing.T) {
	for _, works := range []bool{true, false} {
		t.Run(fmt.Sprint(works), func(t *testing.T) {
			f := newShop(t)
			p := f.teams()
			v := f.team(f.rich("alice")[0], p, "")
			one, two := f.quickUser("one"), f.quickUser("two")
			first, second := f.payTeam(one, p, 9000, v.Code), f.payTeam(two, p, 9000, v.Code)
			mend := f.breakSeats(one, two)
			f.arrive(first)
			f.arrive(second)
			f.settleBroken()
			f.now = f.now.Add(10 * time.Minute)
			f.settleBroken()
			f.purchaseIs(first, PurchaseFailed, gaveUp)
			f.now = f.now.Add(10*time.Minute - time.Second)
			f.settleBroken()
			f.purchaseIs(second, PurchaseWaiting, "")
			if works {
				exclusiveOK(t, mend())
				exclusiveOK(t, f.st.SettleTeamPayments())
				f.purchaseIs(second, PurchasePlaced, "")
			} else {
				f.now = f.now.Add(time.Second)
				f.settleBroken()
				f.purchaseIs(second, PurchaseFailed, gaveUp)
				if n := f.givenUp(first, second); n != 2 {
					t.Fatal(n, "alerts")
				}
			}
			f.teamBooks()
		})
	}
}

// Without anybody else the team ends and pays back as always.
func TestTeamEndsAfterAPaymentWasGivenUp(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	u := f.rich("alice", "bob")
	one := f.quickUser("one")
	v := f.team(u[0], p, "")
	f.team(u[1], p, v.Code)
	f.now = f.now.Add(24*time.Hour - time.Minute)
	top := f.payTeam(one, p, 9000, v.Code)
	f.breakSeats(one)
	f.arrive(top)
	f.settleBroken()
	f.now = f.now.Add(10 * time.Minute)
	exclusiveOK(t, f.st.SettleTeams())
	f.teamIs(v.ID, TeamWaiting, 2)
	f.settleBroken()
	exclusiveOK(t, f.st.SettleTeams())
	f.teamIs(v.ID, TeamFailed, 2)
	f.wallet(u[0], 9000, 1000)
	f.wallet(u[1], 9000, 1000)
	f.wallet(one, 9000, 0)
	f.teamBooks()
}

// Two pay for the last team of a product and the first order fails: no team exists that
// could be ended or left.
func TestLastTeamAfterAPaymentWasGivenUp(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	f.offer(p, TeamOfferInput{Active: true, Price: 9000, Need: 3, Hours: 24, Total: 3})
	one, two, rich := f.quickUser("one"), f.quickUser("two"), f.rich("rich")[0]
	first, second := f.payTeam(one, p, 9000, ""), f.payTeam(two, p, 9000, "")
	f.breakSeats(one)
	f.arrive(first)
	f.arrive(second)
	f.settleBroken()
	f.purchaseIs(second, PurchaseWaiting, "")
	_, err := f.tryTeam(rich, p, 9000, "")
	wantCode(t, err, "purchase_waiting")
	wantCode(t, f.tryPayTeam(f.quickUser("three"), p, 9000, ""), "purchase_waiting")
	f.wallet(rich, 9000, 1000)
	f.now = f.now.Add(10 * time.Minute)
	f.settleBroken()
	f.purchaseIs(first, PurchaseFailed, gaveUp)
	f.purchaseIs(second, PurchasePlaced, "")
	f.wallet(one, 9000, 0)
	if f.givenUp(first) != 1 {
		t.Fatal("no alert")
	}
	_, err = f.tryTeam(rich, p, 9000, "")
	wantCode(t, err, "team_gone")
	f.teamBooks()
}

// Maintenance is no time in which an order could be placed.
func TestMaintenanceDoesNotCount(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	v := f.team(f.rich("alice")[0], p, "")
	one := f.quickUser("one")
	top := f.payTeam(one, p, 9000, v.Code)
	mend := f.breakSeats(one)
	f.arrive(top)
	f.settleBroken()
	f.now = f.now.Add(9 * time.Minute)
	f.settleBroken()
	f.pauseShop(true)
	for range 3 {
		exclusiveOK(t, f.st.SettleTeamPayments())
		f.now = f.now.Add(time.Hour)
	}
	f.purchaseIs(top, PurchaseWaiting, "")
	f.pauseShop(false)
	f.settleBroken()
	f.now = f.now.Add(10*time.Minute - time.Second)
	f.settleBroken()
	f.purchaseIs(top, PurchaseWaiting, "")
	if f.givenUp() != 0 {
		t.Fatal("too early")
	}
	exclusiveOK(t, mend())
	exclusiveOK(t, f.st.SettleTeamPayments())
	f.purchaseIs(top, PurchasePlaced, "")
	f.teamIs(v.ID, TeamWaiting, 2)
	f.teamBooks()
}

// Giving up and an order that works in the end: one of them counts.
func TestGivingUpAgainstTheOrder(t *testing.T) {
	seen := map[string]int{}
	for i := range 20 {
		f := newShop(t)
		p := f.teams()
		v := f.team(f.rich("alice")[0], p, "")
		one := f.quickUser("one")
		top := f.payTeam(one, p, 9000, v.Code)
		mend := f.breakSeats(one)
		f.arrive(top)
		f.settleBroken()
		f.now = f.now.Add(10 * time.Minute)
		if i%2 == 0 {
			raceShop(mend, f.st.SettleTeamPayments, f.st.SettleTeamPayments)
		} else {
			exclusiveOK(t, mend())
			raceShop(f.st.SettleTeamPayments, func() error {
				f.st.exclusiveMu.Lock()
				defer f.st.exclusiveMu.Unlock()
				return f.st.giveUpTeamPayment(top.No)
			})
		}
		exclusiveOK(t, f.st.SettleTeamPayments())
		q := f.purchase(top)
		seen[q.Status]++
		if q.Status == PurchasePlaced {
			f.wallet(one, 0, 0)
			f.teamIs(v.ID, TeamWaiting, 2)
			if f.givenUp() != 0 {
				t.Fatal("told about nothing")
			}
		} else {
			f.purchaseIs(top, PurchaseFailed, gaveUp)
			f.wallet(one, 9000, 0)
			f.teamIs(v.ID, TeamWaiting, 1)
			if f.givenUp(top) != 1 {
				t.Fatal("not told")
			}
		}
		f.teamBooks()
	}
	t.Log(seen)
}

// The payments of one team that fail take no turn from anybody else.
func TestFaultsOfOneTeamHoldUpNobodyElse(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	q := f.product(Product{Effect: EffectExclusive, Plan: "pro", Price: 10000, AllowQueue: true})
	u := f.rich("alice", "bob")
	stuck, other := f.team(u[0], p, ""), f.team(u[1], p, "")
	var crowd []Topup
	for i := range 50 {
		crowd = append(crowd, f.payTeam(f.quickUser(fmt.Sprint("crowd", i)), p, 9000, stuck.Code))
	}
	f.breakSeats(f.named("crowd0"))
	for _, top := range crowd {
		f.credit(top)
	}
	friend, buyer := f.quickUser("friend"), f.quickUser("buyer")
	joins := f.payTeam(friend, p, 9000, other.Code)
	alone := f.buyLater(buyer, q)
	f.credit(joins, alone)
	f.settleBroken()
	f.purchaseIs(joins, PurchasePlaced, "")
	f.purchaseIs(alone, PurchaseWaiting, "") // it has rounds of its own
	exclusiveOK(t, f.st.SettlePurchases())
	f.purchaseIs(alone, PurchasePlaced, "")
	f.purchaseIs(crowd[1], PurchaseWaiting, "") // behind the first one
	f.now = f.now.Add(10 * time.Minute)
	f.settleBroken()
	f.purchaseIs(crowd[0], PurchaseFailed, gaveUp)
	f.purchaseIs(crowd[1], PurchasePlaced, "")
	f.purchaseIs(crowd[2], PurchasePlaced, "")
	f.teamIs(stuck.ID, TeamDone, 3)
	f.purchaseIs(crowd[10], PurchaseWaiting, "") // so many in one round
	for range 4 {
		exclusiveOK(t, f.st.SettleTeamPayments())
	}
	for _, top := range crowd[3:] {
		f.purchaseIs(top, PurchaseFailed, "这个团已经满了")
	}
	f.teamBooks()
}

// Whatever happens to teams, ordinary purchases go as in TestOrdinaryRounds.
func TestOrdinaryRoundsBesideTeams(t *testing.T) {
	for name, run := range ordinaryRounds {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			p := f.teams()
			v := f.team(f.rich("alice")[0], p, "")
			var crowd []Topup
			var users []string
			for i := range 60 {
				code := v.Code
				if i%2 == 0 {
					code = "" // a new one
				}
				users = append(users, f.quickUser(fmt.Sprint("crowd", i)))
				crowd = append(crowd, f.payTeam(users[i], p, 9000, code))
			}
			f.breakSeats(users...)
			f.credit(crowd...)
			f.settleBroken()
			run(f)
			if got := f.states(crowd...); got != strings.Repeat("w", 60) {
				t.Fatal(got)
			}
			f.teamBooks()
		})
	}
}

// Nor do more faults than fit into one round.
func TestFaultsGoToTheBack(t *testing.T) {
	f := newShop(t)
	p := f.teams()
	var users []string
	var tops []Topup
	for i := range teamRounds + 5 {
		users = append(users, f.quickUser(fmt.Sprint("new", i)))
		tops = append(tops, f.payTeam(users[i], p, 9000, ""))
	}
	last := len(tops) - 1
	f.breakSeats(users[:last]...)
	for _, top := range tops {
		f.credit(top)
	}
	f.settleBroken()
	f.purchaseIs(tops[last], PurchaseWaiting, "") // its turn has not come
	f.settleBroken()
	f.purchaseIs(tops[last], PurchasePlaced, "")
	f.now = f.now.Add(10 * time.Minute)
	f.settleBroken()
	f.settleBroken()
	for _, top := range tops[:last] {
		f.purchaseIs(top, PurchaseFailed, gaveUp)
	}
	if n := f.givenUp(tops...); n != last {
		t.Fatal(n, "alerts")
	}
	exclusiveOK(t, f.st.SettleTeamPayments())
	if len(f.st.teamFaults)+len(f.st.teamTried) != 0 {
		t.Fatal("remembers faults for ever")
	}
	f.teamBooks()
}
