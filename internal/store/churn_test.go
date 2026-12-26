package store

import (
	"errors"
	"testing"
	"time"
)

func TestChurnContactAndRenewal(t *testing.T) {
	f := newShop(t)
	id := f.user("visit", "")
	f.readyCard("first", "plus")
	f.fund(id, 1000, 0)
	o := f.buy(id, f.plus(100), "")
	f.now = f.now.Add(4 * day)
	get := func() ChurnFacts {
		v, err := f.st.ChurnFacts(t.Context(), id, f.now.Unix())
		exclusiveOK(t, err)
		return v
	}
	before := get()
	if before.Blocked || !before.First || before.Order != o.ID || before.HasDevice {
		t.Fatal(before)
	}
	action := func(v ChurnFacts, act string) ChurnFacts {
		result, err := f.st.ChurnAction(t.Context(), v, "platform_key", act)
		exclusiveOK(t, err)
		return result
	}
	a := action(before, "mark")
	if a.Until-a.Contacted != 14*86400 || get().Mark != a.Mark {
		t.Fatal(a)
	}
	if _, err := f.st.ChurnAction(t.Context(), before, "platform_key", "mark"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	marked := get()
	action(marked, "undo")
	b := action(get(), "mark")
	if b.Mark == a.Mark {
		t.Fatal("mark reused")
	}
	if _, err := f.st.ChurnAction(t.Context(), marked, "platform_key", "undo"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	var n int
	exclusiveOK(t, f.st.db.QueryRow("SELECT count(*) FROM audit_logs WHERE action LIKE 'churn.%' AND target_id=? AND tenant_id=''", id).Scan(&n))
	if n != 3 {
		t.Fatal(n)
	}
	f.now = f.now.Add(14 * day)
	if get().Order != o.ID {
		t.Fatal(get())
	}
	_, err := f.st.db.Exec("UPDATE shop_orders SET help='test' WHERE id=?", o.ID)
	exclusiveOK(t, err)
	if !get().Blocked {
		t.Fatal("open help")
	}
	_, err = f.st.db.Exec("UPDATE shop_orders SET help='' WHERE id=?", o.ID)
	exclusiveOK(t, err)
	f.now = f.now.Add(12 * day)
	exclusiveOK(t, f.st.ShopPass())
	if v := get(); v.Blocked || v.Expiry != o.ends || v.Renewed || v.Order == "" {
		t.Fatal(v)
	}
	f.buy(id, f.plus(120), "")
	if v := get(); !v.Blocked || !v.Renewed {
		t.Fatal(v)
	}
}

func TestChurnUpgradeAndAuditRollback(t *testing.T) {
	f := newShop(t)
	id := f.user("visit", "")
	f.readyCard("card", "plus")
	f.fund(id, 500, 0)
	f.buy(id, f.plus(100), "")
	f.now = f.now.Add(4 * 24 * time.Hour)
	_, err := f.st.db.Exec("DROP TABLE churn_contacts")
	exclusiveOK(t, err)
	for range 2 {
		tx, err := f.st.db.Begin()
		exclusiveOK(t, err)
		version, err := checkLayout(tx)
		exclusiveOK(t, err)
		if version != 700 {
			t.Fatal(version)
		}
		exclusiveOK(t, tx.Commit())
	}
	v, err := f.st.ChurnFacts(t.Context(), id, f.now.Unix())
	exclusiveOK(t, err)
	_, err = f.st.db.Exec("CREATE TRIGGER refuse_visit BEFORE INSERT ON audit_logs BEGIN SELECT RAISE(ABORT,'test'); END")
	exclusiveOK(t, err)
	if _, err = f.st.ChurnAction(t.Context(), v, "platform_key", "mark"); err == nil {
		t.Fatal("mark without audit")
	}
	fresh, err := f.st.ChurnFacts(t.Context(), id, f.now.Unix())
	exclusiveOK(t, err)
	if fresh.Mark != "" {
		t.Fatal("mark survived rollback")
	}
}

func TestChurnConcurrentContact(t *testing.T) {
	f := newShop(t)
	id := f.user("visit", "")
	f.readyCard("first", "plus")
	f.fund(id, 500, 0)
	f.buy(id, f.plus(100), "")
	f.now = f.now.Add(4 * day)
	for _, action := range []string{"mark", "undo"} {
		facts, err := f.st.ChurnFacts(t.Context(), id, f.now.Unix())
		exclusiveOK(t, err)
		results := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := f.st.ChurnAction(t.Context(), facts, "platform_key", action)
				results <- err
			}()
		}
		a, b := <-results, <-results
		if !(a == nil && errors.Is(b, ErrConflict) || b == nil && errors.Is(a, ErrConflict)) {
			t.Fatal(action, a, b)
		}
	}
}

func (f *shopFixture) churn(id string) ChurnFacts {
	f.t.Helper()
	facts, err := f.st.ChurnFacts(f.t.Context(), id, f.unix(0))
	exclusiveOK(f.t, err)
	return facts
}

func TestChurnAfterRefund(t *testing.T) {
	t.Run("new purchase after aftersale", func(t *testing.T) {
		f := newShop(t)
		id := f.user("visit", "")
		f.fund(id, 2000, 0)
		f.readyCard("old", "plus")
		p := f.plus(1000)
		o := f.buy(id, p, "")
		f.now = f.now.Add(6 * day)
		f.breakCard(o.CardID)
		if !f.churn(id).Blocked {
			t.Fatal("open aftersale")
		}
		_, err := f.st.RefundOrder(o.ID, "", "platform")
		exclusiveOK(t, err)
		f.now = f.now.Add(day)
		f.readyCard("next", "plus")
		next := f.buy(id, p, "")
		f.now = f.now.Add(4 * day)
		if v := f.churn(id); v.Blocked || v.Order != next.ID || v.First {
			t.Fatal(v)
		}
	})
	t.Run("short rest refunded when renewal delivered", func(t *testing.T) {
		f, id, _, o, r := renewed(t)
		f.now = time.Unix(o.ends-43200, 0)
		exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
		f.readyCard("next", "plus")
		f.dispatch()
		if f.order(o.ID).Status != OrderRefunded || f.order(r.ID).Status != OrderActive {
			t.Fatal("renewal was not delivered")
		}
		f.now = f.now.Add(4 * day)
		if v := f.churn(id); v.Blocked || v.Order != r.ID || v.First {
			t.Fatal(v)
		}
	})
}

func TestChurnReplacementWaitsForNewDelivery(t *testing.T) {
	f := newShop(t)
	id := f.user("visit", "")
	f.fund(id, 1000, 0)
	f.readyCard("old", "plus")
	device := f.device(id)
	o := f.buy(id, f.plus(1000), "")
	f.now = f.now.Add(6 * day)
	exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
	f.now = f.now.Add(2 * day)
	f.readyCard("next", "plus")
	f.dispatch()
	delivered := f.unix(0)
	f.now = f.now.Add(3*day - time.Second)
	if !f.churn(id).Blocked {
		t.Fatal("still in grace period")
	}
	f.now = f.now.Add(time.Second)
	if v := f.churn(id); v.Blocked || v.Order != o.ID || v.Start != delivered || v.Since != o.started || v.SignedIn {
		t.Fatal(v)
	}
	// A successful delivery on the original card still counts.
	_, err := f.st.db.Exec("UPDATE grants SET last_ack_at=? WHERE device_id=? AND account_id=?", o.started+60, device, o.CardID)
	exclusiveOK(t, err)
	if !f.churn(id).SignedIn {
		t.Fatal("forgot the original sign-in")
	}
}

func TestChurnFirstExclusiveAfterManual(t *testing.T) {
	f := newShop(t)
	id := f.user("visit", "")
	f.fund(id, 2000, 0)
	manual := f.buy(id, f.product(Product{Effect: EffectManual, Price: 100}), "")
	exclusiveOK(t, f.st.CompleteOrder(manual.ID, "", "platform"))
	f.readyCard("first", "plus")
	o := f.buy(id, f.plus(1000), "")
	f.now = f.now.Add(4 * day)
	if v := f.churn(id); v.Blocked || !v.First || v.Order != o.ID {
		t.Fatal(v)
	}
}

func TestChurnExpiredOrderHistory(t *testing.T) {
	for _, scenario := range []string{"legacy extension", "later refund", "later manual card", "queued renewal"} {
		t.Run(scenario, func(t *testing.T) {
			f := newShop(t)
			id := f.user("visit", "")
			f.fund(id, 5000, 0)
			f.readyCard("first", "plus")
			p := f.plus(1000)
			o := f.buy(id, p, "")
			switch scenario {
			case "legacy extension":
				f.oldRenewal(o, 900)
			case "queued renewal":
				f.buy(id, f.renewal(900), o.ID)
			}
			end := f.order(o.ID).ends
			f.now = time.Unix(end, 0).Add(day)
			exclusiveOK(t, f.st.ShopPass())
			switch scenario {
			case "later refund":
				f.readyCard("later", "plus")
				next := f.buy(id, p, "")
				f.now = f.now.Add(day)
				_, err := f.st.RefundOrder(next.ID, "", "platform")
				exclusiveOK(t, err)
			case "later manual card":
				card := f.readyCard("manual", "plus")
				f.days(card.ID, 7)
				exclusiveOK(t, f.st.AssignExclusive(card.ID, id, "platform"))
				f.now = f.now.Add(8 * day)
			}
			f.now = f.now.Add(2 * day)
			v := f.churn(id)
			listed := !v.Blocked && v.Order == o.ID
			if v.Expiry != end || v.Renewed != (scenario == "queued renewal") || listed != (scenario == "legacy extension") {
				t.Fatal(v)
			}
		})
	}
}

func TestChurnExpiredReplacementRemoved(t *testing.T) {
	for _, op := range []string{"move", "delete"} {
		t.Run(op, func(t *testing.T) {
			f := newShop(t)
			id := f.user("visit", "")
			f.fund(id, 1000, 0)
			f.readyCard("old", "plus")
			o := f.buy(id, f.plus(1000), "")
			f.now = f.now.Add(6 * day)
			exclusiveOK(t, f.st.ReissueOrder(o.ID, o.CardID, "", "platform"))
			card := f.readyCard("next", "plus")
			f.dispatch()
			f.now = time.Unix(f.order(o.ID).ends, 0).Add(3 * day)
			exclusiveOK(t, f.st.ShopPass())
			if op == "move" {
				_, err := f.st.MoveToPool(card.ID, f.moveInput(card.ID, f.pool("main"), "1"))
				exclusiveOK(t, err)
			} else {
				p, err := f.st.PreviewAccountDeletion(card.ID)
				exclusiveOK(t, err)
				_, err = f.st.ConfirmAccountDeletion(card.ID, "platform", DeletionInput{ImpactVersion: p.ImpactVersion})
				exclusiveOK(t, err)
			}
			if v := f.churn(id); v.Blocked || v.Order != o.ID || v.End != v.Expiry || v.Renewed {
				t.Fatal(v)
			}
		})
	}
}

func TestChurnManualCardMovedAfterLastOrder(t *testing.T) {
	f := newShop(t)
	id := f.user("visit", "")
	other := f.user("other", "")
	p := f.plus(1000)
	f.readyCard("first", "plus")
	f.readyCard("second", "plus")
	for _, owner := range []string{id, other} {
		f.fund(owner, 1000, 0)
		f.buy(owner, p, "")
	}
	f.now = f.now.Add(29 * day)
	exclusiveOK(t, f.st.ShopPass())
	card := f.readyCard("manual", "plus")
	f.days(card.ID, 7)
	exclusiveOK(t, f.st.AssignExclusive(card.ID, id, "platform"))
	f.now = f.now.Add(8 * day)
	_, err := f.st.MoveToPool(card.ID, f.moveInput(card.ID, f.pool("main"), "1"))
	exclusiveOK(t, err)
	if v := f.churn(id); !v.Blocked || v.Renewed {
		t.Fatal("manual service was forgotten", v)
	}
	if v := f.churn(other); v.Blocked || v.Order == "" {
		t.Fatal("unrelated customer suppressed", v)
	}
}

func TestChurnRepairedCardGrace(t *testing.T) {
	f := newShop(t)
	id := f.user("visit", "")
	f.fund(id, 1000, 0)
	f.readyCard("first", "plus")
	o := f.buy(id, f.plus(1000), "")
	f.now = f.now.Add(6 * day)
	f.breakCard(o.CardID)
	f.now = f.now.Add(4 * day)
	f.relogin(o.CardID)
	if f.order(o.ID).Status != OrderActive || !f.churn(id).Blocked {
		t.Fatal("reminder on recovery")
	}
	f.now = f.now.Add(3*day - time.Second)
	if !f.churn(id).Blocked {
		t.Fatal("grace ended early")
	}
	// A support reply also has status active but is not a recovery.
	exclusiveOK(t, f.st.RequestHelp(o.ID, id, "test"))
	exclusiveOK(t, f.st.AnswerHelp(o.ID, 1, "done", "platform"))
	f.now = f.now.Add(time.Second)
	if v := f.churn(id); v.Blocked || !v.First || v.Order != o.ID || v.Since != o.started {
		t.Fatal(v)
	}
}
