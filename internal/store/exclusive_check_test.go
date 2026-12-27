package store

import (
	"testing"
	"time"
)

// A customer whose first card cannot be signed in to gets another one at once.
// The next time within the window somebody has a look, whichever order it is.
func TestFirstReplacementOncePerUser(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	u, other := f.user("alice", ""), f.user("bobby", "")
	d, e := f.laptop(u), f.laptop(other)
	f.fund(u, 9000, 0)
	f.fund(other, 1000, 0)
	p := f.plus(1000)
	try := func(user, device, fault, want string) Order {
		t.Helper()
		first := f.unseen(NewID("mail"), "plus")
		o := f.buy(user, p, "")
		if o = f.order(o.ID); o.CardID != first {
			t.Fatalf("%+v", o)
		}
		next := f.unseen(NewID("mail"), "plus")
		out, err := f.refuse(user, device, first, fault)
		exclusiveOK(t, err)
		if out.Outcome != want {
			t.Fatalf("%s: %+v", want, out)
		}
		if a := loadExclusiveTest(t, f.st, first); a.Fault != fault || a.LoginNote != faultNotes[fault]+noteReported {
			t.Fatalf("%q %q", a.Fault, a.LoginNote)
		}
		if got := f.order(o.ID); want == FaultReplaced {
			f.is(o.ID, OrderActive, next, o.started, o.ends)
		} else if got.Status != OrderAftersale || got.CardID != first || got.paused != f.unix(0) {
			t.Fatalf("%+v", got)
		} else {
			f.unsold(next)
			f.sql(`DELETE FROM exclusive_accounts WHERE id=?`, next)
		}
		return o
	}
	first := try(u, d, "password", FaultReplaced)
	// The one that took its place does not work either.
	if out, err := f.refuse(u, d, f.order(first.ID).CardID, "code"); err != nil || out.Outcome != FaultManual {
		t.Fatal(out, err)
	}
	f.now = f.now.Add(10 * day)
	try(u, d, "blocked", FaultManual)
	try(other, e, "missing", FaultReplaced)
	f.now = f.now.Add(18*day + time.Second)
	try(u, d, "password", FaultReplaced)
}

// An earlier server only noted the replacement in the history of the order, and
// so does one that took over again for a while.
func TestFirstReplacementByAnEarlierServer(t *testing.T) {
	for name, tc := range map[string]struct {
		started, replaced, closed time.Duration // how long ago, 0 for never
		want                      string
	}{
		"a while after the start":    {40 * day, 3 * day, 0, FaultManual},
		"just within the window":     {60 * day, 28*day - time.Second, 32 * day, FaultManual},
		"just outside":               {60 * day, 28 * day, 1 * day, FaultReplaced},
		"no entry, still open":       {200 * day, 0, 0, FaultManual},
		"no entry, ended lately":     {40 * day, 0, 12 * day, FaultManual},
		"no entry, ended long ago":   {90 * day, 0, 62 * day, FaultReplaced},
		"started lately, other note": {2 * day, 0, 1 * day, FaultManual},
	} {
		t.Run(name, func(t *testing.T) {
			f := newShop(t)
			f.signsIn(ClientLoginOn)
			u := f.user("alice", "")
			d := f.laptop(u)
			f.fund(u, 9000, 0)
			p := f.plus(1000)
			f.unseen("old", "plus")
			before := f.buy(u, p, "")
			ago := func(d time.Duration) int64 {
				if d == 0 {
					return 0
				}
				return f.unix(-d)
			}
			f.sql(`UPDATE shop_orders SET auto_replaced=1,started_at=?,closed_at=?,status=CASE WHEN ?2>0 THEN 'ended' ELSE status END WHERE id=?`, ago(tc.started), ago(tc.closed), before.ID)
			f.sql(`UPDATE shop_order_events SET at=? WHERE order_id=?`, ago(tc.started), before.ID)
			f.sql(`INSERT INTO shop_order_events(order_id,status,actor,note,at) VALUES(?,'aftersale','platform','请自动更换',?)`, before.ID, f.unix(0))
			if tc.replaced > 0 {
				f.sql(`INSERT INTO shop_order_events(order_id,status,actor,note,at) VALUES(?,'aftersale','system','OpenAI 不接受密码，自动更换',?)`, before.ID, ago(tc.replaced))
			}
			card := f.unseen("one", "plus")
			f.buy(u, p, "")
			f.unseen("two", "plus")
			if out, err := f.refuse(u, d, card, "password"); err != nil || out.Outcome != tc.want {
				t.Fatal(out, err)
			}
		})
	}
}

// What OpenAI said about a login does not hold for the one that a computer has
// uploaded meanwhile.
func TestFaultOfARenewedLoginIsTooLate(t *testing.T) {
	for _, renewal := range []bool{false, true} {
		f := newShop(t)
		f.signsIn(ClientLoginOn)
		f.autoReissue(true, 5)
		u := f.user("alice", "")
		d := f.laptop(u)
		card := f.unseen("one", "plus")
		f.fund(u, 1000, 0)
		o := f.buy(u, f.plus(1000), "")
		f.signIn(u, d, card, "a")
		confirm := func(l OwnLogin) bool {
			t.Helper()
			run := f.st.ConfirmFault
			if renewal {
				run = f.st.ConfirmRenewalFault
			}
			stands, err := run(l, "blocked")
			exclusiveOK(t, err)
			return stands
		}
		own := func() OwnLogin {
			t.Helper()
			l, err := f.st.OwnLogins(card)
			exclusiveOK(t, err)
			return l[0]
		}
		old := own()
		exclusiveOK(t, f.st.LoginChecked(old, true, 0))
		exclusiveOK(t, f.renew(u, d, card, "b", 2))
		quota := loadExclusiveTest(t, f.st, card).QuotaError
		if confirm(old) {
			t.Fatal("stands")
		}
		exclusiveOK(t, f.st.SaveOwnQuota(old, QuotaSnapshot{}, "额度暂时读取失败，请稍后重试"))
		f.is(o.ID, OrderActive, card, o.started, o.ends)
		if a := f.card(u, d, card); a.Status != "assigned" || a.Login != LoginDevice || a.LoginVersion != 2 || a.QuotaError != quota {
			t.Fatalf("%+v", a)
		}
		// About the present one it does. Only an access token that worked before
		// proves whose login it was.
		exclusiveOK(t, f.st.LoginChecked(own(), true, 0))
		next := f.unseen("two", "plus")
		if !confirm(own()) {
			t.Fatal("does not stand")
		}
		if got := f.order(o.ID); renewal && (got.Status != OrderAftersale || got.CardID != card) || !renewal && (got.Status != OrderActive || got.CardID != next) {
			t.Fatalf("%v %+v", renewal, got)
		}
	}
}

func TestLoginsToCheck(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d := f.laptop(u)
	card := f.unseen("one", "plus")
	f.fund(u, 1000, 0)
	f.buy(u, f.plus(1000), "")
	due := func(want bool) {
		t.Helper()
		list, err := f.st.LoginsToCheck(10)
		exclusiveOK(t, err)
		if (len(list) == 1 && list[0].CardID == card) != want || len(list) > 1 {
			t.Fatal(list)
		}
	}
	unchecked := func(want bool) {
		t.Helper()
		if got := mustSnap(t, f.st, "platform", "").ExclusiveAccounts[0].Logins[0].Unchecked; got != want {
			t.Fatal("unchecked", got)
		}
	}
	own := func() OwnLogin {
		t.Helper()
		l, err := f.st.OwnLogins(card)
		exclusiveOK(t, err)
		return l[0]
	}
	due(false)
	f.signIn(u, d, card, "a")
	// It works before anybody has looked at it.
	if a := f.card(u, d, card); a.Login != LoginDevice || a.Status != "assigned" {
		t.Fatalf("%+v", a)
	}
	due(true)
	unchecked(true)
	// OpenAI is out of reach: later, and less and less often.
	exclusiveOK(t, f.st.LoginChecked(own(), false, 0))
	due(false)
	f.now = f.now.Add(time.Minute)
	due(true)
	exclusiveOK(t, f.st.LoginChecked(own(), false, 0))
	f.now = f.now.Add(time.Minute)
	due(false)
	f.now = f.now.Add(time.Minute)
	due(true)
	if a := f.card(u, d, card); a.Login != LoginDevice || a.Status != "assigned" {
		t.Fatalf("%+v", a)
	}
	exclusiveOK(t, f.st.LoginChecked(own(), true, 0))
	unchecked(false)
	f.now = f.now.Add(day)
	due(false)
	// A renewed one is looked at again. An answer about the old one is too late.
	old := own()
	exclusiveOK(t, f.renew(u, d, card, "b", 2))
	exclusiveOK(t, f.st.LoginChecked(old, true, 0))
	unchecked(true)
	due(true)
	exclusiveOK(t, f.st.LoginChecked(own(), true, 0))
	due(false)
	// OpenAI asks to wait. That holds for the account, also after a renewal.
	exclusiveOK(t, f.renew(u, d, card, "c", 3))
	f.now = f.now.Add(time.Minute)
	due(true)
	exclusiveOK(t, f.st.LoginChecked(own(), false, f.unix(10*time.Minute)))
	exclusiveOK(t, f.renew(u, d, card, "d", 4))
	f.now = f.now.Add(10*time.Minute - time.Second)
	due(false)
	f.now = f.now.Add(time.Second)
	due(true)
	exclusiveOK(t, f.st.LoginChecked(own(), false, f.unix(1000*day)))
	f.now = f.now.Add(day)
	due(true)
	// A card that is out of use is not asked about until it is corrected.
	f.sql(`UPDATE exclusive_accounts SET fault='blocked' WHERE id=?`, card)
	due(false)
	f.sql(`UPDATE exclusive_accounts SET fault='' WHERE id=?`, card)
	due(true)
	exclusiveOK(t, f.st.LoseDeviceLogin(u, d, card, 4))
	due(false)
	if n := f.text(`SELECT count(*) FROM exclusive_login_checks`); n != "0" {
		t.Fatal("rows of ended sign-ins stay", n)
	}
}

// The table comes into a database of the last server, and it opens that again.
func TestCheckTableIsAdded(t *testing.T) {
	f := newShop(t)
	f.sql(`DROP TABLE exclusive_login_checks`)
	path, v := f.path(), f.st.vault
	exclusiveOK(t, f.st.Close())
	for range 2 {
		s, err := Open(path, v)
		exclusiveOK(t, err)
		var n int
		exclusiveOK(t, s.db.QueryRow(`SELECT count(*) FROM exclusive_login_checks`).Scan(&n))
		exclusiveOK(t, s.Close())
	}
}

func TestEndedRequestsAreLimitedAndForgotten(t *testing.T) {
	f, b, p := newClientShop(t)
	first := newIdem()
	ended := func(idem string) error {
		v, err := f.st.CloseRequest(b, idem)
		if err == nil && !v.Ended {
			t.Fatalf("%+v", v)
		}
		return err
	}
	// A registration on this computer is none of them.
	f.sql(`INSERT INTO client_requests(tenant_id,idem,device_id,what,created_at) VALUES(?,?,?,'register',?)`, b.Tenant, newIdem(), b.Device, f.unix(0))
	exclusiveOK(t, ended(first))
	for range closedMax - 1 {
		exclusiveOK(t, ended(newIdem()))
	}
	if err := ended(newIdem()); DenialCode(err) != "too_many_requests" {
		t.Fatal(err)
	}
	exclusiveOK(t, ended(first)) // the same question again
	f.now = f.now.Add(closedWindow*time.Second + time.Second)
	exclusiveOK(t, ended(newIdem()))
	// What was paid for is never forgotten.
	f.fund(b.Tenant, p.Price, 0)
	b.ConfirmedUntil = f.unix(time.Minute)
	paid := f.mustCheckout(b, Checkout{}.with(p, ""))
	f.now = f.now.Add(closedKept*time.Second + time.Second)
	exclusiveOK(t, f.st.PruneAuth())
	if n := f.text(`SELECT group_concat(CASE WHEN order_id=? THEN 'paid' ELSE what END) FROM (SELECT * FROM client_requests ORDER BY created_at)`, paid.Order.ID); n != "register,paid" {
		t.Fatal(n)
	}
}
