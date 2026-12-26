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

// Orders that an earlier server replaced a card of count as well.
func TestFirstReplacementBeforeTheTable(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d := f.laptop(u)
	f.fund(u, 9000, 0)
	p := f.plus(1000)
	f.unseen("old", "plus")
	before := f.buy(u, p, "")
	f.sql(`UPDATE shop_orders SET auto_replaced=1 WHERE id=?`, before.ID)
	card := f.unseen("one", "plus")
	f.buy(u, p, "")
	f.unseen("two", "plus")
	if out, err := f.refuse(u, d, card, "password"); err != nil || out.Outcome != FaultManual {
		t.Fatal(out, err)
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
	exclusiveOK(t, f.st.LoginChecked(own(), false))
	due(false)
	f.now = f.now.Add(time.Minute)
	due(true)
	exclusiveOK(t, f.st.LoginChecked(own(), false))
	f.now = f.now.Add(time.Minute)
	due(false)
	f.now = f.now.Add(time.Minute)
	due(true)
	if a := f.card(u, d, card); a.Login != LoginDevice || a.Status != "assigned" {
		t.Fatalf("%+v", a)
	}
	exclusiveOK(t, f.st.LoginChecked(own(), true))
	unchecked(false)
	f.now = f.now.Add(day)
	due(false)
	// A renewed one is looked at again. An answer about the old one is too late.
	old := own()
	exclusiveOK(t, f.renew(u, d, card, "b", 2))
	exclusiveOK(t, f.st.LoginChecked(old, true))
	unchecked(true)
	due(true)
	exclusiveOK(t, f.st.LoginChecked(own(), true))
	due(false)
	exclusiveOK(t, f.st.LoseDeviceLogin(u, d, card, 2))
	due(false)
	if n := f.text(`SELECT count(*) FROM exclusive_login_checks`); n != "0" {
		t.Fatal("rows of ended sign-ins stay", n)
	}
}

// Both tables come into a database of the last server, and it opens that again.
func TestCheckTablesAreAdded(t *testing.T) {
	f := newShop(t)
	f.sql(`DROP TABLE exclusive_login_checks`)
	f.sql(`DROP TABLE shop_first_replacements`)
	path, v := f.path(), f.st.vault
	exclusiveOK(t, f.st.Close())
	for range 2 {
		s, err := Open(path, v)
		exclusiveOK(t, err)
		for _, table := range []string{"exclusive_login_checks", "shop_first_replacements"} {
			var n int
			exclusiveOK(t, s.db.QueryRow(`SELECT count(*) FROM `+table).Scan(&n))
		}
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
	f.now = f.now.Add(closedKept * time.Second)
	exclusiveOK(t, f.st.PruneAuth())
	if n := f.text(`SELECT count(*)||':'||max(order_id) FROM client_requests`); n != "2:"+paid.Order.ID && n != "1:"+paid.Order.ID {
		t.Fatal(n)
	}
}
