package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func (f *shopFixture) audited(card, action, text string) {
	f.t.Helper()
	var n int
	exclusiveOK(f.t, f.st.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE target_id=? AND action=? AND instr(detail,?)>0`, card, action, text).Scan(&n))
	if n != 1 {
		f.t.Fatalf("%d entries of %s with %q", n, action, text)
	}
}

// both runs a test with cards that the server signed in to, and with cards that
// their buyers sign in to.
func both(t *testing.T, run func(t *testing.T, f *shopFixture, card func(label string, days int64) string)) {
	for _, mode := range []string{ClientLoginOff, ClientLoginOn} {
		t.Run(mode, func(t *testing.T) {
			f := newShop(t)
			if mode == ClientLoginOn {
				f.signsIn(ClientLoginOn)
			}
			run(t, f, func(label string, days int64) string {
				t.Helper()
				var id string
				if mode == ClientLoginOn {
					id = f.unseen(label, "plus")
				} else {
					id = f.readyCard(label, "plus").ID
				}
				f.days(id, days)
				f.now = f.now.Add(time.Second) // the older card would go first
				return id
			})
		})
	}
}

func (f *shopFixture) unsold(card string) {
	f.t.Helper()
	if a := loadExclusiveTest(f.t, f.st, card); a.TenantID != "" || !a.CanAssign {
		f.t.Fatalf("the short card is gone: %q %s", a.TenantID, a.Status)
	}
}

func TestShopNeverSellsACardWithFewerDays(t *testing.T) {
	both(t, func(t *testing.T, f *shopFixture, card func(string, int64) string) {
		short := card("short", 27)
		u := f.user("alice", "")
		f.fund(u, 5000, 0)
		p := f.product(Product{Effect: EffectExclusive, Plan: "plus", Price: 1000})
		mine, err := f.st.ProductsFor(u)
		exclusiveOK(t, err)
		v, err := f.st.ShopOverview(0)
		exclusiveOK(t, err)
		if p.Stock != 0 || mine[0].Stock != 0 || v.Stock["plus"] != 0 {
			t.Fatal("counted as stock", p.Stock, mine[0].Stock, v.Stock)
		}
		_, err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: 1000, Idem: "none"})
		wantCode(t, err, "sold_out")
		f.wallet(u, 5000, 0)

		o := f.buy(u, f.plus(1000), "")
		f.dispatch()
		f.is(o.ID, OrderQueued, "", 0, 0)
		full := card("full", 28)
		f.dispatch()
		f.is(o.ID, OrderActive, full, f.unix(0), f.unix(28*day))
		f.unsold(short)

		// With all its days it is a card like any other.
		n := f.buy(u, f.plus(1000), "")
		f.days(short, 28)
		f.dispatch()
		f.is(n.ID, OrderActive, short, f.unix(0), f.unix(28*day))
	})
}

func TestReplacementsAndRenewalsNeedAllDays(t *testing.T) {
	ways := map[string]func(f *shopFixture, o Order){
		"by the switch": func(f *shopFixture, o Order) {
			f.autoReissue(true, 5)
			if out := f.lose(o.CardID, true); out.Outcome != FaultWaiting {
				f.t.Fatalf("%+v", out)
			}
		},
		"by the administrator": func(f *shopFixture, o Order) {
			exclusiveOK(f.t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
		},
	}
	for name, replace := range ways {
		t.Run(name, func(t *testing.T) {
			both(t, func(t *testing.T, f *shopFixture, card func(string, int64) string) {
				u := f.user("alice", "")
				f.fund(u, 5000, 0)
				one := card("one", 28)
				o := f.buy(u, f.plus(1000), "")
				f.is(o.ID, OrderActive, one, f.unix(0), f.unix(28*day))
				f.now = f.now.Add(20 * day)
				short := card("short", 20) // more than is left, still not for the shop
				o = f.order(o.ID)
				replace(f, o)
				f.dispatch()
				if v := f.order(o.ID); v.Status != OrderAftersale || v.CardID != "" {
					t.Fatalf("%+v", v)
				}
				f.unsold(short)
				two := card("two", 28)
				f.dispatch()
				if v := f.order(o.ID); v.Status != OrderActive || v.CardID != two {
					t.Fatalf("%+v", v)
				}
				f.unsold(short)
			})
		})
	}
	t.Run("renewal", func(t *testing.T) {
		both(t, func(t *testing.T, f *shopFixture, card func(string, int64) string) {
			u := f.user("alice", "")
			f.fund(u, 5000, 0)
			card("one", 28)
			o := f.buy(u, f.plus(1000), "")
			o = f.order(o.ID)
			r := f.buy(u, f.renewal(900), o.ID)
			short := card("short", 27)
			f.now = time.Unix(o.ends-handoverLead, 0)
			f.dispatch()
			f.is(r.ID, OrderQueued, "", 0, 0)
			f.unsold(short)
			two := card("two", 28)
			f.dispatch()
			f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
			f.unsold(short)
		})
	})
}

func TestShortCardIsAssignedByHand(t *testing.T) {
	both(t, func(t *testing.T, f *shopFixture, card func(string, int64) string) {
		u := f.user("alice", "")
		_, err := f.st.db.Exec(`UPDATE tenants SET user_kind='exclusive' WHERE id=?`, u)
		exclusiveOK(t, err)
		id := card("short", 20)
		f.now = f.now.Add(40 * day) // no time passes in stock
		f.renewTokens()
		if a := loadExclusiveTest(t, f.st, id); a.EndsAt != "" || a.ServiceDays != 20 {
			t.Fatalf("%q %d", a.EndsAt, a.ServiceDays)
		}
		wantCode(t, f.st.AssignExclusiveDays(id, u, 28, "platform"), "days_changed")
		f.unsold(id)
		exclusiveOK(t, f.st.AssignExclusiveDays(id, u, 20, "platform"))
		ends := f.unix(20 * day)
		if a := loadExclusiveTest(t, f.st, id); a.endsUnix != ends || a.startedAt != f.unix(0) {
			t.Fatal(a.EndsAt)
		}
		// Days are over with the assignment, other corrections are not.
		other, same := int64(28), int64(20)
		wantCode(t, f.st.EditExclusive(id, ExclusiveEdit{ValidDays: &other}, "platform"), "days_fixed")
		exclusiveOK(t, f.st.EditExclusive(id, ExclusiveEdit{Password: "another", ValidDays: &same}, "platform"))
		if a := loadExclusiveTest(t, f.st, id); a.endsUnix != ends || a.ServiceDays != 20 {
			t.Fatal(a.EndsAt, a.ServiceDays)
		}
		f.now = time.Unix(ends-1, 0)
		if a := loadExclusiveTest(t, f.st, id); a.Status == "expired" {
			t.Fatal("over a second early")
		}
		f.now = time.Unix(ends, 0)
		if a := loadExclusiveTest(t, f.st, id); a.Status != "expired" {
			t.Fatal(a.Status)
		}
	})
}

func TestServiceDaysInStock(t *testing.T) {
	f := newShop(t)
	add := func(mail string, days int64) string {
		id, err := f.st.CreateExclusive(ExclusiveInput{Email: mail, Password: "pw", TOTPSecret: demoExclusiveSeed, Plan: "plus", ValidDays: days}, "platform")
		exclusiveOK(t, err)
		return id
	}
	f.audited(add("full@example.test", 0), "exclusive.add", "有效 28 天")
	id := add("short@example.test", 20)
	f.audited(id, "exclusive.add", "有效 20 天")
	for _, days := range []int64{-1, 0, 29, 1 << 62} {
		if err := f.st.EditExclusive(id, ExclusiveEdit{ValidDays: &days}, "platform"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "1 到 28") {
			t.Fatal(days, err)
		}
	}
	f.days(id, 15)
	f.audited(id, "exclusive.edit", "有效天数（20 改为 15）")
	exclusiveOK(t, f.st.EditExclusive(id, ExclusiveEdit{Password: "another"}, "platform"))
	if a := loadExclusiveTest(t, f.st, id); a.ServiceDays != 15 {
		t.Fatal(a.ServiceDays)
	}
	// Earlier versions took more days. Such a card stays as it is.
	_, err := f.st.db.Exec(`UPDATE exclusive_accounts SET service_days=30 WHERE id=?`, id)
	exclusiveOK(t, err)
	keep := int64(30)
	exclusiveOK(t, f.st.EditExclusive(id, ExclusiveEdit{Password: "a third", ValidDays: &keep}, "platform"))
	if a := loadExclusiveTest(t, f.st, id); a.ServiceDays != 30 {
		t.Fatal(a.ServiceDays)
	}
}
