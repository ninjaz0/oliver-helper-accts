package store

import (
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

var badIP = netip.MustParseAddr("203.0.113.7")

// goOn has the user of a computer choose to go on in spite of a low score.
func (f *shopFixture) goOn(user, device, card string) error {
	f.t.Helper()
	held, err := f.st.IPHoldsOf(device)
	exclusiveOK(f.t, err)
	in := IPContinue{DeviceID: device, TenantID: user, CardID: card, Addr: badIP, Actor: "tenant:" + user}
	if len(held) > 0 {
		in.HeldAt = held[0].HeldAt
	}
	return f.st.ContinueIP(in)
}

func (f *shopFixture) use(user, device, card string, from, to time.Duration) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.RecordIPUse(IPUse{DeviceID: device, TenantID: user, CardID: card, Addr: badIP, Score: 41, From: f.now.Add(from), To: f.now.Add(to)}))
}

func (f *shopFixture) uses() (n int) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT count(*) FROM ip_uses`).Scan(&n))
	return n
}

func TestGoingOnEndsThePause(t *testing.T) {
	f, u, d, o := ipShop(t)
	f.pause(u, d, IPScore)
	exclusiveOK(t, f.goOn(u, d, o.CardID))
	if len(f.ipHeld(d)) != 0 || f.contact(d, "heartbeat").IPPaused {
		t.Fatal("still paused")
	}
	// It is not paused for its score again, whatever the address. The region
	// is another matter.
	if f.pause(u, d, IPScore) != IPSkipped {
		t.Fatal("asked again")
	}
	if f.pause(u, d, IPRegion) != IPPaused {
		t.Fatal("no way around the region rule")
	}
	wantCode(t, f.goOn(u, d, o.CardID), "ip_region")
	_, err := f.st.ResumeIP(d, IPRegion, "")
	exclusiveOK(t, err)
	var notice, ip string
	var score int
	exclusiveOK(t, f.st.db.QueryRow(`SELECT notice,ip,score FROM ip_waivers`).Scan(&notice, &ip, &score))
	if notice != "IP 评分 41，低于 60。继续使用后，如果账号被封，不补发、不退款。" || ip != badIP.String() || score != 41 {
		t.Fatal(notice, ip, score)
	}
	// Another computer of the same user is asked itself.
	d2 := f.device(u)
	exclusiveOK(t, f.st.EnsureExclusiveDeviceGrant(u, d2))
	if f.pause(u, d2, IPScore) != IPPaused {
		t.Fatal("another computer was not asked")
	}
}

func TestGoingOnNeedsThePresentState(t *testing.T) {
	f, u, d, o := ipShop(t)
	// Nothing to go on from: no choice is recorded that nobody had to make.
	exclusiveOK(t, f.goOn(u, d, o.CardID))
	count := func() (n int) {
		exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM ip_waivers`).Scan(&n))
		return n
	}
	if count() != 0 {
		t.Fatal("recorded without a pause")
	}
	f.pause(u, d, IPScore)
	wantCode(t, f.goOn(u, d, "exc_other"), "ip_changed")
	wantCode(t, f.st.ContinueIP(IPContinue{DeviceID: d, TenantID: u, CardID: o.CardID, HeldAt: 1, Actor: "x"}), "ip_changed")
	if err := f.st.ContinueIP(IPContinue{DeviceID: d, TenantID: f.user("bob", ""), CardID: o.CardID, HeldAt: f.unix(0), Actor: "x"}); err == nil || count() != 0 {
		t.Fatal("somebody else chose", err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := f.goOn(u, d, o.CardID); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if count() != 1 || len(f.ipHeld(d)) != 0 {
		t.Fatal("repeated clicks", count())
	}
}

// An account of a pool has other users.
func TestPoolUsersCannotGoOn(t *testing.T) {
	f := newShop(t)
	acc := f.account("shared", GrantShare)
	u := f.tenant("pool", TenantPoolInput{PoolID: f.pool("p", acc)})
	d := f.device(u)
	_, _, err := f.st.CreateShareGrant(acc, d, "", 600, "platform")
	exclusiveOK(t, err)
	f.ipRules(IPPause, IPPause)
	if f.pause(u, d, IPScore) != IPPaused {
		t.Fatal("not paused")
	}
	wantCode(t, f.goOn(u, d, acc), "ip_shared")
	if len(f.ipHeld(d)) != 1 {
		t.Fatal("went on")
	}
}

// What costs the cover, and what does not. Every line is one way to get here.
func TestWhichClosedAccountsAreCovered(t *testing.T) {
	const min = time.Minute
	for name, tc := range map[string]struct {
		run     func(f *shopFixture, u, d, card string)
		covered bool
	}{
		"never noticed":             {func(f *shopFixture, u, d, card string) {}, true},
		"noticed, then a better IP": {func(f *shopFixture, u, d, card string) { f.pause(u, d, IPScore); f.now = f.now.Add(day) }, true},
		"went on, closed at once":   {func(f *shopFixture, u, d, card string) { f.pause(u, d, IPScore); exclusiveOK(f.t, f.goOn(u, d, card)) }, true},
		"went on, only better IPs": {func(f *shopFixture, u, d, card string) {
			f.pause(u, d, IPScore)
			exclusiveOK(f.t, f.goOn(u, d, card))
			f.now = f.now.Add(3 * day)
		}, true},
		"went on and used it": {func(f *shopFixture, u, d, card string) {
			f.pause(u, d, IPScore)
			exclusiveOK(f.t, f.goOn(u, d, card))
			f.now = f.now.Add(6 * min)
			f.use(u, d, card, -5*min, 0)
		}, false},
		"used it 7 days ago": {func(f *shopFixture, u, d, card string) {
			f.pause(u, d, IPScore)
			exclusiveOK(f.t, f.goOn(u, d, card))
			f.now = f.now.Add(6 * min)
			f.use(u, d, card, -5*min, 0)
			f.now = f.now.Add(7 * day)
		}, false},
		"used it longer ago": {func(f *shopFixture, u, d, card string) {
			f.pause(u, d, IPScore)
			exclusiveOK(f.t, f.goOn(u, d, card))
			f.now = f.now.Add(6 * min)
			f.use(u, d, card, -5*min, 0)
			f.now = f.now.Add(7*day + time.Second)
		}, true},
		"used it for days, till now": {func(f *shopFixture, u, d, card string) {
			f.pause(u, d, IPScore)
			exclusiveOK(f.t, f.goOn(u, d, card))
			f.now = f.now.Add(6 * min)
			f.use(u, d, card, -5*min, 0)
			f.now = f.now.Add(10 * day)
			f.use(u, d, card, -10*day-5*min, -day)
		}, false},
		"used it before going on": {func(f *shopFixture, u, d, card string) {
			f.now = f.now.Add(time.Hour)
			f.pause(u, d, IPScore)
			f.use(u, d, card, -30*min, -min)
			exclusiveOK(f.t, f.goOn(u, d, card))
			f.use(u, d, card, -30*min, -min)
		}, true},
		"used it while let through": {func(f *shopFixture, u, d, card string) {
			f.pause(u, d, IPScore)
			exclusiveOK(f.t, f.goOn(u, d, card))
			_, err := f.st.SetIPPass(u, 0, "platform")
			exclusiveOK(f.t, err)
			f.now = f.now.Add(6 * min)
			f.use(u, d, card, -5*min, 0)
		}, true},
		"used it while only observed": {func(f *shopFixture, u, d, card string) {
			f.pause(u, d, IPScore)
			exclusiveOK(f.t, f.goOn(u, d, card))
			f.ipRules(IPPause, IPObserve)
			f.now = f.now.Add(6 * min)
			f.use(u, d, card, -5*min, 0)
		}, true},
		"another card was used": {func(f *shopFixture, u, d, card string) {
			f.pause(u, d, IPScore)
			exclusiveOK(f.t, f.goOn(u, d, card))
			f.now = f.now.Add(6 * min)
			f.use(u, d, "exc_other", -5*min, 0)
		}, true},
		"another computer used it": {func(f *shopFixture, u, d, card string) {
			f.pause(u, d, IPScore)
			exclusiveOK(f.t, f.goOn(u, d, card))
			d2 := f.device(u)
			exclusiveOK(f.t, f.st.EnsureExclusiveDeviceGrant(u, d2))
			f.now = f.now.Add(6 * min)
			f.use(u, d2, card, -5*min, 0)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, u, d, o := ipShop(t)
			f.autoReissue(true, 5)
			tc.run(f, u, d, o.CardID)
			f.renewTokens()
			next := f.readyCard("next", "plus").ID
			out := f.lose(o.CardID, true)
			got := f.order(o.ID)
			x, err := f.st.OrderExclusion(o.ID)
			exclusiveOK(t, err)
			if tc.covered {
				if out.Outcome != FaultReplaced || got.CardID != next || got.Excluded || x != nil {
					t.Fatalf("not replaced: %+v %+v %+v", out, got, x)
				}
				return
			}
			if out.Outcome != FaultManual || got.Status != OrderActive || got.CardID != o.CardID || got.ends != o.ends || got.paused != 0 || !got.Excluded || got.Help != "" {
				t.Fatalf("%+v %+v", out, got)
			}
			if x == nil || x.UsedIP != badIP.String() || x.UsedScore != 41 || x.ClosedAt != f.unix(0) || x.WaivedAt == 0 || x.UsedFrom < x.WaivedAt || x.UsedTo < x.UsedFrom || !strings.Contains(x.Notice, "不补发") {
				t.Fatalf("%+v", x)
			}
			f.wallet(u, 99000, 0)
			if f.listed(o.ID).Excluded != true {
				t.Fatal("the list does not say so")
			}
			wantCode(t, f.st.RequestHelp(o.ID, u, "help"), "not_covered")
		})
	}
}

// It is decided once. What becomes known later changes nothing.
func TestCoverIsDecidedOnce(t *testing.T) {
	f, u, d, o := ipShop(t)
	f.pause(u, d, IPScore)
	exclusiveOK(t, f.goOn(u, d, o.CardID))
	f.now = f.now.Add(6 * time.Minute)
	if out := f.lose(o.CardID, true); out.Outcome != FaultManual || f.order(o.ID).Status != OrderAftersale {
		t.Fatalf("%+v", out)
	}
	f.use(u, d, o.CardID, -5*time.Minute, 0)
	f.lose(o.CardID, true)
	if got := f.order(o.ID); got.Excluded || got.Status != OrderAftersale {
		t.Fatalf("%+v", got)
	}

	f, u, d, o = ipShop(t)
	f.pause(u, d, IPScore)
	exclusiveOK(t, f.goOn(u, d, o.CardID))
	f.now = f.now.Add(6 * time.Minute)
	f.use(u, d, o.CardID, -5*time.Minute, 0)
	f.lose(o.CardID, true)
	first, _ := f.st.OrderExclusion(o.ID)
	f.now = f.now.Add(time.Hour)
	f.lose(o.CardID, true)
	again, err := f.st.OrderExclusion(o.ID)
	if err != nil || *again != *first {
		t.Fatalf("%+v %+v %v", first, again, err)
	}
}

// Only an account that OpenAI has closed is judged. A lost subscription or a
// login that stopped working has nothing to do with the address.
func TestOtherFaultsStayCovered(t *testing.T) {
	for _, note := range []string{faultNotes["plan"], faultNotes["missing"], faultNotes["password"]} {
		f, u, d, o := ipShop(t)
		f.pause(u, d, IPScore)
		exclusiveOK(t, f.goOn(u, d, o.CardID))
		f.now = f.now.Add(6 * time.Minute)
		f.use(u, d, o.CardID, -5*time.Minute, 0)
		tx, err := f.st.db.Begin()
		exclusiveOK(t, err)
		_, err = f.st.loseOrderTx(tx, o.CardID, note, true, true, f.unix(0))
		exclusiveOK(t, err)
		exclusiveOK(t, tx.Commit())
		if got := f.order(o.ID); got.Status != OrderAftersale || got.Excluded {
			t.Fatalf("%s: %+v", note, got)
		}
	}
}

// An administrator can cover the order all the same. The time counts from when
// the account was found closed.
func TestCoverAnOrderAfterAll(t *testing.T) {
	f, u, d, o := ipShop(t)
	wantCode(t, f.st.CoverOrder(o.ID, "platform"), "covered")
	f.pause(u, d, IPScore)
	exclusiveOK(t, f.goOn(u, d, o.CardID))
	f.now = f.now.Add(6 * time.Minute)
	f.use(u, d, o.CardID, -5*time.Minute, 0)
	f.lose(o.CardID, true)
	closed := f.unix(0)
	f.now = f.now.Add(2 * day)
	exclusiveOK(t, f.st.CoverOrder(o.ID, "platform"))
	got := f.order(o.ID)
	if got.Status != OrderAftersale || got.Excluded || got.paused != closed {
		t.Fatalf("%+v", got)
	}
	wantCode(t, f.st.CoverOrder(o.ID, "platform"), "covered")
	if x, err := f.st.OrderExclusion(o.ID); err != nil || x == nil || x.LiftedAt != f.unix(0) {
		t.Fatal(x, err)
	}
	f.renewTokens()
	next := f.readyCard("next", "plus").ID
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	f.dispatch()
	f.is(o.ID, OrderActive, next, o.started, f.unix(0)+o.ends-closed)
	// The new card is a new choice.
	if f.pause(u, d, IPScore) != IPPaused {
		t.Fatal("the choice carried over to another card")
	}
}

// The end of an order that is not covered comes as usual, and its renewal gets
// a card.
func TestUncoveredOrderEndsAsUsual(t *testing.T) {
	f, u, d, o := ipShop(t)
	r := f.buy(u, f.renewal(900), o.ID)
	f.pause(u, d, IPScore)
	exclusiveOK(t, f.goOn(u, d, o.CardID))
	f.now = f.now.Add(6 * time.Minute)
	f.use(u, d, o.CardID, -5*time.Minute, 0)
	f.lose(o.CardID, true)
	next := f.readyCard("next", "plus").ID
	f.now = time.Unix(o.ends, 0)
	f.dispatch()
	f.dispatch()
	if got := f.order(o.ID); got.Status != OrderEnded {
		t.Fatalf("%+v", got)
	}
	if got := f.order(r.ID); got.Status != OrderActive || got.CardID != next {
		t.Fatalf("%+v", got)
	}
	wantCode(t, f.st.CoverOrder(o.ID, "platform"), "not_delivered")
}

func TestUsesGrowInPlace(t *testing.T) {
	f, u, d, o := ipShop(t)
	f.pause(u, d, IPScore)
	exclusiveOK(t, f.goOn(u, d, o.CardID))
	f.now = f.now.Add(time.Hour)
	for s := 0; s <= 300; s += 5 {
		f.use(u, d, o.CardID, -30*time.Minute, time.Duration(s)*time.Second)
	}
	var last int64
	exclusiveOK(t, f.st.db.QueryRow(`SELECT last_at FROM ip_uses`).Scan(&last))
	if f.uses() != 1 || last != f.unix(300*time.Second) {
		t.Fatal(f.uses(), last-f.unix(0))
	}
}

// Who went on is kept until half a year after the order, and no longer.
func TestWaiversAreKeptWithTheOrder(t *testing.T) {
	f, u, d, o := ipShop(t)
	f.pause(u, d, IPScore)
	exclusiveOK(t, f.goOn(u, d, o.CardID))
	f.now = f.now.Add(6 * time.Minute)
	f.use(u, d, o.CardID, -5*time.Minute, 0)
	f.lose(o.CardID, true)
	left := func() (n int) {
		exclusiveOK(t, f.st.RecordIPBans())
		exclusiveOK(t, f.st.db.QueryRow(`SELECT (SELECT count(*) FROM ip_waivers)+(SELECT count(*) FROM ip_uses)+(SELECT count(*) FROM ip_exclusions)`).Scan(&n))
		return n
	}
	f.now = time.Unix(o.ends, 0)
	exclusiveOK(t, f.st.endOrders())
	if got := f.order(o.ID); got.Status != OrderEnded {
		t.Fatalf("%+v", got)
	}
	f.now = time.Unix(o.ends, 0).Add(179 * day)
	if left() != 3 {
		t.Fatal("removed too early", left())
	}
	f.now = f.now.Add(2 * day)
	if left() != 0 {
		t.Fatal("kept for too long", left())
	}
}

func TestBansAreWrittenOnce(t *testing.T) {
	f, u, _, o := ipShop(t)
	f.lose(o.CardID, true)
	for range 3 {
		exclusiveOK(t, f.st.RecordIPBans())
		f.now = f.now.Add(day)
	}
	list, err := f.st.IPChanges(t.Context(), u, f.now.Add(-10*day), 10)
	exclusiveOK(t, err)
	if len(list) != 1 || list[0].Kind != "ban" || list[0].Detail != "one@example.test" {
		t.Fatalf("%+v", list)
	}
}

// A sign-in in spite of a low score is agreed to for a card of one's own.
func TestGoingOnWithASigninNeedsOnesOwnCard(t *testing.T) {
	f, user, device, o := ipShop(t)
	f.ipRules(IPObserve, IPPause)
	in := IPContinue{DeviceID: device, TenantID: user, CardID: o.CardID, Addr: netip.MustParseAddr("8.8.8.8"), Actor: "user"}
	other := f.readyCard("two", "plus").ID
	for name, change := range map[string]func(*IPContinue){
		"card": func(in *IPContinue) { in.CardID = other }, "user": func(in *IPContinue) { in.TenantID = "ten_other" }, "computer": func(in *IPContinue) { in.DeviceID = "dev_other" },
	} {
		wrong := in
		change(&wrong)
		if err := f.st.ContinueIPSignin(wrong, 41, 60); !errors.Is(err, ErrNotFound) {
			t.Error(name, err)
		}
	}
	if err := f.st.ContinueIPSignin(in, 41, 50); !errors.Is(err, ErrIPChanged) {
		t.Error("another line", err)
	}
	if yes, err := f.st.IPWaived(user, device, o.CardID); err != nil || yes {
		t.Fatal(yes, err)
	}
	if err := f.st.ContinueIPSignin(in, 41, 60); err != nil {
		t.Fatal(err)
	}
	if yes, err := f.st.IPWaived(user, device, o.CardID); err != nil || !yes {
		t.Fatal(yes, err)
	}
}
