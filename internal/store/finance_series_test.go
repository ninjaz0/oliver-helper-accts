package store

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

func TestFinanceFrozenRepeat(t *testing.T) {
	f := newShop(t)
	save := func(items ...FinanceRecord) error { return f.st.SaveFinance(t.Context(), items, "platform") }
	e := FinanceRecord{ID: NewID("fin"), Kind: "expense", Repeat: "month", Day: "2026-01-15", Name: "示例", Category: "其他", Amount: finAmount(1000)}
	exclusiveOK(t, save(e))
	e.Version, e.Period, e.Scope, e.Deleted = 1, "2026-02", "single", true
	exclusiveOK(t, save(e))
	e.Version, e.Repeat, e.Period, e.Day, e.Scope, e.Deleted = 2, "year", "2026", "01-15", "series", false
	if save(e) == nil {
		t.Fatal("accepted annual change", financeRange(t, f, "2026-01-01", "2026-12-19").Total)
	}
}

func TestFinanceOnePerPeriod(t *testing.T) {
	f := newShop(t)
	save := func(items ...FinanceRecord) {
		t.Helper()
		exclusiveOK(t, f.st.SaveFinance(t.Context(), items, "platform"))
	}
	e := FinanceRecord{ID: NewID("fin"), Kind: "expense", Repeat: "month", Day: "2026-01-15", Name: "示例", Category: "其他", Amount: finAmount(1000)}
	save(e)
	e.Day, e.Period, e.Scope, e.Version, e.Amount = "15", "2026-03", "future", 1, finAmount(1500)
	save(e)
	e.Day, e.Period, e.Scope, e.Version, e.Amount = "10", "2026-01", "series", 2, finAmount(1000)
	save(e)
	r := financeRange(t, f, "2026-03-01", "2026-03-31")
	if len(r.Entries) != 1 || r.Entries[0].Date != "2026-03-10" || r.Total.Other != 1000 {
		t.Fatal("March", r.Entries)
	}
}

func TestFinanceLastCardSecondDelivery(t *testing.T) {
	b := finFixture()
	at := finTime("01-03").Unix()
	b.addCard("returned", 900, at)
	b.event("exclusive.assign", "shop:first", "returned", at)
	b.orders["second"] = finSale{last: "returned"}
	b.event("shop.reissue", "platform", "second", at+100)
	b.reconcile()
	if len(b.issues) != 1 || len(b.issues[0].Choices) != 1 || b.issues[0].Choices[0].ID != "returned" || b.issues[0].Choices[0].Assigned != "" {
		t.Fatal(b.issues)
	}
	exclusiveOK(t, b.checkRecord(FinanceRecord{Kind: "match", Account: "returned", Ref: b.issues[0].Ref, Name: "手动补发"}, "2026-01-03"))
}

func TestFinanceSeriesEdits(t *testing.T) {
	f := newShop(t)
	e := FinanceRecord{ID: NewID("fin"), Kind: "expense", Repeat: "month", Day: "2026-01-31", Name: "示例", Category: "其他", Amount: finAmount(1000)}
	save := func() {
		t.Helper()
		exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{e}, "platform"))
		e.Version++
	}
	save()
	e.Scope, e.Period, e.Day, e.Amount = "future", "2026-02", "31", finAmount(1200)
	save()
	e.Scope, e.Period, e.Day, e.Amount = "single", "2026-03", "2026-04-30", finAmount(700)
	save()
	e.Period, e.Deleted = "2026-05", true
	save()
	e.Scope, e.Period, e.Deleted = "stop", "2026-06", false
	save()
	e.Scope, e.Period, e.Day, e.Amount = "series", "2026-04", "30", finAmount(1400)
	save()
	r := financeRange(t, f, "2026-04-01", "2026-12-19")
	if len(r.Entries) != 2 || r.Entries[0].Date != "2026-04-30" || r.Entries[1].Date != "2026-04-30" || r.Entries[0].Period == r.Entries[1].Period || r.Total.Other != 2100 {
		t.Fatal(r.Entries, r.Total)
	}
	r = financeRange(t, f, "2026-01-01", "2026-12-19")
	if len(r.Entries) != 4 || r.Total.Other != 4900 || r.Days["2026-02-28"].Other != 1400 {
		t.Fatal(r.Entries, r.Total)
	}
	deletionCount(t, f.st, 1, "SELECT count(*) FROM finance_records WHERE current=1")
	e.Deleted = true
	save()
	r = financeRange(t, f, "2026-01-01", "2026-12-19")
	if len(r.Entries) > 0 || r.Total.Other != 0 {
		t.Fatal(r.Entries)
	}
}

// The oracle writes every affected calendar slot separately. It never
// searches a rule list, and computes short months by walking back from day 31.
func TestFinanceSeriesCalendar(t *testing.T) {
	rng := rand.New(rand.NewPCG(72, 19))
	type line struct {
		period, date, name string
		amount             int64
		special            bool
	}
	for _, annual := range []bool{false, true} {
		repeat, layout, first, step, count := "month", "2006-01", "2021-01-31", 1, 60
		if annual {
			repeat, layout, first, step, count = "year", "2006", "2000-02-29", 12, 25
		}
		for trial := range 30 {
			b := finFixture()
			begin := time.Date(2021, 1, 1, 0, 0, 0, 0, beijingFinance)
			if annual {
				begin = time.Date(2000, 1, 1, 0, 0, 0, 0, beijingFinance)
			}
			days := make([]line, count)
			for i := range days {
				days[i].period = begin.AddDate(0, i*step, 0).Format(layout)
			}
			stop := count
			var current FinanceRecord
			for round := range 40 {
				op := []string{"future", "future", "single", "single", "series"}[rng.IntN(5)]
				n := rng.IntN(stop)
				switch round {
				case 0:
					op = ""
					n = 0
				case 1, 2:
					op = "future"
					n = 10 - round
				case 3, 4:
					op = "single"
					n = round
				case 5, 28:
					op = "series"
				case 26:
					op = "stop"
					n = count - 3
				}
				amount := rng.Int64N(3000) + 1
				dd := 28 + rng.IntN(4)
				mm := 2
				if annual {
					dd = 28 + rng.IntN(2)
					if round > 5 && rng.IntN(2) == 0 {
						mm = 1 + rng.IntN(12)
					}
				}
				if round <= 2 {
					dd = 31
					if annual {
						dd = 29
					}
				}
				day := fmt.Sprintf("%02d", dd)
				if annual {
					day = fmt.Sprintf("%02d-%02d", mm, dd)
				}
				e := FinanceRecord{Kind: "expense", ID: "sample", Repeat: repeat, Period: days[n].period, Scope: op, Day: day, Amount: &amount, Category: "其他", Name: fmt.Sprint(round)}
				switch op {
				case "stop":
					stop = n
				case "single":
					e.Day = begin.AddDate(0, (n+1)*step, 3).Format(time.DateOnly)
					e.Deleted = round == 3 || round > 4 && rng.IntN(3) == 0
					if e.Deleted {
						amount = 0
					}
					days[n] = line{days[n].period, e.Day, e.Name, amount, true}
				default:
					if op == "" {
						e.Day, e.Period = first, ""
					}
					if days[n].amount > 0 {
						days[n].special = false
					}
					if op == "series" {
						n = 0
					}
					for j := n; j < stop; j++ {
						if days[j].special {
							continue
						}
						month := begin.AddDate(0, j*step, 0)
						if annual {
							month = month.AddDate(0, mm-1, 0)
						}
						d := month.AddDate(0, 0, dd-1)
						for d.Month() != month.Month() {
							d = d.AddDate(0, 0, -1)
						}
						days[j] = line{days[j].period, d.Format(time.DateOnly), e.Name, amount, false}
					}
				}
				exclusiveOK(t, e.editEntry(current, "2026-12-19"))
				current = e
				b.records["sample"] = e
				from, to := begin, begin.AddDate(0, count*step, -1)
				if round > 6 && round%3 == 0 {
					from = begin.AddDate(0, rng.IntN(count)*step, 0)
					to = from.AddDate(0, step, -1)
				}
				report := b.report(from.AddDate(0, 0, -1), from, to, from.AddDate(0, 0, -1).Format(time.DateOnly))
				want := map[string]line{}
				var sum int64
				for _, v := range days[:stop] {
					if v.amount > 0 && v.date >= from.Format(time.DateOnly) && v.date <= to.Format(time.DateOnly) {
						want[v.period] = v
						sum += v.amount
					}
				}
				for _, row := range report.Entries {
					v, ok := want[row.Period]
					if !ok || row.Date != v.date || *row.Amount != v.amount || row.Name != v.name {
						t.Fatalf("%s %d/%d %s got %+v want %+v", repeat, trial, round, op, row, v)
					}
					delete(want, row.Period)
				}
				if len(want) > 0 || report.Total.Other != sum {
					t.Fatal(repeat, trial, round, want, sum, report.Total)
				}
			}
		}
	}
}

func TestFinanceSeriesValidation(t *testing.T) {
	f := newShop(t)
	save := func(e FinanceRecord) error { return f.st.SaveFinance(t.Context(), []FinanceRecord{e}, "platform") }
	e := FinanceRecord{ID: NewID("fin"), Kind: "income", Repeat: "year", Day: "2024-02-29", Name: "示例", Category: "其他", Amount: finAmount(1000)}
	exclusiveOK(t, save(e))
	e.Version, e.Scope, e.Period, e.Day = 1, "future", "2025", "02-29"
	for _, change := range []func(*FinanceRecord){
		func(v *FinanceRecord) { v.Day = "02-30" },
		func(v *FinanceRecord) { v.Day = "2025-02-28" },
		func(v *FinanceRecord) { v.Period = "2025-02" },
		func(v *FinanceRecord) { v.Period = "2023" },
		func(v *FinanceRecord) { v.Period = "2027" },
		func(v *FinanceRecord) { v.Scope = "single" },
		func(v *FinanceRecord) { v.Repeat = "" },
		func(v *FinanceRecord) { v.Rules = []financeRule{{From: "2024"}} },
		func(v *FinanceRecord) { v.Singles = map[string]*financeRule{"2024": nil} },
		func(v *FinanceRecord) { v.Until = "2025" },
	} {
		bad := e
		change(&bad)
		if save(bad) == nil {
			t.Fatal(bad)
		}
	}
	e.Amount = finAmount(1300)
	exclusiveOK(t, save(e))
	if save(e) == nil {
		t.Fatal("stale write accepted")
	}
	e.Version, e.Scope, e.Period, e.Deleted = 2, "future", "2026", true
	exclusiveOK(t, save(e))
	r := financeRange(t, f, "2024-01-01", "2026-12-19")
	if r.Total.OtherIncome != 2300 || len(r.Entries) != 2 || r.Entries[1].Date != "2024-02-29" || r.Entries[0].Date != "2025-02-28" || r.Entries[0].Day != "02-29" {
		t.Fatal(r.Total, r.Entries)
	}
}

// Editing March itself must replace its one-off amount, without reviving
// May or changing the separate June adjustment.
func TestFinanceSeriesEditFromSingle(t *testing.T) {
	for _, scope := range []string{"future", "series"} {
		t.Run(scope, func(t *testing.T) {
			f := newShop(t)
			e := FinanceRecord{ID: NewID("fin"), Kind: "expense", Repeat: "month", Day: "2026-02-15", Name: "示例", Category: "其他", Amount: finAmount(1000)}
			save := func() {
				t.Helper()
				exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{e}, "platform"))
				e.Version++
			}
			save()
			e.Scope, e.Period, e.Day, e.Amount = "single", "2026-03", "2026-03-15", finAmount(700)
			save()
			e.Period, e.Deleted = "2026-05", true
			save()
			e.Period, e.Day, e.Amount, e.Deleted = "2026-06", "2026-06-16", finAmount(800), false
			save()
			e.Scope, e.Period, e.Day, e.Amount = scope, "2026-03", "15", finAmount(1200)
			save()
			r := financeRange(t, f, "2026-02-01", "2026-06-30")
			feb := int64(1000)
			if scope == "series" {
				feb = 1200
			}
			want := map[string]int64{"2026-02-15": feb, "2026-03-15": 1200, "2026-04-15": 1200, "2026-06-16": 800}
			if len(r.Entries) != len(want) {
				t.Fatalf("unexpected entries: %v", r.Entries)
			}
			for _, row := range r.Entries {
				if *row.Amount != want[row.Date] {
					t.Fatalf("%s got %d, want %d", row.Date, *row.Amount, want[row.Date])
				}
				delete(want, row.Date)
			}
		})
	}
}
