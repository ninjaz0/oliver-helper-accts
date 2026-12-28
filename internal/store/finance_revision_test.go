package store

import (
	"math/rand/v2"
	"testing"
)

func financeAudit(t *testing.T, f *shopFixture, id, action, actor, card, detail string) {
	t.Helper()
	_, err := f.st.db.Exec("INSERT INTO audit_logs(id,action,actor,target_id,detail,at) VALUES(?,?,?,?,?,?)", id, action, actor, card, detail, f.now.Unix())
	exclusiveOK(t, err)
}
func financeRange(t *testing.T, f *shopFixture, from, to string) *FinanceReport {
	t.Helper()
	r, err := f.st.Finance(t.Context(), from, to, "", "")
	exclusiveOK(t, err)
	return r
}

func TestFinanceRestock(t *testing.T) {
	f := newShop(t)
	id := f.readyCard("again", "plus").ID
	financeAudit(t, f, "d1", "exclusive.assign", "platform", id, "")
	exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{{Kind: "cost", Account: id, Amount: finAmount(3000)}, {Kind: "sale", Account: id, Amount: finAmount(5000)}}, "platform"))
	f.now = f.now.Add(40 * day)
	financeAudit(t, f, "d2", "exclusive.assign", "platform", id, "")
	exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{{Kind: "sale", Account: id, Amount: finAmount(8000)}}, "platform"))
	r := financeRange(t, f, "2027-01-01", "2027-01-28")
	if r.Total.Profit != 8000 || r.Previous.Total.Profit != 2000 {
		t.Fatal(r.Total, r.Previous.Total)
	}
}
func TestFinanceResoldAndReissued(t *testing.T) {
	b := finFixture()
	at := finTime("01-01").Unix()
	b.addCard("a", 3000, at)
	for _, o := range []string{"o1", "o2"} {
		b.orders[o] = finSale{product: o, last: "a"}
		b.event("exclusive.assign", "shop:"+o, "a", at)
		b.event("shop.reissue", "platform", o, at+1)
		at += 86400
	}
	b.reconcile()
	r := b.report(finTime("01-01").AddDate(-1, 0, 0), finTime("01-01"), finTime("03-31"), "2025-12-31")
	if len(r.Losses) != 2 || r.Losses[0].Gross != 0 || len(r.Issues) != 0 || r.Total.Loss != 3000 || r.Total.Cost != 3000 {
		t.Fatal(r.Issues, r.Total)
	}
}
func TestFinanceCorrectMatch(t *testing.T) {
	f := newShop(t)
	a, b := f.readyCard("first", "plus").ID, f.readyCard("second", "plus").ID
	financeAudit(t, f, "a", "exclusive.assign", "shop:order", a, "")
	financeAudit(t, f, "missing", "shop.reissue", autoReissueActor, "order", "")
	financeAudit(t, f, "b", "exclusive.assign", "shop:order", b, "")
	financeAudit(t, f, "check", "shop.reissue", autoReissueActor, "order", "")
	save := func(r FinanceRecord) {
		t.Helper()
		exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{r}, "platform"))
	}
	save(FinanceRecord{Kind: "cost", Account: a, Amount: finAmount(1000)})
	save(FinanceRecord{Kind: "cost", Account: b, Amount: finAmount(2000)})
	rng := rand.New(rand.NewPCG(51, 17))
	m := FinanceRecord{Kind: "match", Ref: "check", Name: "封号"}
	for i := range 18 {
		m.Deleted = i%3 == 2
		if !m.Deleted {
			m.Account = a
			if i == 1 || i > 2 && rng.IntN(2) == 1 {
				m.Account = b
			}
		}

		m.Version = int64(i)
		save(m)
		r := financeRange(t, f, "2026-12-01", "2026-12-19")
		want := int64(1000)
		if m.Account == b {
			want = 2000
		}
		if m.Deleted {
			want = 0
		}
		if r.Total.Loss != want || r.Total.Cost != 3000 {
			t.Fatal(i, r.Total)
		}
	}
}
func TestFinanceStockLossBeforeSale(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		f := newShop(t)
		id := f.readyCard("stock", "plus").ID
		save := func(r FinanceRecord) {
			t.Helper()
			exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{r}, "platform"))
		}
		save(FinanceRecord{Kind: "cost", Account: id, Amount: finAmount(3000)})
		if blocked {
			_, err := f.st.db.Exec("UPDATE exclusive_accounts SET fault='blocked',fault_at=? WHERE id=?", f.now.Unix(), id)
			exclusiveOK(t, err)
			financeAudit(t, f, "blocked", "exclusive.fault", "scheduler", id, NoteBlocked)
		} else {
			save(FinanceRecord{Kind: "loss", Account: id, Day: "2026-12-19", Name: "过期"})
		}
		save(FinanceRecord{Kind: "recovery", Account: id, Day: "2026-12-19", Amount: finAmount(2000)})
		f.now = f.now.Add(40 * day)
		_, err := f.st.db.Exec("UPDATE exclusive_accounts SET fault='',fault_at=0 WHERE id=?", id)
		exclusiveOK(t, err)
		financeAudit(t, f, "assigned", "exclusive.assign", "shop:example", id, "")
		r := financeRange(t, f, "2027-01-01", "2027-01-28")
		if r.Total.Cost != 0 || r.Previous.Total.Loss != 1000 || r.Previous.Total.Recovered != 2000 {
			t.Errorf("blocked %v %+v %+v", blocked, r.Total, r.Previous.Total)
		}
	}
}
func TestFinanceSkipPeriod(t *testing.T) {
	f := newShop(t)
	for _, repeat := range []string{"month", "year"} {
		e := FinanceRecord{ID: NewID("fin"), Kind: "expense", Day: "2026-11-15", Name: "demo", Category: "其他", Amount: finAmount(1000), Repeat: repeat}
		save := func(items ...FinanceRecord) {
			t.Helper()
			exclusiveOK(t, f.st.SaveFinance(t.Context(), items, "platform"))
		}
		if repeat == "year" {
			e.Day = "2025-11-15"
		}
		save(e)
		date := "2026-12-15"
		e.Scope, e.Version, e.Period, e.Day, e.Amount = "single", 1, date[:7], date, finAmount(700)
		if repeat == "year" {
			e.Period = date[:4]
		}
		save(e)
		// Apply the rule from a different period to preserve this override.
		e.Scope, e.Version, e.Period, e.Day, e.Amount = "series", 2, "2026-11", "10", finAmount(1000)
		if repeat == "year" {
			e.Period, e.Day = "2025", "12-10"
		}
		save(e)
		r := financeRange(t, f, "2026-11-01", "2026-12-19")
		want := int64(1700)
		if repeat == "year" {
			want = 700
		}
		if r.Total.Other != want {
			t.Errorf("%s %v", repeat, r.Total)
		}
		e.Version, e.Deleted = 3, true
		save(e)
	}
}
func TestFinanceLastCardMismatch(t *testing.T) {
	b := finFixture()
	at := finTime("01-01").Unix()
	b.addCard("a", 100, at)
	b.addCard("b", 250, at)
	b.orders["o"] = finSale{last: "b"}
	b.event("exclusive.assign", "shop:o", "a", at)
	b.event("shop.reissue", "platform", "o", at+2)
	b.reconcile()
	if len(b.issues) != 1 || b.cards["a"].lost != 0 {
		t.Fatal(b.issues, b.cards["a"])
	}
}
func TestFinanceRecoverWithoutLoss(t *testing.T) {
	f := newShop(t)
	id := f.readyCard("direct", "plus").ID
	financeAudit(t, f, "one", "exclusive.assign", "platform", id, "")
	save := func(records ...FinanceRecord) error { return f.st.SaveFinance(t.Context(), records, "platform") }
	rec := FinanceRecord{Kind: "recovery", Account: id, Day: finDay(f.now.Unix()), Amount: finAmount(2100)}
	exclusiveOK(t, save(FinanceRecord{Kind: "cost", Account: id, Amount: finAmount(3000)}, rec))
	if save(rec) == nil {
		t.Fatal("overpaid")
	}
	r := financeRange(t, f, "2026-12-01", finDay(f.now.Unix()))
	if r.Total.Account != 900 || r.Total.Loss != 0 || r.Total.Cost != 900 {
		t.Fatal(r.Total)
	}
}

func TestFinanceAdministratorHistory(t *testing.T) {
	f := newShop(t)
	id := f.readyCard("work", "plus").ID
	person := readyAdministrator(t, f.st, "operator")
	// Only the classification recorded at the time of an event counts.
	financeAudit(t, f, "old", "exclusive.assign", "platform", id, "")
	exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{{Kind: "cost", Account: id, Amount: finAmount(3000)}, {Kind: "sale", Account: id, Ref: "old", Amount: finAmount(7500)}}, "platform"))
	clean := f.readyCard("office", "plus").ID
	exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{{Kind: "cost", Account: clean, Amount: finAmount(2000)}}, "platform"))
	for _, card := range []string{id, clean} {
		exclusiveOK(t, f.st.RecordAudit(person, "platform", "exclusive.assign", "exclusive", card, "测试"))
		if err := f.st.SaveFinance(t.Context(), []FinanceRecord{{Kind: "sale", Account: card, Amount: finAmount(100)}}, "platform"); err == nil {
			t.Fatal("self use accepted sale")
		}
	}
	for range 2 {
		r := financeRange(t, f, "2026-12-01", finDay(f.now.Unix()))
		if r.Total.Income != 7500 || r.Total.Account != 5000 || r.Total.Sold != 1 {
			t.Fatal(r.Total)
		}
		cards, n := r.Accounts("direct", "", 0)
		if n != 2 {
			t.Fatal(cards)
		}
		// The list adds up to the total, and nothing asks for a price.
		cost := int64(0)
		for _, c := range cards {
			cost += *c.Cost.Amount
			if c.ID == id && (c.SelfUse || len(c.Sales) != 1 || c.Sales[0].Ref != "old") || c.ID == clean && (!c.SelfUse || c.Direct || c.Sale != nil || c.Sales != nil) {
				t.Fatal(c)
			}
		}
		if cost != 5000 || r.Products["direct"].Account != cost {
			t.Fatal(cost, r.Products["direct"])
		}
		_, err := f.st.db.Exec("UPDATE tenants SET is_admin=0 WHERE id=?", person)
		exclusiveOK(t, err)
		exclusiveOK(t, f.st.RecordAudit(person, "platform", "测试", "tenant", person, ""))
	}
}
