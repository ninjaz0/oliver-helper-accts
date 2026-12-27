package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func (f *shopFixture) goals() InviteAdmin {
	f.t.Helper()
	v, err := f.st.InviteGoals()
	exclusiveOK(f.t, err)
	return v
}

// goal saves what is there after a change, and agrees to what that pays.
func (f *shopFixture) goal(change func(*InviteGoalInput)) InviteDue {
	f.t.Helper()
	v := f.goals()
	in := InviteGoalInput{v.Open, v.Min, v.Steps}
	change(&in)
	due, err := f.st.TryInviteGoal(in, v.Version)
	exclusiveOK(f.t, err)
	exclusiveOK(f.t, f.st.SaveInviteGoal(in, v.Version, due, "platform"))
	return due
}

func (f *shopFixture) openGoal(open int64) InviteDue {
	f.t.Helper()
	return f.goal(func(in *InviteGoalInput) { in.Open = open })
}

// friend is somebody whom a user has invited.
func (f *shopFixture) friend(inviter, name string) string {
	f.t.Helper()
	id := f.quickUser(name)
	exclusiveOK(f.t, f.exec(`UPDATE tenants SET invited_by=? WHERE id=?`, inviter, id))
	return id
}

// served buys something that is delivered at once.
func (f *shopFixture) served(user string, p Product) Order {
	f.t.Helper()
	f.fund(user, p.Price, 0)
	o := f.buy(user, p, "")
	exclusiveOK(f.t, f.st.CompleteOrder(o.ID, "", "platform"))
	return o
}

func (f *shopFixture) pass() {
	f.t.Helper()
	exclusiveOK(f.t, f.st.ShopPass())
}

// invited checks what an inviter has got: so many friends, and the steps by their need.
func (f *shopFixture) invited(user string, counted int64, got ...int64) *InviteGoal {
	f.t.Helper()
	v, err := f.st.Invite(user)
	exclusiveOK(f.t, err)
	if v.Goal == nil {
		f.t.Fatal("not open")
	}
	var needs []int64
	for _, m := range v.Goal.Steps {
		if m.Got {
			needs = append(needs, m.Need)
		}
	}
	if v.Goal.Counted != counted || !slices.Equal(needs, got) {
		f.t.Fatalf("%d friends and steps %v, want %d and %v: %+v", v.Goal.Counted, needs, counted, got, v.Goal)
	}
	f.goalBooks()
	return v.Goal
}

// goalBooks holds whatever has happened: one entry for each reward, and no more.
func (f *shopFixture) goalBooks() {
	f.t.Helper()
	for what, q := range map[string]string{
		"a reward without its entry":  `SELECT r.tenant_id FROM invite_rewards r WHERE NOT EXISTS(SELECT 1 FROM wallet_entries e WHERE e.kind='rebate' AND e.tenant_id=r.tenant_id AND e.ref='invite:'||r.tenant_id||':'||r.step AND e.bonus<=r.amount AND e.at=r.at)`,
		"an entry without its reward": `SELECT e.ref FROM wallet_entries e WHERE e.ref LIKE 'invite:%' AND NOT EXISTS(SELECT 1 FROM invite_rewards r WHERE e.ref='invite:'||r.tenant_id||':'||r.step)`,
		"paid twice":                  `SELECT ref FROM wallet_entries WHERE kind='rebate' GROUP BY ref HAVING count(*)>1`,
		"a friend of somebody else":   `SELECT c.friend_id FROM invite_counts c JOIN tenants t ON t.id=c.friend_id JOIN shop_orders o ON o.id=c.order_id WHERE t.invited_by<>c.tenant_id OR o.tenant_id<>c.friend_id`,
		"more rewards than friends":   `SELECT r.tenant_id FROM invite_rewards r WHERE r.need>(SELECT count(*) FROM invite_counts c WHERE c.tenant_id=r.tenant_id)`,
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

func TestWhichFriendsCount(t *testing.T) {
	type world struct {
		*shopFixture
		boss, u         string
		manual, plus, r Product
	}
	// Each case ends at the moment at which state is looked at. Later is the state
	// ten days after that, with the work of the shop done.
	for _, c := range []struct {
		name         string
		run          func(w *world)
		state, later string
	}{
		{"只注册", func(*world) {}, FriendNone, FriendNone},
		{"排队", func(w *world) { w.fund(w.u, 10000, 0); w.buy(w.u, w.plus, "") }, FriendQueued, FriendQueued},
		{"排队时取消", func(w *world) {
			w.fund(w.u, 10000, 0)
			o := w.buy(w.u, w.plus, "")
			exclusiveOK(w.t, w.st.CancelOrder(o.ID, w.u, "tenant:"+w.u, ""))
		}, FriendNone, FriendNone},
		{"刚交付", func(w *world) { w.served(w.u, w.manual) }, FriendSoon, FriendCounted},
		{"差一秒", func(w *world) { w.served(w.u, w.manual); w.now = w.now.Add(7*day - time.Second) }, FriendSoon, FriendCounted},
		{"期内退款", func(w *world) {
			w.readyCard("one", "plus")
			w.fund(w.u, 10000, 0)
			o := w.buy(w.u, w.plus, "")
			w.now = w.now.Add(6 * day)
			_, err := w.st.RefundOrder(o.ID, "", "platform")
			exclusiveOK(w.t, err)
		}, FriendRefunded, FriendRefunded},
		{"到期以后才退款，但还没计入", func(w *world) {
			w.readyCard("one", "plus")
			w.fund(w.u, 10000, 0)
			o := w.buy(w.u, w.plus, "")
			w.now = w.now.Add(8 * day)
			_, err := w.st.RefundOrder(o.ID, "", "platform")
			exclusiveOK(w.t, err)
		}, FriendRefunded, FriendRefunded},
		{"计入以后才退款", func(w *world) {
			w.readyCard("one", "plus")
			w.fund(w.u, 10000, 0)
			o := w.buy(w.u, w.plus, "")
			w.now = w.now.Add(8 * day)
			w.pass()
			_, err := w.st.RefundOrder(o.ID, "", "platform")
			exclusiveOK(w.t, err)
		}, FriendCounted, FriendCounted},
		{"少一分", func(w *world) {
			w.served(w.u, w.product(Product{Name: "a", Effect: EffectManual, Price: 4999}))
		}, FriendSmall, FriendSmall},
		{"刚好够", func(w *world) {
			w.served(w.u, w.product(Product{Name: "a", Effect: EffectManual, Price: 5000}))
		}, FriendSoon, FriendCounted},
		{"两单加起来才够", func(w *world) {
			p := w.product(Product{Name: "a", Effect: EffectManual, Price: 3000})
			w.served(w.u, p)
			w.served(w.u, p)
		}, FriendSmall, FriendSmall},
		{"返利余额付掉一部分", func(w *world) {
			w.fund(w.u, 10000, 1001)
			exclusiveOK(w.t, w.st.CompleteOrder(w.buy(w.u, w.product(Product{Name: "a", Effect: EffectManual, Price: 6000}), "").ID, "", "platform"))
		}, FriendSmall, FriendSmall},
		{"全用返利余额", func(w *world) {
			w.fund(w.u, 0, 6000)
			exclusiveOK(w.t, w.st.CompleteOrder(w.buy(w.u, w.manual, "").ID, "", "platform"))
		}, FriendOther, FriendOther},
		{"没有返利的商品", func(w *world) {
			id, err := w.st.SaveProduct(Product{Name: "无返利", Effect: EffectManual, Price: 9000, Listed: true}, false, "platform")
			exclusiveOK(w.t, err)
			w.fund(w.u, 9000, 0)
			o, err := w.st.PlaceOrder(w.u, OrderRequest{ProductID: id, Price: 9000, Idem: "x"})
			exclusiveOK(w.t, err)
			exclusiveOK(w.t, w.st.CompleteOrder(o.ID, "", "platform"))
		}, FriendOther, FriendOther},
		{"首单太少，第二单够", func(w *world) {
			w.served(w.u, w.product(Product{Name: "a", Effect: EffectManual, Price: 1000}))
			w.now = w.now.Add(20 * day)
			w.served(w.u, w.manual)
		}, FriendSoon, FriendCounted},
		{"首单退款，第二单够", func(w *world) {
			w.readyCard("one", "plus")
			w.fund(w.u, 10000, 0)
			_, err := w.st.RefundOrder(w.buy(w.u, w.plus, "").ID, "", "platform")
			exclusiveOK(w.t, err)
			w.served(w.u, w.manual)
		}, FriendSoon, FriendCounted},
		{"手动开通的账号，自己付钱续费", func(w *world) {
			w.readyCard("one", "plus")
			w.fund(w.u, 0, 10000)
			o := w.buy(w.u, w.plus, "")
			w.fund(w.u, 9000, 0)
			w.readyCard("two", "plus")
			w.buy(w.u, w.r, o.ID)
			w.now = w.now.Add(28 * day)
			w.renewTokens()
			w.pass()
			exclusiveOK(w.t, w.st.DispatchShop())
		}, FriendSoon, FriendCounted},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newShop(t)
			w := &world{shopFixture: f, boss: f.quickUser("boss")}
			w.u = f.friend(w.boss, "alice")
			w.manual, w.plus, w.r = f.product(Product{Name: "一件", Effect: EffectManual, Price: 6000}), f.plus(10000), f.renewal(9000)
			f.openGoal(FeatureOn)
			c.run(w)
			look := func(want string) {
				t.Helper()
				counted := int64(0)
				var got []int64
				if want == FriendCounted {
					counted, got = 1, []int64{1}
				}
				v := f.invited(w.boss, counted, got...)
				if v.Friends[0].State != want || (v.Friends[0].At != "") != (want == FriendSoon) || len(v.Soon) != len(v.Friends[0].At)/20 {
					t.Fatalf("%+v, want %s", v, want)
				}
			}
			look(c.state)
			f.now = f.now.Add(10 * day)
			f.pass()
			f.pass()
			look(c.later)
		})
	}
}

// Gift codes bring their buyer's inviter a rebate and nothing else, whatever counts.
func TestGiftOrdersDoNotCount(t *testing.T) {
	for _, min := range []int64{5000, 0} {
		f := newShop(t)
		boss := f.quickUser("boss")
		buyer, taker := f.friend(boss, "buyer"), f.friend(boss, "taker")
		p := f.plus(10000)
		f.openGifts(FeatureOn)
		f.goal(func(in *InviteGoalInput) { in.Open, in.Min = FeatureOn, min })
		var pending, paid int64 // the rebate for the gift, which belongs to the buyer
		state := func(user, want string) {
			t.Helper()
			list, err := friendsOf(f.st.db, boss, must(goalSettingsTx(f.st.db)), friendPage)
			exclusiveOK(t, err)
			got := list[slices.IndexFunc(list, func(v friend) bool { return v.id == user })]
			if got.state != want || got.due != 0 && (want == FriendGift || want == FriendNone) {
				t.Fatalf("%s: %+v", want, got)
			}
			if want == FriendGift && (got.pending != pending || got.paid != paid) || want == FriendNone && got.pending+got.paid != 0 {
				t.Fatalf("%s: %+v", want, got)
			}
		}
		spent := func(want int64) { // what the friends have paid, for the console
			t.Helper()
			v := f.goals()
			if v.Sum.Spent != want || v.Users[0].Spent != want || v.Sum.Counted+v.Sum.Waiting != 0 {
				t.Fatalf("%+v", v)
			}
		}
		f.fund(buyer, 30000, 0)
		g := f.buyGift(buyer, p)
		state(buyer, FriendGift)
		f.redeem(taker, g.Code)
		state(buyer, FriendGift)
		state(taker, FriendNone)
		spent(0)
		f.readyCard("one", "plus")
		f.dispatch()
		pending = 1000
		state(buyer, FriendGift)
		state(taker, FriendNone)
		spent(10000)
		f.now = f.now.Add(8 * 24 * time.Hour)
		f.pass()
		f.wallet(boss, 0, 1000) // the rebate, and no reward
		f.invited(boss, 0)
		pending, paid = 0, 1000
		state(buyer, FriendGift)
		state(taker, FriendNone)
		spent(10000)
		// Codes that were given back, and orders that were paid back, are none.
		other := f.friend(boss, "other")
		f.fund(other, 20000, 0)
		exclusiveOK(t, f.st.ReturnGift(f.buyGift(other, p).ID, other, "tenant:"+other))
		state(other, FriendNone)
		o := f.redeem(f.quickUser("stranger"), f.buyGift(other, p).Code)
		pending, paid = 0, 0
		state(other, FriendGift)
		exclusiveOK(t, f.st.CancelOrder(o.ID, "", "platform", ""))
		state(other, FriendNone)
		spent(10000)
		f.readyCard("two", "plus")
		o = f.redeem(f.quickUser("guest"), f.buyGift(other, p).Code)
		spent(20000)
		f.now = f.now.Add(7 * 24 * time.Hour)
		must(f.st.RefundOrder(o.ID, "", "platform"))
		spent(12500)
		pending = 250 // a quarter of the rebate is left
		state(other, FriendGift)
		f.giftBooks()
		// What either of them pays for later counts.
		help := f.product(Product{Name: "协助", Effect: EffectManual, Price: 10000})
		f.served(buyer, help)
		f.served(taker, help)
		state(buyer, FriendSoon)
		f.now = f.now.Add(8 * 24 * time.Hour)
		f.pass()
		state(buyer, FriendCounted)
		state(taker, FriendCounted)
		if v, err := f.st.Invite(boss); err != nil || v.Goal.Counted != 2 {
			t.Fatal(v, err)
		}
	}
}

func TestInviteRewardsArePaidOnce(t *testing.T) {
	f := newShop(t)
	boss, other := f.quickUser("boss"), f.quickUser("other")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	f.openGoal(FeatureOn)
	come := func(n int, by string) (last string) {
		for range n {
			f.n++
			last = f.friend(by, fmt.Sprint("friend", f.n))
			f.served(last, p)
		}
		return last
	}
	many := func() { // as if some servers did the same work
		t.Helper()
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if err := f.st.ShopPass(); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	first := come(1, boss)
	many()
	f.invited(boss, 0)
	f.now = f.now.Add(7 * day)
	many()
	v := f.invited(boss, 1, 1)
	if v.Rewards != 500 || v.Fresh == nil || !reflect.DeepEqual(*v.Fresh, InviteFresh{InviteStep{1, 500}, []int{1}}) {
		t.Fatalf("%+v", v)
	}
	f.wallet(boss, 0, 1000+500)
	e, err := f.st.WalletEntries(boss, 0, 1)
	exclusiveOK(t, err)
	if e[0].Kind != "rebate" || e[0].Note != "邀请满 1 位好友" || e[0].Bonus != 500 || e[0].Actor != "system" {
		t.Fatalf("%+v", e[0])
	}
	// The same friend goes on buying.
	f.served(first, p)
	f.now = f.now.Add(7 * day)
	many()
	f.invited(boss, 1, 1)
	f.wallet(boss, 0, 2500)

	// Two steps at once, and nobody else gets anything.
	come(4, boss)
	come(1, other)
	f.now = f.now.Add(7 * day)
	many()
	v = f.invited(boss, 5, 1, 3, 5)
	if !reflect.DeepEqual(*v.Fresh, InviteFresh{InviteStep{5, 3500}, []int{1, 2, 3}}) {
		t.Fatalf("%+v", v.Fresh)
	}
	f.wallet(boss, 0, 2500+4000+3000)
	f.wallet(other, 0, 1500)
	f.invited(other, 1, 1)

	// Another need or amount for a step that was paid changes nothing for those who have it.
	if due := f.goal(func(in *InviteGoalInput) { in.Steps[1] = InviteStep{2, 9000}; in.Steps[2] = InviteStep{4, 9900} }); due != (InviteDue{}) {
		t.Fatal(due)
	}
	many()
	f.invited(boss, 5, 1, 3, 5)
	f.wallet(boss, 0, 9500)
	// Nor does taking a step away and back.
	f.goal(func(in *InviteGoalInput) { in.Steps[0] = InviteStep{} })
	f.invited(boss, 5, 1, 3, 5)
	if due := f.goal(func(in *InviteGoalInput) { in.Steps[0] = InviteStep{1, 700} }); due != (InviteDue{}) {
		t.Fatal(due)
	}
	// The last step comes nearer: that pays at once, as was said.
	if due := f.goal(func(in *InviteGoalInput) { in.Steps[3] = InviteStep{5, 5000} }); due != (InviteDue{1, 5000}) {
		t.Fatal(due)
	}
	f.wallet(boss, 0, 14500)
	many()
	f.invited(boss, 5, 1, 3, 5, 5)
	f.wallet(boss, 0, 14500)
}

func TestInviteRewardSettlesWhatIsOwed(t *testing.T) {
	f := newShop(t)
	boss := f.quickUser("boss")
	f.readyCard("one", "plus")
	u := f.friend(boss, "alice")
	p := f.plus(10000)
	f.fund(u, 10000, 0)
	o := f.buy(u, p, "")
	f.now = f.now.Add(7 * day)
	f.pass() // still closed
	f.wallet(boss, 0, 1000)
	f.buy(boss, f.product(Product{Name: "一件", Effect: EffectManual, Price: 1000}), "")
	_, err := f.st.RefundOrder(o.ID, "", "platform")
	exclusiveOK(t, err)
	owed := must(f.st.Wallet(boss)).Owed // three weeks of four
	if owed != 750 {
		t.Fatal(owed)
	}
	big := f.product(Product{Name: "两件", Effect: EffectManual, Price: 5000})
	f.served(u, big)
	f.openGoal(FeatureOn)
	f.now = f.now.Add(7 * day)
	f.pass()
	// 5.00 of rebate and 5.00 of reward, less 7.50.
	f.wallet(boss, 0, 250)
	if w := must(f.st.Wallet(boss)); w.Owed != 0 {
		t.Fatal(w)
	}
	e, err := f.st.WalletEntries(boss, 0, 2)
	exclusiveOK(t, err)
	if e[0].Note != "邀请满 1 位好友，已抵扣待扣回的 2.50 元" || e[1].Note != "好友下单返利，已抵扣待扣回的 5.00 元" {
		t.Fatalf("%+v", e)
	}
	f.invited(boss, 1, 1)
}

func TestInviteRewardsWaitForASuspendedUser(t *testing.T) {
	f := newShop(t)
	boss, admin := f.quickUser("boss"), f.quickUser("admin")
	exclusiveOK(t, f.exec(`UPDATE tenants SET is_admin=1 WHERE id=?`, admin))
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	f.served(f.friend(boss, "alice"), p)
	f.served(f.friend(admin, "bob"), p)
	f.now = f.now.Add(7 * day)
	f.pass()
	f.setStatus(boss, "suspended")
	if due := f.openGoal(FeatureOn); due != (InviteDue{}) {
		t.Fatal(due)
	}
	f.pass()
	f.wallet(boss, 0, 1000)
	f.setStatus(boss, "active")
	f.pass()
	f.wallet(boss, 0, 1500)
	f.invited(boss, 1, 1)
	f.wallet(admin, 0, 1000)
	if v := must(f.st.Invite(admin)); v.Goal != nil {
		t.Fatal("an administrator is invited to invite")
	}
}

// Closed is as if there were nothing of it, for everybody to whom it is closed.
func TestClosedInviteGoalChangesNothing(t *testing.T) {
	f := newShop(t)
	u, insider := f.quickUser("alice"), f.quickUser("bob")
	exclusiveOK(t, f.exec(`UPDATE tenants SET insider=1 WHERE id=?`, insider))
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	for i, by := range []string{u, u, insider, insider} {
		f.served(f.friend(by, fmt.Sprint("friend", i)), p)
		f.served(by, p) // for a code of their own
	}
	f.now = f.now.Add(7 * day)
	f.pass()
	page := func(u string) string {
		t.Helper()
		a, err := json.Marshal(must(f.st.Invite(u)))
		exclusiveOK(t, err)
		b, err := json.Marshal(must(f.st.Shop(u)))
		exclusiveOK(t, err)
		return string(a) + string(b)
	}
	before, theirs := page(u), page(insider)
	if strings.Contains(before, "goal") || !strings.Contains(before, `"Invite":null`) {
		t.Fatal(before)
	}
	rows := f.rows()
	for range 3 {
		f.pass()
		exclusiveOK(t, f.st.SeenInvite(u, InviteNear, []int{2}))
		exclusiveOK(t, f.st.SeenInvite(u, InviteGot, []int{1, 2}))
	}
	if !slices.Equal(rows, f.rows()) {
		t.Fatal("something was written")
	}
	// Everything can be prepared while it is closed.
	if due := f.goal(func(in *InviteGoalInput) { in.Min, in.Steps[0] = 100, InviteStep{1, 800} }); due != (InviteDue{}) {
		t.Fatal(due)
	}
	f.pass()
	if page(u) != before || page(insider) != theirs {
		t.Fatal("not the same while it is closed")
	}
	if due := f.openGoal(FeatureInsiders); due != (InviteDue{1, 800}) {
		t.Fatal(due)
	}
	f.pass()
	if page(u) != before || page(insider) == theirs {
		t.Fatal("open to the wrong ones")
	}
	f.wallet(u, 0, 2000)
	f.wallet(insider, 0, 2800)
	f.openGoal(FeatureOff)
	f.served(f.friend(insider, "late"), p)
	f.now = f.now.Add(7 * day)
	f.pass()
	f.wallet(insider, 0, 3800) // the rebate alone
	if v := must(f.st.Invite(insider)); v.Goal != nil || v.Earned != 3000 {
		t.Fatalf("%+v", v)
	}
	// Open again, what has come meanwhile counts, and nothing is paid again.
	if due := f.openGoal(FeatureOn); due != (InviteDue{2, 800 + 1000}) {
		t.Fatal(due)
	}
	f.invited(insider, 3, 1, 3)
	f.invited(u, 2, 1)
}

func TestInviteGoalSettings(t *testing.T) {
	f := newShop(t)
	boss := f.quickUser("boss")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	f.served(f.friend(boss, "alice"), p)
	f.now = f.now.Add(7 * day)
	f.pass()
	v := f.goals()
	if v.Open != FeatureOff || v.Min != 5000 || v.Steps != [4]InviteStep{{1, 500}, {3, 1000}, {5, 2000}, {10, 5000}} {
		t.Fatalf("%+v", v)
	}
	// Who will count is counted before it is open.
	if v.Sum != (InviteStats{Joined: 1, Counted: 1, Rebates: 1000, Spent: 10000}) || len(v.Users) != 1 || *v.Users[0].Next != (InviteStep{3, 1000}) {
		t.Fatalf("%+v", v)
	}
	good := InviteGoalInput{FeatureOn, v.Min, v.Steps}
	rows := f.rows()
	due, err := f.st.TryInviteGoal(good, v.Version)
	exclusiveOK(t, err)
	if due != (InviteDue{1, 500}) || !slices.Equal(rows, f.rows()) {
		t.Fatal("trying is not free", due)
	}
	for _, wrong := range []InviteDue{{}, {1, 499}, {2, 500}, {0, 500}} {
		wantCode(t, f.st.SaveInviteGoal(good, v.Version, wrong, "platform"), "goal_due")
	}
	for name, change := range map[string]func(*InviteGoalInput){
		"open":     func(in *InviteGoalInput) { in.Open = 3 },
		"closed":   func(in *InviteGoalInput) { in.Open = -1 },
		"min":      func(in *InviteGoalInput) { in.Min = -1 },
		"max":      func(in *InviteGoalInput) { in.Min = 10_000_001 },
		"no need":  func(in *InviteGoalInput) { in.Steps[1].Need = 0 },
		"no money": func(in *InviteGoalInput) { in.Steps[1].Amount = 0 },
		"debt":     func(in *InviteGoalInput) { in.Steps[1].Amount = -5 },
		"typo":     func(in *InviteGoalInput) { in.Steps[3].Amount = 100_001 },
		"same":     func(in *InviteGoalInput) { in.Steps[1].Need = 1 },
		"down":     func(in *InviteGoalInput) { in.Steps[1] = InviteStep{}; in.Steps[2].Need = 1 },
		"nothing":  func(in *InviteGoalInput) { in.Steps = [4]InviteStep{} },
	} {
		in := good
		change(&in)
		if err := f.st.SaveInviteGoal(in, v.Version, InviteDue{}, "platform"); err == nil || !strings.HasPrefix(err.Error(), ErrInvalid.Error()) {
			t.Fatal(name, err)
		}
		if _, err := f.st.TryInviteGoal(in, v.Version); err == nil {
			t.Fatal(name)
		}
	}
	if !slices.Equal(rows, f.rows()) {
		t.Fatal("a refusal left something")
	}
	exclusiveOK(t, f.st.SaveInviteGoal(good, v.Version, due, "platform"))
	f.wallet(boss, 0, 1500) // paid with the save, not some seconds later
	wantCode(t, f.st.SaveInviteGoal(good, v.Version, due, "platform"), "goal_changed")
	_, err = f.st.TryInviteGoal(good, v.Version)
	wantCode(t, err, "goal_changed")
	if v = f.goals(); v.Version != 1 || v.Open != FeatureOn || v.Sum.Rewards != 500 || v.Sum.Paid != 1 {
		t.Fatalf("%+v", v)
	}
	logs, err := f.st.queryIDs(`SELECT detail FROM audit_logs WHERE action='invite.goal'`)
	exclusiveOK(t, err)
	if !slices.Equal(logs, []string{"所有人 · 满 1 位 5.00 元 · 满 3 位 10.00 元 · 满 5 位 20.00 元 · 满 10 位 50.00 元 · 实付满 50.00 元 · 发给 1 人，共 5.00 元"}) {
		t.Fatal(logs)
	}
	// Two pages decide at once: one of them does.
	var wg sync.WaitGroup
	var mu sync.Mutex
	saved := 0
	for i := range 20 {
		wg.Go(func() {
			in := good
			in.Min = int64(i)
			if f.st.SaveInviteGoal(in, 1, InviteDue{}, "platform") == nil {
				mu.Lock()
				saved++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if saved != 1 || f.goals().Version != 2 {
		t.Fatal(saved)
	}
	// The settings of the shop have no word about it and leave it alone.
	set := must(f.st.ShopSettings())
	exclusiveOK(t, f.st.SaveShopSettings(set, "platform"))
	if v = f.goals(); v.Open != FeatureOn || v.Version != 2 {
		t.Fatalf("%+v", v)
	}
}

func TestInviteNews(t *testing.T) {
	f := newShop(t)
	boss := f.quickUser("boss")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	code, err := f.st.CreateInvite(InviteInput{TenantID: boss}, "platform")
	exclusiveOK(t, err)
	come := func(n int) {
		for range n {
			f.n++
			f.served(f.friend(boss, fmt.Sprint("friend", f.n)), p)
		}
	}
	says := func(want *InviteNews) {
		t.Helper()
		got := must(f.st.Shop(boss)).Invite
		if (got == nil) != (want == nil) || !reflect.DeepEqual(got, want) {
			t.Fatalf("%+v, want %+v", got, want)
		}
	}
	later := func() { f.now = f.now.Add(7 * day); f.pass() }
	f.openGoal(FeatureOn)
	says(nil) // one is missing to the first step, but that is so for everybody
	come(1)
	says(nil)
	later()
	says(&InviteNews{InviteFresh{InviteStep{1, 500}, []int{1}}, InviteGot})
	exclusiveOK(t, f.st.SeenInvite(boss, InviteGot, []int{2, 3, 4}))
	says(&InviteNews{InviteFresh{InviteStep{1, 500}, []int{1}}, InviteGot})
	exclusiveOK(t, f.st.SeenInvite(boss, InviteGot, []int{1}))
	says(nil) // two are missing
	come(1)
	says(&InviteNews{InviteFresh{InviteStep{3, 1000}, []int{2}}, InviteNear}) // who waits is as good as there
	exclusiveOK(t, f.st.UpdateInvite(code, InviteInput{}, false, "platform"))
	says(nil)
	if v := f.invited(boss, 1, 1); v.Code != "" || v.Served {
		t.Fatalf("%+v", v)
	}
	exclusiveOK(t, f.st.UpdateInvite(code, InviteInput{}, true, "platform"))
	if v := f.invited(boss, 1, 1); v.Code != code {
		t.Fatalf("%+v", v)
	}
	exclusiveOK(t, f.st.SeenInvite(boss, InviteNear, []int{2}))
	exclusiveOK(t, f.st.SeenInvite(boss, InviteNear, []int{2}))
	says(nil)
	later()
	says(nil)
	come(3)
	later()
	says(&InviteNews{InviteFresh{InviteStep{5, 3000}, []int{2, 3}}, InviteGot}) // both at once
	exclusiveOK(t, f.st.SeenInvite(boss, InviteGot, []int{2}))
	says(&InviteNews{InviteFresh{InviteStep{5, 2000}, []int{3}}, InviteGot}) // the page did not know of the second
	exclusiveOK(t, f.st.SeenInvite(boss, InviteGot, []int{3}))
	come(4)
	says(&InviteNews{InviteFresh{InviteStep{10, 5000}, []int{4}}, InviteNear})
	come(1)
	says(nil)
	later()
	exclusiveOK(t, f.st.SeenInvite(boss, InviteGot, []int{4}))
	says(nil)
	if v := f.invited(boss, 10, 1, 3, 5, 10); v.Fresh != nil || v.Rewards != 8500 {
		t.Fatalf("%+v", v)
	}
	for kind, steps := range map[string][]int{"else": {1}, InviteGot: {}, InviteNear: {1, 2, 3, 4, 5}} {
		if err := f.st.SeenInvite(boss, kind, steps); err == nil {
			t.Fatal(kind, steps)
		}
	}
	// The client has no field for it.
	if v, err := f.st.ClientShop(boss); err != nil || v.Invite != nil {
		t.Fatal(v.Invite, err)
	}
}

// A step that was reached after the page was made is still news, also if it needs fewer
// friends than those that the page spoke of.
func TestOnlyWhatWasShownIsSeen(t *testing.T) {
	f := newShop(t)
	boss := f.quickUser("boss")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	f.goal(func(in *InviteGoalInput) {
		in.Open, in.Steps = FeatureOn, [4]InviteStep{{}, {}, {3, 1000}, {}}
	})
	for i := range 3 {
		f.served(f.friend(boss, fmt.Sprint("friend", i)), p)
	}
	f.now = f.now.Add(7 * day)
	f.pass()
	page := f.invited(boss, 3, 3).Fresh
	if due := f.goal(func(in *InviteGoalInput) { in.Steps[0] = InviteStep{1, 500} }); due != (InviteDue{1, 500}) {
		t.Fatal(due)
	}
	exclusiveOK(t, f.st.SeenInvite(boss, InviteGot, page.Steps))
	if got := f.invited(boss, 3, 1, 3).Fresh; !reflect.DeepEqual(got, &InviteFresh{InviteStep{1, 500}, []int{1}}) {
		t.Fatalf("%+v", got)
	}
}

// What was paid stays what was paid, whatever becomes of those who got it.
func TestInviteSumsOutliveTheInviter(t *testing.T) {
	f := newShop(t)
	boss, other := f.quickUser("boss"), f.quickUser("other")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	f.openGoal(FeatureOn)
	f.served(f.friend(boss, "alice"), p)
	f.served(f.friend(other, "bob"), p)
	f.now = f.now.Add(7 * day)
	f.pass()
	before := f.goals().Sum
	if before != (InviteStats{Joined: 2, Counted: 2, Rewards: 1000, Rebates: 2000, Spent: 20000, Paid: 2}) {
		t.Fatalf("%+v", before)
	}
	exclusiveOK(t, f.exec(`UPDATE tenants SET is_admin=1 WHERE id=?`, boss))
	f.served(f.friend(boss, "carol"), p)
	f.now = f.now.Add(7 * day)
	f.pass()
	v := f.goals()
	if v.Sum != (InviteStats{Joined: 3, Counted: 2, Rewards: 1000, Rebates: 3000, Spent: 30000, Paid: 2}) || len(v.Users) != 2 {
		t.Fatalf("%+v", v)
	}
	for _, u := range v.Users {
		if u.Rewards != 500 || u.Counted != 1 || (u.Next == nil) != (u.ID == boss) {
			t.Fatalf("%+v", u)
		}
	}
	// Also if nobody is left whom they have invited.
	exclusiveOK(t, f.exec(`UPDATE tenants SET invited_by='' WHERE invited_by=?`, boss))
	if v = f.goals(); v.Sum.Rewards != 1000 || v.Sum.Rebates != 3000 || v.Sum.Paid != 2 || len(v.Users) != 1 {
		t.Fatalf("%+v", v)
	}
}

// Whatever makes a friend count, the next regular work notices it. Nothing has to start
// again for that, and doing it once is enough.
func TestPayInvitesMissesNothing(t *testing.T) {
	f := newShop(t)
	boss, other := f.quickUser("boss"), f.quickUser("other")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	come := func(by string) {
		f.n++
		f.served(f.friend(by, fmt.Sprint("friend", f.n)), p)
	}
	counts := func(user string, want int64) {
		t.Helper()
		f.pass()
		rows := f.rows()
		f.pass()
		if !slices.Equal(rows, f.rows()) {
			t.Fatal("once was not enough")
		}
		var got int64
		exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM invite_counts WHERE tenant_id=?`, user).Scan(&got))
		if got != want {
			t.Fatalf("%d friends, want %d", got, want)
		}
		f.goalBooks()
	}
	week := func() { f.now = f.now.Add(7 * day) }
	come(boss)
	week()
	f.openGoal(FeatureOn)
	counts(boss, 1)
	come(boss)
	counts(boss, 1)
	week()
	counts(boss, 2)
	// Paid while its inviter could not get rewards, for each reason.
	for i, change := range [][2]func(){
		{func() { f.setStatus(boss, "suspended") }, func() { f.setStatus(boss, "active") }},
		{func() { exclusiveOK(t, f.exec(`UPDATE tenants SET is_admin=1 WHERE id=?`, boss)) }, func() { exclusiveOK(t, f.exec(`UPDATE tenants SET is_admin=0 WHERE id=?`, boss)) }},
		{func() { f.openGoal(FeatureInsiders) }, func() { exclusiveOK(t, f.exec(`UPDATE tenants SET insider=1 WHERE id=?`, boss)) }},
		{func() { f.openGoal(FeatureOff) }, func() { f.openGoal(FeatureOn) }},
	} {
		come(boss)
		change[0]()
		week()
		counts(boss, int64(2+i))
		change[1]()
		counts(boss, int64(3+i))
	}
	// The least payment goes down, and somebody invites for the first time.
	small := f.product(Product{Name: "小", Effect: EffectManual, Price: 2000})
	f.served(f.friend(boss, "small"), small)
	week()
	counts(boss, 6)
	f.goal(func(in *InviteGoalInput) { in.Min = 2000 })
	counts(boss, 7)
	come(other)
	week()
	counts(other, 1)
	// A pass that fails is done again.
	come(other)
	week()
	exclusiveOK(t, f.exec(`CREATE TRIGGER broken BEFORE INSERT ON invite_counts BEGIN SELECT RAISE(ABORT,'broken'); END`))
	if f.st.ShopPass() == nil {
		t.Fatal("nothing failed")
	}
	exclusiveOK(t, f.exec(`DROP TRIGGER broken`))
	counts(other, 2)
	// An earlier server paid the rebate of a renewal before that was delivered. It
	// counts once it is, though no rebate is paid then.
	f.readyCard("one", "plus")
	u := f.friend(other, "renews")
	f.fund(u, 0, 10000)
	o := f.buy(u, f.plus(10000), "")
	f.fund(u, 5000, 0)
	next := f.buy(u, f.renewal(5000), o.ID)
	exclusiveOK(t, f.exec(`INSERT INTO rebates(order_id,tenant_id,amount,due_at,status) VALUES(?,?,500,?,'paid')`, next.ID, other, f.unix(0)))
	counts(other, 2)
	f.readyCard("two", "plus")
	f.now = f.now.Add(28 * day)
	f.renewTokens()
	exclusiveOK(t, f.st.DispatchShop())
	if got := f.order(next.ID).Status; got != OrderActive {
		t.Fatal(got)
	}
	counts(other, 3)
	// Somebody is bound to an inviter only later.
	late := f.quickUser("late")
	f.served(late, p)
	exclusiveOK(t, f.exec(`UPDATE tenants SET invited_by=? WHERE id=?`, other, late))
	week()
	counts(other, 3) // no rebate, so it does not count
	f.served(late, p)
	counts(other, 3)
	week()
	counts(other, 4)
}

// The page says the same as the list below it, also before the next regular work.
func TestInvitePageAgreesWithItself(t *testing.T) {
	f := newShop(t)
	boss := f.quickUser("boss")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	f.openGoal(FeatureInsiders)
	for i := range 2 {
		f.served(f.friend(boss, fmt.Sprint("friend", i)), p)
	}
	f.now = f.now.Add(7 * day)
	f.pass()
	exclusiveOK(t, f.exec(`UPDATE tenants SET insider=1 WHERE id=?`, boss))
	v := f.invited(boss, 0)
	if len(v.Soon) != 2 || v.Friends[0].State != FriendSoon || v.Friends[1].State != FriendSoon {
		t.Fatalf("%+v", v)
	}
	f.pass()
	if v = f.invited(boss, 2, 1); len(v.Soon) != 0 {
		t.Fatalf("%+v", v)
	}
}

// Rebates and rewards are paid while the administrator looks. Every page is from before
// or from after that, never from both.
func TestInviteGoalsAreOfOneMoment(t *testing.T) {
	f := newShop(t)
	boss := f.quickUser("boss")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	f.openGoal(FeatureOn)
	rounds := 60
	if raceEnabled {
		rounds = 15
	}
	for i := range rounds {
		exclusiveOK(t, f.exec(`DELETE FROM invite_rewards`))
		exclusiveOK(t, f.exec(`DELETE FROM invite_counts`))
		exclusiveOK(t, f.exec(`UPDATE rebates SET status='void'`))
		exclusiveOK(t, f.exec(`UPDATE tenants SET invited_by='' WHERE invited_by<>''`))
		boss = f.quickUser(fmt.Sprint("boss", i)) // nobody gets the same reward twice
		f.served(f.friend(boss, fmt.Sprint("friend", i)), p)
		f.now = f.now.Add(7 * day)
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := f.st.ShopPass(); err != nil {
				t.Error(err)
			}
		})
		for range 4 {
			wg.Go(func() {
				for range 5 {
					v, err := f.st.InviteGoals()
					if err != nil {
						t.Error(err)
						return
					}
					n := v.Sum
					next := int64(1)
					if n.Counted == 1 {
						next = 3
					}
					// The rebate, then the reward: three moments and nothing in between.
					ok := n.Counted+n.Waiting == 1 && (n.Counted == 1) == (n.Rebates == 1000) && (n.Rewards == 0 || n.Counted == 1)
					if !ok || len(v.Users) != 1 || v.Users[0].InviteStats != n || v.Users[0].Next.Need != next {
						t.Errorf("%+v %+v", n, v.Users)
					}
				}
			})
		}
		wg.Wait()
		if t.Failed() {
			return
		}
	}
}

// With 10000 friends of one inviter no query may go through all of them, or all of their
// orders, for each one. That took 7 s for the console once, and without end for the
// regular work, and nobody else can use the database meanwhile. As it should be it is a
// small part of a second, so there is room for a slow computer.
func TestInviteWorkWithManyFriends(t *testing.T) {
	if raceEnabled {
		t.Skip("a matter of time")
	}
	f := newShop(t)
	boss := f.quickUser("boss")
	o := f.served(f.friend(boss, "first"), f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000}))
	for _, q := range []string{
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10000)
 INSERT INTO tenants(id,name,username,password_hash,invited_by,created_at) SELECT 'ten_'||i,'n'||i,'n'||i,'x',o.tenant_id,i FROM n JOIN (SELECT invited_by AS tenant_id FROM tenants WHERE name='first') o`,
		`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<19999)
 INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,paid_at,idem)
 SELECT 'ord_'||i,'ten_'||(i%10000+1),product_id,name,effect,plan,days,rebate_bp,CASE WHEN i%4=0 THEN cash ELSE 100 END,bonus,status,paid_at,'i'||i FROM n JOIN shop_orders o ON o.id='` + o.ID + `'`,
		`INSERT INTO rebates(order_id,tenant_id,amount,due_at,status) SELECT o.id,t.invited_by,1,o.seq,'paid' FROM shop_orders o JOIN tenants t ON t.id=o.tenant_id WHERE o.id<>'` + o.ID + `'`,
	} {
		exclusiveOK(t, f.exec(q))
	}
	start := time.Now()
	quick := func(what string, do func()) {
		t.Helper()
		do()
		if took := time.Since(start); took > 3*time.Second {
			t.Fatal(what, took)
		}
		start = time.Now()
	}
	quick("the console, closed", func() {
		if v := f.goals().Sum; v.Joined != 10001 || v.Counted != 2500 {
			t.Fatalf("%+v", v)
		}
	})
	quick("opening", func() { f.openGoal(FeatureOn) })
	quick("the regular work", func() { exclusiveOK(t, f.st.payInvites()) })
	quick("the page of the inviter", func() {
		if v := must(f.st.Invite(boss)); v.Goal.Counted != 2500 || len(v.Goal.Friends) != friendPage {
			t.Fatal(v.Goal.Counted)
		}
	})
	quick("the first page", func() { must(f.st.Shop(boss)) })
	quick("the console", func() { f.goals() })

	// The same with a gift code from each of them.
	exclusiveOK(t, f.exec(`INSERT INTO gift_codes(id,code_hash,tail,buyer_id,product_id,name,plan,days,cash,status,order_id,idem,created_at)
 SELECT 'gft_'||t.id,t.id,'x',t.id,o.product_id,'x','plus',28,100,'redeemed',(SELECT id FROM shop_orders WHERE tenant_id=t.id ORDER BY seq DESC LIMIT 1),t.id,0 FROM tenants t JOIN shop_orders o ON o.id=? WHERE t.invited_by=?`, o.ID, boss))
	start = time.Now()
	quick("the regular work with gifts", func() { exclusiveOK(t, f.st.payInvites()) })
	quick("the page of the inviter with gifts", func() {
		if v := must(f.st.Invite(boss)); v.Goal.Counted != 2500 || len(v.Goal.Friends) != friendPage {
			t.Fatal(v.Goal.Counted)
		}
	})
	quick("the first page with gifts", func() { must(f.st.Shop(boss)) })
	quick("the console with gifts", func() { f.goals() })
}

// Somebody without a code who has an account already does not need to buy one.
func TestInviteWithoutACode(t *testing.T) {
	f := newShop(t)
	f.openGoal(FeatureOn)
	u := f.user("alice", "")
	if v := f.invited(u, 0); v.Code != "" || v.Served || len(v.Steps) != 4 {
		t.Fatalf("%+v", v)
	}
	exclusiveOK(t, f.exec(`UPDATE tenants SET user_kind=? WHERE id=?`, UserKindExclusive, u))
	exclusiveOK(t, f.st.AssignExclusive(f.readyCard("one", "plus").ID, u, "platform"))
	if v := f.invited(u, 0); !v.Served {
		t.Fatalf("%+v", v)
	}
	f.fund(u, 10000, 0)
	f.buy(u, f.plus(10000), "") // waits, and brings a code with it
	if v := f.invited(u, 0); v.Served {
		t.Fatalf("%+v", v)
	}
	f.readyCard("two", "plus")
	exclusiveOK(t, f.st.DispatchShop())
	v := f.invited(u, 0)
	if v.Code == "" || v.Served {
		t.Fatalf("%+v", v)
	}
	f.user("bob", v.Code)
	one := int64(1)
	for change, in := range map[string]InviteInput{"used up": {MaxUses: one}, "over": {ExpiresAt: f.unix(time.Second)}} {
		exclusiveOK(t, f.st.UpdateInvite(v.Code, in, true, "platform"))
		at := f.now
		f.now = f.now.Add(2 * time.Second)
		if got := f.invited(u, 0); got.Code != "" {
			t.Fatal(change)
		}
		f.now = at
	}
}

func TestInviteTablesAreAdded(t *testing.T) {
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
	boss := f.quickUser("boss")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	f.served(f.friend(boss, "alice"), p)
	f.now = f.now.Add(7 * day)
	f.pass()
	tables := []string{"invite_steps", "invite_counts", "invite_rewards", "invite_quiet"}
	before := f.rows(tables...)
	for _, name := range tables {
		exclusiveOK(t, f.exec(`DROP TABLE `+name))
	}
	exclusiveOK(t, f.st.Close())
	f = open(f.now)
	if len(schemaColumns(t, f.st.db)) != len(want) || !slices.Equal(before, f.rows(tables...)) {
		t.Fatal("not the same database with four more tables")
	}
	f.goal(func(in *InviteGoalInput) { in.Open, in.Steps[0].Amount = FeatureOn, 600 })
	f.wallet(boss, 0, 1600)
	exclusiveOK(t, f.st.Close())
	f = open(f.now) // nothing goes back to the start
	if a := f.goals(); a.Open != FeatureOn || a.Version != 1 || a.Steps[0].Amount != 600 {
		t.Fatalf("%+v", a)
	}
	// An older server goes on: it pays rebates and knows nothing of friends.
	for i := range 2 {
		f.served(f.friend(boss, fmt.Sprint("friend", i)), p)
	}
	f.now = f.now.Add(7 * day)
	for range 2 {
		more, err := f.st.payRebate()
		exclusiveOK(t, err)
		if !more {
			t.Fatal("no rebate")
		}
	}
	f.wallet(boss, 0, 3600)
	exclusiveOK(t, f.st.Close())
	f = open(f.now)
	f.pass()
	f.pass()
	f.invited(boss, 3, 1, 3)
	f.wallet(boss, 0, 4600)
	// It also deletes a user who has never had a balance.
	lone := f.friend(boss, "lone")
	exclusiveOK(t, f.exec(`INSERT INTO invite_quiet(tenant_id,step) VALUES(?,1)`, lone))
	exclusiveOK(t, f.exec(`INSERT INTO invite_counts(friend_id,tenant_id,order_id,at) VALUES(?,?,'x',1)`, lone, boss))
	exclusiveOK(t, f.exec(`DELETE FROM tenants WHERE id=?`, lone))
	exclusiveOK(t, f.st.Close())
}

// Every statement and commit fails once, in turn. Then the server goes on, like
// after a restart or as if nothing had been, and everything is paid once.
func TestInviteRewardsSurviveEveryFault(t *testing.T) {
	key, err := vault.New(make([]byte, 32))
	exclusiveOK(t, err)
	dir := t.TempDir()
	base := filepath.Join(dir, "base.db")
	st, err := Open(base, key)
	exclusiveOK(t, err)
	f := &shopFixture{poolFixture: &poolFixture{t: t, st: st, now: time.Now()}}
	st.SetClock(func() time.Time { return f.now })
	boss, other := f.quickUser("boss"), f.quickUser("other")
	p := f.product(Product{Name: "一件", Effect: EffectManual, Price: 10000})
	for i := range 4 {
		f.served(f.friend([]string{boss, boss, boss, other}[i], fmt.Sprint("friend", i)), p)
	}
	f.now = f.now.Add(7 * day)
	exclusiveOK(t, st.Close())
	image, err := os.ReadFile(base)
	exclusiveOK(t, err)
	for name, run := range map[string]func(w *crashWorld){
		"the work of the shop": func(w *crashWorld) {
			w.faults.at, w.faults.n = 0, 0
			w.openGoal(FeatureOn) // before any rebate is paid
		},
		"opening": func(w *crashWorld) {
			at := w.faults.at
			w.faults.at = 0
			w.pass()
			w.faults.n, w.faults.at = 0, at
			in := InviteGoalInput{FeatureOn, 5000, [4]InviteStep{{1, 500}, {3, 1000}, {5, 2000}, {10, 5000}}}
			for {
				err := w.st.SaveInviteGoal(in, 0, InviteDue{2, 2000}, "platform")
				if w.after(err) {
					continue
				}
				if DenialCode(err) != "goal_changed" { // it had worked, only the answer was lost
					exclusiveOK(t, err)
				}
				break
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			tried, stride := 0, 1
			if raceEnabled {
				stride = 7
			}
			for i, crash := range []bool{true, false} {
				for at := 1 + i*stride/2; ; at += stride {
					plan := &faults{at: at, crash: crash}
					w := &crashWorld{shopFixture: &shopFixture{poolFixture: &poolFixture{t: t, now: f.now}}, path: filepath.Join(dir, "try.db"), key: key, faults: plan}
					for _, end := range []string{"", "-wal", "-shm"} {
						_ = os.Remove(w.path + end)
					}
					exclusiveOK(t, os.WriteFile(w.path, image, 0o600))
					w.boot()
					run(w)
					if name == "the work of the shop" {
						plan.n, plan.at = 0, at
						for w.after(w.st.ShopPass()) {
						}
					}
					hit := plan.hit
					plan.at = 0
					w.pass()
					w.pass()
					w.invited(boss, 3, 1, 3)
					w.invited(other, 1, 1)
					w.wallet(boss, 0, 3000+1500)
					w.wallet(other, 0, 1000+500)
					_ = w.st.db.Close()
					if !hit {
						break
					}
					tried++
				}
			}
			if tried*stride < 40 {
				t.Fatal("only", tried)
			}
			t.Logf("%d faults", tried)
		})
	}
}

// goalWorld works out by itself who has to count and what has to be paid after the next
// regular work, from the plain rows. It shares nothing with the queries that do it.
type goalWorld struct {
	*shopFixture
	counted map[string]string // friend to inviter
	paid    map[string]string // user and step to need and amount
}

func (w *goalWorld) table(query string, into func(col []string)) {
	w.t.Helper()
	exclusiveOK(w.t, eachRow(w.st.db, query, func(rows *sql.Rows) error {
		cols, err := rows.Columns()
		if err != nil {
			return err
		}
		vals, ptr := make([]string, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptr[i] = &vals[i]
		}
		err = rows.Scan(ptr...)
		into(vals)
		return err
	}))
}

func (w *goalWorld) check(why string) {
	w.t.Helper()
	num := func(s string) (n int64) { fmt.Sscan(s, &n); return n }
	for more := true; more; { // that is the work before the one looked at here
		var err error
		more, err = w.st.payRebate()
		exclusiveOK(w.t, err)
	}
	set := w.goals()
	type person struct{ by, status, insider, admin string }
	people, rebates := map[string]person{}, map[string][2]string{}
	w.table(`SELECT id,invited_by,status,insider,is_admin FROM tenants`, func(c []string) { people[c[0]] = person{c[1], c[2], c[3], c[4]} })
	gets := func(id string) bool {
		p := people[id]
		return p.admin == "0" && p.status == "active" && (set.Open == FeatureOn || set.Open == FeatureInsiders && p.insider == "1")
	}
	w.table(`SELECT order_id,tenant_id,status FROM rebates`, func(c []string) { rebates[c[0]] = [2]string{c[1], c[2]} })
	soon := map[string]bool{}
	w.table(`SELECT id,tenant_id,status,cash,refunded_cash FROM shop_orders`, func(c []string) {
		by := people[c[1]].by
		rebate := rebates[c[0]]
		if by == "" || rebate[0] != by || !slices.Contains([]string{"active", "aftersale", "ended"}, c[2]) || num(c[3])-num(c[4]) < set.Min {
			return
		}
		if soon[c[1]] = soon[c[1]] || rebate[1] == "pending"; rebate[1] == "paid" && gets(by) && w.counted[c[1]] == "" {
			w.counted[c[1]] = by
		}
	})
	sums := map[string]int64{}
	for _, by := range w.counted {
		sums[by]++
	}
	for by, n := range sums {
		for i, step := range set.Steps {
			key := fmt.Sprint(by, ":", i+1)
			if gets(by) && step.Need > 0 && n >= step.Need && w.paid[key] == "" {
				w.paid[key] = fmt.Sprint(step.Need, "/", step.Amount)
			}
		}
	}
	w.pass() // once
	counted, paid := map[string]string{}, map[string]string{}
	w.table(`SELECT friend_id,tenant_id FROM invite_counts`, func(c []string) { counted[c[0]] = c[1] })
	w.table(`SELECT tenant_id||':'||step,need||'/'||amount FROM invite_rewards`, func(c []string) { paid[c[0]] = c[1] })
	if !maps.Equal(counted, w.counted) || !maps.Equal(paid, w.paid) {
		w.t.Fatalf("after %s:\ncounted %v\nwant    %v\npaid %v\nwant %v", why, counted, w.counted, paid, w.paid)
	}
	w.goalBooks()
	for id := range people {
		v, err := w.st.Invite(id)
		exclusiveOK(w.t, err)
		if (v.Goal != nil) != (people[id].admin == "0" && (set.Open == FeatureOn || set.Open == FeatureInsiders && people[id].insider == "1")) {
			w.t.Fatal("shown to the wrong ones after", why)
		}
		if v.Goal == nil {
			continue
		}
		var listed [2]int64
		for _, f := range v.Goal.Friends {
			switch f.State {
			case FriendCounted:
				listed[0]++
			case FriendSoon:
				listed[1]++
			}
		}
		if listed != [2]int64{v.Goal.Counted, int64(len(v.Goal.Soon))} || v.Goal.Counted != sums[id] {
			w.t.Fatalf("the page does not agree with its list after %s: %+v", why, v.Goal)
		}
	}
}

// Everything that can make a friend count happens at random. After each of it the next
// regular work has to come to what goalWorld has worked out.
func TestInviteWorkAgainstTheRows(t *testing.T) {
	seeds, happened := 8, map[string]int{}
	if raceEnabled {
		seeds = 2
	}
	for seed := range seeds {
		r := rand.New(rand.NewPCG(uint64(seed), 7))
		f := newShop(t)
		w := &goalWorld{f, map[string]string{}, map[string]string{}}
		var users, friends []string
		for i := range 3 {
			users = append(users, f.quickUser(fmt.Sprint("inviter", i)))
		}
		plus, renew := f.plus(10000), f.renewal(6000)
		small, big := f.product(Product{Name: "小", Effect: EffectManual, Price: 2000}), f.product(Product{Name: "大", Effect: EffectManual, Price: 7000})
		f.openGoal(FeatureOn)
		one := func(list []string) string { return list[r.IntN(len(list))] }
		orders := func(where string) []string { // of those who may buy
			ids, err := f.st.queryIDs(`SELECT o.id FROM shop_orders o JOIN tenants t ON t.id=o.tenant_id AND t.status='active' WHERE ` + where + ` ORDER BY o.seq`)
			exclusiveOK(t, err)
			return ids
		}
		for step := range 150 {
			why := ""
			active, err := f.st.queryIDs(`SELECT id FROM tenants WHERE name LIKE 'friend%' AND status='active' ORDER BY rowid`)
			exclusiveOK(t, err)
			switch n := r.IntN(20); {
			case n >= 4 && n < 10 && len(active) == 0:
				continue
			case n < 3 || len(friends) == 0:
				why = "a new user"
				friends = append(friends, f.quickUser(fmt.Sprint("friend", step)))
				if r.IntN(4) > 0 {
					why = "a friend"
					exclusiveOK(t, f.exec(`UPDATE tenants SET invited_by=? WHERE id=?`, one(users), friends[len(friends)-1]))
				}
			case n < 4:
				why = "bound later"
				exclusiveOK(t, f.exec(`UPDATE tenants SET invited_by=? WHERE id=? AND invited_by=''`, one(users), one(friends)))
			case n < 8:
				why = "bought"
				f.served(one(active), []Product{small, big}[r.IntN(2)])
			case n < 10:
				why = "waits for an account"
				u := one(active)
				f.fund(u, plus.Price, 0)
				o := f.buy(u, plus, "")
				if o.Status == OrderQueued && r.IntN(2) == 0 {
					why = "waits, its rebate paid by an earlier server"
					exclusiveOK(t, f.exec(`INSERT INTO rebates(order_id,tenant_id,amount,due_at,status) SELECT ?,invited_by,1000,1,'paid' FROM tenants WHERE id=? AND invited_by<>''`, o.ID, u))
				}
			case n < 11:
				ids := orders(`o.status='active' AND o.effect='exclusive' AND NOT EXISTS(SELECT 1 FROM shop_orders x WHERE x.parent_id=o.id AND x.status='queued')`)
				if len(ids) == 0 {
					continue
				}
				why = "renewed"
				o := f.order(one(ids))
				f.fund(o.TenantID, renew.Price, 0)
				next := f.buy(o.TenantID, renew, o.ID)
				if r.IntN(2) == 0 {
					why = "renewed, its rebate paid by an earlier server"
					exclusiveOK(t, f.exec(`INSERT INTO rebates(order_id,tenant_id,amount,due_at,status) SELECT ?,invited_by,600,1,'paid' FROM tenants WHERE id=? AND invited_by<>''`, next.ID, o.TenantID))
				}
			case n < 13:
				why = "delivered"
				f.readyCard(fmt.Sprint("card", step), "plus")
				f.renewTokens()
				exclusiveOK(t, f.st.DispatchShop())
			case n < 14:
				ids := orders(`o.status IN ('queued','active') AND o.effect='exclusive'`)
				if len(ids) == 0 {
					continue
				}
				why = "paid back"
				o := f.order(one(ids))
				var err error
				if o.Status == OrderQueued {
					err = f.st.CancelOrder(o.ID, "", "platform", "")
				} else {
					_, err = f.st.RefundOrder(o.ID, "", "platform")
				}
				exclusiveOK(t, err)
			case n < 15:
				why = "suspended or back"
				f.setStatus(one(append(users, friends...)), one([]string{"active", "active", "suspended"}))
			case n < 16:
				why = "insider or not"
				exclusiveOK(t, f.exec(`UPDATE tenants SET insider=1-insider WHERE id=?`, one(users)))
			case n < 17:
				why = "administrator or not"
				exclusiveOK(t, f.exec(`UPDATE tenants SET is_admin=CASE WHEN is_admin=0 AND ?=0 THEN 1 ELSE 0 END WHERE id=?`, r.IntN(3), one(users)))
			case n < 18:
				why = "other settings"
				f.goal(func(in *InviteGoalInput) { in.Open, in.Min = int64(r.IntN(3)), int64(r.IntN(3))*4000 })
				// Saving has paid already, by the rules that hold now.
			default:
				why = "time"
				f.now = f.now.Add([]time.Duration{time.Hour, 3 * day, 7 * day, 28 * day}[r.IntN(4)])
				f.renewTokens()
			}
			happened[why]++
			w.check(why)
		}
	}
	if len(happened) < 14 {
		t.Fatal("this proves too little", happened)
	}
}

// Anything may happen in any order. Friends never go back, rewards are paid once and
// what each of them pays is what was asked for at that moment.
func TestInviteRewardsAtRandom(t *testing.T) {
	seeds := 10
	if raceEnabled {
		seeds = 2
	}
	for seed := range seeds {
		r := rand.New(rand.NewPCG(uint64(seed), 24))
		f := newShop(t)
		users := []string{f.quickUser("a"), f.quickUser("b"), f.quickUser("c")}
		exclusiveOK(t, f.exec(`UPDATE tenants SET insider=1 WHERE id=?`, users[1]))
		products := []Product{f.plus(10000), f.product(Product{Name: "小", Effect: EffectManual, Price: 2000}), f.product(Product{Name: "大", Effect: EffectManual, Price: 7000})}
		var friends []string
		counted, paid := map[string]bool{}, map[string]string{}
		for step := range 120 {
			switch r.IntN(9) {
			case 0, 1:
				friends = append(friends, f.friend(users[r.IntN(3)], fmt.Sprint("f", step)))
			case 2, 3, 4:
				if len(friends) == 0 {
					break
				}
				u, p := friends[r.IntN(len(friends))], products[r.IntN(3)]
				f.fund(u, p.Price, 0)
				if o := f.buy(u, p, ""); p.Effect == EffectManual {
					exclusiveOK(t, f.st.CompleteOrder(o.ID, "", "platform"))
				}
			case 5:
				ids, err := f.st.queryIDs(`SELECT id FROM shop_orders WHERE status IN ('queued','active') AND effect='exclusive' ORDER BY seq`)
				exclusiveOK(t, err)
				if len(ids) == 0 {
					break
				}
				o := f.order(ids[r.IntN(len(ids))])
				if o.Status == OrderQueued {
					err = f.st.CancelOrder(o.ID, "", "platform", "")
				} else {
					_, err = f.st.RefundOrder(o.ID, "", "platform")
				}
				exclusiveOK(t, err)
			case 6:
				f.readyCard(fmt.Sprint("card", step), "plus")
				exclusiveOK(t, f.st.DispatchShop())
			case 7:
				f.setStatus(users[r.IntN(3)], []string{"active", "active", "suspended"}[r.IntN(3)])
			case 8:
				v := f.goals()
				in := InviteGoalInput{int64(r.IntN(3)), int64(r.IntN(3)) * 4000, [4]InviteStep{}}
				need := int64(0)
				for i := range in.Steps {
					need += 1 + r.Int64N(2)
					if in.Steps[i] = (InviteStep{need, 100 + r.Int64N(900)}); r.IntN(5) == 0 && i > 0 {
						in.Steps[i] = InviteStep{}
					}
				}
				rows := f.rows()
				due, err := f.st.TryInviteGoal(in, v.Version)
				exclusiveOK(t, err)
				if !slices.Equal(rows, f.rows()) {
					t.Fatal("trying left something")
				}
				var before, after int64
				sum := `SELECT COALESCE(sum(amount),0) FROM invite_rewards`
				exclusiveOK(t, f.st.db.QueryRow(sum).Scan(&before))
				exclusiveOK(t, f.st.SaveInviteGoal(in, v.Version, due, "platform"))
				exclusiveOK(t, f.st.db.QueryRow(sum).Scan(&after))
				if after-before != due.Amount {
					t.Fatal(before, after, due)
				}
			}
			f.now = f.now.Add([]time.Duration{time.Minute, 5 * time.Hour, 3 * day}[r.IntN(3)])
			f.pass()
			f.goalBooks()
			ids, err := f.st.queryIDs(`SELECT friend_id FROM invite_counts`)
			exclusiveOK(t, err)
			for id := range counted {
				if !slices.Contains(ids, id) {
					t.Fatal("a friend is gone")
				}
			}
			for _, id := range ids {
				counted[id] = true
			}
			rewards, err := f.st.queryIDs(`SELECT tenant_id||':'||step||'='||need||'/'||amount||'/'||at FROM invite_rewards`)
			exclusiveOK(t, err)
			now := map[string]string{}
			for _, v := range rewards {
				k, x, _ := strings.Cut(v, "=")
				now[k] = x
			}
			for k, x := range paid {
				if now[k] != x {
					t.Fatal("a reward has changed", k, x, now[k])
				}
			}
			paid = now
		}
		if seed == 0 && (len(counted) == 0 || len(paid) == 0) {
			t.Fatal("this proves nothing")
		}
	}
}
