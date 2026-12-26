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
	action(before, "copy")
	if get() != before {
		t.Fatal("copy changed customer")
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
	if n != 4 {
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
