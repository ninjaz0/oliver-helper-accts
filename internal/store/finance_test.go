package store

import (
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"testing"
	"time"
)

func finAmount(v int64) *int64   { return &v }
func finTime(d string) time.Time { v, _ := finDate("2026-" + d); return v }
func finFixture() *financeBook {
	return &financeBook{orders: map[string]finSale{}, cards: map[string]*finCard{}, records: map[string]FinanceRecord{}, auto: map[finMoment][]string{}, moved: map[string]string{}}
}
func (b *financeBook) addCard(id string, amount, at int64) {
	b.cards[id] = &finCard{id: id, created: at}
	b.records["cost:"+id] = FinanceRecord{Kind: "cost", Account: id, Amount: finAmount(amount)}
}
func (b *financeBook) event(action, actor, target string, at int64) string {
	id := fmt.Sprint(len(b.audit) + 1)
	b.audit = append(b.audit, finAudit{id, action, actor, target, at})
	return id
}

func TestFinanceExamples(t *testing.T) {
	jan, feb := finTime("01-01").Unix(), finTime("02-01").Unix()
	for _, tc := range []struct {
		name                                           string
		income, normal, pool, loss, other, fee, profit int64
	}{
		{"补发一次", 10000, 3500, 0, 3000, 0, 0, 3500},
		{"补发两次", 10000, 2500, 0, 6500, 0, 0, 1000},
		{"两次后赔回", 10000, 2500, 0, 4500, 0, 0, 3000},
		{"补发后退款", 0, 3500, 0, 3000, 0, 0, -6500},
		{"等待中退款", 0, 0, 0, 3000, 0, 0, -3000},
		{"部分退款", 6000, 3000, 0, 0, 0, 0, 3000},
		{"续费换新", 19000, 6500, 0, 0, 0, 0, 12500},
		{"礼品码", 9000, 3000, 0, 0, 0, 0, 6000},
		{"礼品码退款", 4500, 3000, 0, 0, 0, 0, 1500},
		{"拼团", 12000, 0, 0, 0, 0, 0, 12000},
		{"会员和券", 9000, 3000, 0, 0, 0, 0, 6000},
		{"直接分配", 8500, 3000, 0, 0, 0, 0, 5500},
		{"转号池", 10000, 3000, 1800, 0, 0, 0, 5200},
		{"报废再删", 0, 0, 0, 3000, 0, 0, -3000},
		{"到期删除", 10000, 3000, 0, 0, 0, 0, 7000},
		{"跨月补发", 0, 500, 0, 3000, 0, 0, -3500},
		{"重复支出和手续费", 0, 0, 0, 0, 2400, 51, -2451},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := finFixture()
			order := func(ref string, cash, bonus int64) {
				b.orders[ref] = finSale{product: "p", name: "示例", at: jan, cash: cash, bonus: bonus}
			}
			order("o", 10000, 0)
			b.addCard("a", 3000, jan)
			b.event("exclusive.assign", "shop:o", "a", jan)
			from := finTime("01-01")
			switch tc.name {
			case "补发一次", "补发两次", "两次后赔回", "补发后退款", "等待中退款", "跨月补发":
				b.event("shop.reissue", autoReissueActor, "o", feb)
				b.auto[finMoment{"o", feb}] = []string{"a"}
				if tc.name != "等待中退款" {
					b.addCard("b", 3500, feb)
					b.event("exclusive.assign", "shop:o", "b", feb)
				}
				if tc.name == "跨月补发" {
					from = finTime("02-01")
				}
				if tc.name == "补发两次" || tc.name == "两次后赔回" {
					b.event("shop.reissue", "platform_key", "o", feb)
					b.addCard("c", 2500, feb)
					b.event("exclusive.assign", "shop:o", "c", feb)
					if tc.name == "两次后赔回" {
						b.records["pay"] = FinanceRecord{Kind: "recovery", Account: "b", Day: "2026-02-02", Amount: finAmount(2000)}
					}
				}
				if tc.name == "补发后退款" || tc.name == "等待中退款" {
					b.refunds = []finPayment{{"o", feb, 10000, 0}}
				}
			case "部分退款":
				order("o", 8000, 2000)
				b.refunds = []finPayment{{"o", feb, 2000, 500}}
			case "续费换新":
				order("renew", 9000, 0)
				b.addCard("b", 3500, feb)
				b.event("exclusive.assign", "shop:renew", "b", feb)
			case "礼品码", "礼品码退款":
				b.orders["o"] = finSale{product: "p", at: feb, gift: true}
				order("gift", 9000, 0)
				if tc.name == "礼品码退款" {
					b.refunds = []finPayment{{"gift", feb, 4500, 0}}
				}
			case "拼团":
				b.audit = nil
				for _, id := range []string{"o", "p", "q"} {
					order(id, 6000, 0)
				}
				b.refunds = []finPayment{{"waiting", jan, 6000, 0}, {"o", feb, 6000, 0}}
			case "会员和券":
				order("o", 9000, 0)
			case "直接分配":
				delete(b.orders, "o")
				b.audit[0].actor = "platform_key"
				b.records["sale:1"] = FinanceRecord{Kind: "sale", Amount: finAmount(7500)}
				b.records["plus"] = FinanceRecord{Kind: "income", Amount: finAmount(1000), Day: "2026-01-31"}
			case "转号池":
				b.cards["a"].deleted = feb
				b.moved["new"] = "a"
				b.addCard("pool", 1800, feb)
				b.cards["pool"].pool = true
			case "报废再删":
				b.audit = nil
				delete(b.orders, "o")
				b.cards["a"].deleted = feb
				b.records["loss:a"] = FinanceRecord{Kind: "loss", Name: "报废", Day: "2026-01-31"}
			case "到期删除":
				b.cards["a"].deleted = feb
			case "重复支出和手续费":
				b = finFixture()
				b.credits = []finPayment{{"pay", jan, 10100, 0}}
				b.records["rate"] = FinanceRecord{Kind: "rate", Amount: finAmount(50), Day: "2026-01-01"}
				b.records["rent"] = FinanceRecord{Kind: "expense", Day: "2026-01-31", Repeat: "month", Until: "2026-03-01", Amount: finAmount(1200)}
			}
			b.reconcile()
			r := b.report(finTime("01-01").AddDate(-1, 0, 0), from, finTime("03-31"), from.AddDate(0, 0, -1).Format(time.DateOnly))
			v := r.Total
			if v.Income != tc.income || v.Account != tc.normal || v.Pool != tc.pool || v.Loss != tc.loss || v.Other != tc.other || v.Fees != tc.fee || v.Profit != tc.profit || len(r.Issues) > 0 {
				t.Fatalf("%+v issues %v", v, r.Issues)
			}
			if tc.name == "部分退款" && (v.Bonus != 1500 || v.Sold != 1) || tc.name == "跨月补发" && r.Previous.Total.Profit != 7000 || tc.name == "拼团" && v.Sold != 2 || tc.name == "礼品码" && v.Sold != 1 || tc.name == "重复支出和手续费" && r.Entries[0].Date != "2026-02-28" {
				t.Fatal(v)
			}
		})
	}
}

// The oracle knows only what was paid and which purchases have left stock.
// It does not replay the accounting transfers used by the report.
func TestFinanceRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(47, 902))
	base := finTime("01-01").Unix()
	for trial := range 100 {
		b := finFixture()
		spent := map[string]int64{}
		var cash, lost int64
		for i := range 40 {
			order := fmt.Sprint(i)
			price := rng.Int64N(10000) + 1
			cash += price
			at := base + int64(i)*86400
			b.orders[order] = finSale{product: "demo", cash: price, at: at}
			if rng.IntN(2) == 0 {
				n := rng.Int64N(price + 1)
				cash -= n
				b.refunds = append(b.refunds, finPayment{order, at + 600, n, 0})
			}
			for j := 0; ; j++ {
				card := fmt.Sprintf("%d-%d", i, j)
				n := rng.Int64N(8000)
				b.addCard(card, n, at)
				spent[card] = n
				scrapped := rng.IntN(6) == 0
				if scrapped {
					b.records["loss:"+card] = FinanceRecord{ID: "loss:" + card, Kind: "loss", Name: "过期", Account: card, Day: finDay(at)}
					lost += n
				}
				b.event("exclusive.assign", "shop:"+order, card, at)
				if rng.IntN(2) == 0 {
					b.cards[card].deleted = at + 120
				}
				if rng.IntN(3) == 0 {
					b.moved["pool"+card] = card
					b.cards[card].deleted = at + 120
					break
				}
				if rng.IntN(2) == 0 {
					break
				}
				b.event("shop.reissue", "platform_key", order, at)
				if !scrapped {
					lost += n
				}
				if b.cards[card].deleted == 0 && rng.IntN(2) == 0 {
					// A second direct allocation earns a new price, not a new purchase.
					extra := rng.Int64N(5000)
					ref := b.event("exclusive.assign", "platform", card, at+90)
					b.records["sale:"+ref] = FinanceRecord{Kind: "sale", Amount: finAmount(extra)}
					cash += extra
				}
			}
			if rng.IntN(3) == 0 {
				next := "renew" + order
				b.orders[next] = finSale{product: "renew", at: at + 600, cash: 1300}
				cash += 1300
				b.addCard(next, 755, at)
				spent[next] = 755
				b.event("exclusive.assign", "shop:"+next, next, at+600)
			}
		}
		// January and March still occur after the schedule moves. February
		// remains excluded even when it was skipped on a different day.
		fee := rng.Int64N(900) + 1
		b.records["series"] = FinanceRecord{ID: "series", Kind: "expense", Day: fmt.Sprintf("2026-01-%02d", rng.IntN(29)+2), Repeat: "month", Amount: finAmount(fee)}
		b.records["skip"] = FinanceRecord{Kind: "skip", Ref: "series", Day: fmt.Sprintf("2026-02-%02d", rng.IntN(28)+1)}
		b.reconcile()
		got := b.report(finTime("01-01").AddDate(-1, 0, 0), finTime("01-01"), finTime("04-01"), "2025-12-31")
		profit := cash - 2*fee
		for _, cost := range spent {
			profit -= cost
		}
		v := got.Total
		if profit != v.Profit || v.Profit != v.Income-v.Account-v.Pool-v.Loss-v.Other-v.Fees || len(got.cards) != len(spent) || v.Loss != lost || len(got.Issues) > 0 {
			t.Fatalf("trial %d expected %d, got %+v", trial, profit, v)
		}
	}
}

func TestFinanceLarge(t *testing.T) {
	if os.Getenv("ACCTS_FINANCE_BENCH") != "1" {
		t.Skip("opt-in report latency measurement")
	}
	s := openTestStore(t)
	const seed = `
 CREATE TEMP TABLE nums(n INTEGER PRIMARY KEY);
 INSERT INTO nums WITH RECURSIVE n(x) AS(VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<100000) SELECT x FROM n;
 INSERT INTO tenants(id,name,created_at) SELECT 'u'||n,'sample'||n,1 FROM nums WHERE n<=10000;
 INSERT INTO wallets(tenant_id,cash) SELECT id,1234 FROM tenants;
 INSERT INTO shop_products(id,name,price,effect,created_at,updated_at) VALUES('p','示例',1500,'exclusive',1,1);
 INSERT INTO shop_orders(id,tenant_id,product_id,name,effect,plan,days,rebate_bp,cash,bonus,status,paid_at,idem,card_id,started_at)
 SELECT 'o'||n,'u'||(n%10000+1),'p','示例','exclusive','demo',28,0,1500,0,'ended',1768000000+n,'i'||n,CASE WHEN n<=20000 THEN 'exc_'||n ELSE '' END,1768000000+n FROM nums;
 INSERT INTO wallet_entries(tenant_id,kind,cash,bonus,cash_after,bonus_after,ref,actor,at) SELECT tenant_id,'order',-1500,0,0,0,id,'system',paid_at FROM shop_orders;
 INSERT INTO exclusive_accounts(id,email,enc_profile,created_at,ends_at,service_started_at)
 SELECT 'exc_'||n,'sample'||n||'@example.invalid',X'00',1767999999,1778000000,1768000000+n FROM nums WHERE n<=20000;
 INSERT INTO audit_logs(id,actor,action,target_id,at) SELECT 'log'||n,'system','shop.order','o'||n,1768000000+n FROM nums;
 INSERT INTO audit_logs(id,actor,action,target_id,at) SELECT 'a'||n,'shop:o'||n,'exclusive.assign','exc_'||n,1768000000+n FROM nums WHERE n<=20000;
 INSERT INTO finance_records(id,version,kind,account_id,payload,current) SELECT 'cost:'||id,1,'cost',id,json_object('id','cost:'||id,'kind','cost','account',id,'amount',500),1 FROM exclusive_accounts;
 `
	_, err := s.db.Exec(seed)
	exclusiveOK(t, err)
	s.SetClock(func() time.Time { return finTime("04-01") })
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	var worst time.Duration
	var count int
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			v, err := s.Wallet("u3")
			worst = max(worst, time.Since(start))
			count++
			if err != nil || v.Cash != 1234 {
				t.Errorf("wallet %v %v", v, err)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	start := time.Now()
	r, err := s.Finance(t.Context(), "2026-01-01", "2026-01-31", "", "")
	elapsed := time.Since(start)
	close(stop)
	wg.Wait()
	exclusiveOK(t, err)
	if r.Total.Income != 150000000 || r.Total.Account != 10000000 || count == 0 {
		t.Fatal(r.Total, count)
	}
	start = time.Now()
	again, err := s.Finance(t.Context(), "2026-01-01", "2026-01-31", "", "")
	exclusiveOK(t, err)
	if again != r {
		t.Fatal("cache miss")
	}
	t.Logf("cold=%s balance max=%s samples=%d cached=%s", elapsed, worst, count, time.Since(start))
}

func TestFinanceActualRecords(t *testing.T) {
	f := newShop(t)
	s := f.st
	u := f.user("example", "")
	f.fund(u, 8400, 1600)
	first := f.readyCard("first", "plus")
	o := f.buy(u, f.plus(10000), "")
	report := func() *FinanceReport {
		t.Helper()
		v, err := s.Finance(t.Context(), "2026-12-01", finDay(f.now.Unix()), "", "")
		exclusiveOK(t, err)
		return v
	}
	write := func(rs ...FinanceRecord) error { return s.SaveFinance(t.Context(), rs, "platform") }
	if r := report(); r.Missing != 1 || r.Total.Income != 8400 || r.Total.Bonus != 1600 {
		t.Fatal(r)
	}
	if write(FinanceRecord{Kind: "sale", Account: first.ID, Amount: finAmount(300)}) == nil {
		t.Fatal("priced a shop order twice")
	}
	cost := FinanceRecord{Kind: "cost", Account: first.ID, Amount: finAmount(3000)}
	exclusiveOK(t, write(cost))
	if write(cost) == nil {
		t.Fatal("stale version")
	}
	if r := report(); r.Total.Profit != 5400 || r.Missing != 0 {
		t.Fatal(r)
	}
	for i, n := range []int64{3500, 2500} {
		exclusiveOK(t, s.ReissueOrder(o.ID, f.order(o.ID).CardID, "", "platform"))
		card := f.readyCard(fmt.Sprintf("next%d", i), "plus")
		exclusiveOK(t, write(FinanceRecord{Kind: "cost", Account: card.ID, Amount: finAmount(n)}))
		f.dispatch()
	}
	r := report()
	if r.Total.Profit != -600 || r.Total.Loss != 6500 || len(r.Losses) != 2 || len(r.Issues) != 0 {
		t.Fatal(r.Total, r.Losses, r.Issues)
	}
	rec := FinanceRecord{Kind: "recovery", Account: first.ID, Day: "2026-12-19", Amount: finAmount(2000)}
	exclusiveOK(t, write(rec))
	if write(rec) == nil {
		t.Fatal("excess recovery")
	}
	if r = report(); r.Total.Loss != 4500 || r.Total.Profit != 1400 {
		t.Fatal(r.Total)
	}
	f.now = time.Unix(f.order(o.ID).ends, 0).Add(day)
	exclusiveOK(t, s.ShopPass())
	last := f.order(o.ID).CardID
	moved, err := s.MoveToPool(last, f.moveInput(last, f.pool("one"), "1"))
	exclusiveOK(t, err)
	if r = report(); r.Total.Pool != 0 || r.Total.Account != 2500 || r.Total.Loss != 4500 || r.Missing != 0 {
		t.Fatal(r.Total, r.Missing)
	}
	if write(FinanceRecord{Kind: "cost", Account: moved.MovedTo.AccountID, Amount: finAmount(110)}) == nil {
		t.Fatal("second charge after move")
	}
	deleteForTest(t, s, first.ID)
	if r = report(); r.Total.Profit != 1400 || len(r.Losses) != 2 {
		t.Fatal(r.Total)
	}
	stock := f.readyCard("stock", "plus")
	deleteForTest(t, s, stock.ID)
	if report().Missing != 1 {
		t.Fatal("deleted purchase missing")
	}
	exclusiveOK(t, write(FinanceRecord{Kind: "cost", Account: stock.ID, Amount: finAmount(0)}))
	if r = report(); r.Missing != 0 || len(r.Losses) != 3 {
		t.Fatal(r.Missing, r.Losses)
	}
	f.wallet(u, 0, 0)
	deletionCount(t, s, 0, "SELECT COUNT(*) FROM audit_logs WHERE target_type='finance' AND tenant_id<>''")
}

func TestFinanceDirectAndRecurrence(t *testing.T) {
	f := newShop(t)
	s := f.st
	id := f.readyCard("direct", "plus").ID
	u := exclusiveUser(t, s, "example")
	exclusiveOK(t, s.AssignExclusive(id, u, "platform"))
	entry := FinanceRecord{ID: NewID("fin"), Kind: "expense", Day: "2026-01-31", Repeat: "month", Amount: finAmount(1000), Name: "demo", Category: "example"}
	exclusiveOK(t, s.SaveFinance(t.Context(), []FinanceRecord{{Kind: "sale", Account: id, Amount: finAmount(7500)}, {Kind: "cost", Account: id, Amount: finAmount(3000)}, entry}, "platform"))
	entry.Version = 1
	entry.Until = "2026-04-01"
	exclusiveOK(t, s.SaveFinance(t.Context(), []FinanceRecord{entry, {Kind: "skip", Ref: entry.ID, Day: "2026-02-28"}}, "platform"))
	r, err := s.Finance(t.Context(), "2026-01-01", "2026-12-19", "", "")
	exclusiveOK(t, err)
	if r.Total.Profit != 2500 || r.Total.Other != 2000 || r.Entries[0].Date != "2026-03-31" || r.Products["direct"].Profit != 4500 {
		t.Fatal(r.Total, r.Entries)
	}
	entry.Version = 2
	entry.Deleted = true
	exclusiveOK(t, s.SaveFinance(t.Context(), []FinanceRecord{entry}, "platform"))
	r, err = s.Finance(t.Context(), "2026-01-01", "2026-12-19", "", "")
	exclusiveOK(t, err)
	if r.Total.Profit != 4500 {
		t.Fatal(r.Total)
	}
}
func TestFinanceUncertain(t *testing.T) {
	b := finFixture()
	at := finTime("01-01").Unix()
	b.addCard("a", 500, at)
	b.addCard("b", 300, at)
	b.orders["first"] = finSale{last: "b"}
	b.addCard("unrelated", 100, at)
	b.event("exclusive.assign", "shop:other", "a", at)
	b.event("shop.reissue", "system", "first", at)
	b.reconcile()
	if len(b.issues) != 1 || b.cards["a"].lost != 0 {
		t.Fatal(b.issues)
	}
	m := FinanceRecord{Kind: "match", Ref: "2", Account: "a", Name: "补发"}
	if b.checkRecord(m, "2026-01-01") == nil {
		t.Fatal("cross-order match")
	}
	m.Account = "unrelated"
	if b.checkRecord(m, "2026-01-01") == nil {
		t.Fatal("unrelated stock offered for a reissue")
	}
	m.Account = "b"
	exclusiveOK(t, b.checkRecord(m, "2026-01-01"))
	b.records["match:2"] = FinanceRecord{ID: "match:2", Kind: "match", Account: "b", Ref: "2", Name: "补发"}
	b.issues = nil
	b.reconcile()
	if b.cards["b"].lost != at || len(b.issues) > 0 {
		t.Fatal(b.issues)
	}
}

func TestFinanceConcurrentPricing(t *testing.T) {
	f := newShop(t)
	card := f.readyCard("demo", "plus")
	write := func(items ...FinanceRecord) error { return f.st.SaveFinance(t.Context(), items, "platform") }
	cost := FinanceRecord{Kind: "cost", Account: card.ID, Amount: finAmount(1000)}
	if write(cost, FinanceRecord{Kind: "cost", Account: "unknown", Amount: finAmount(0)}) == nil {
		t.Fatal("invalid batch")
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- write(cost) }()
	}
	if (<-results == nil) == (<-results == nil) {
		t.Fatal("expected exactly one committed write")
	}
	cost.Version, cost.Amount = 1, nil
	exclusiveOK(t, write(cost))
	r, err := f.st.Finance(t.Context(), "2026-12-01", finDay(f.now.Unix()), "", "")
	exclusiveOK(t, err)
	if r.Unpriced != 1 || r.Inventory != 0 || r.Missing != 0 {
		t.Fatal(r.Unpriced, r.Inventory, r.Missing)
	}
}

func TestFinanceMissingReissueEvidence(t *testing.T) {
	for _, scenario := range []string{"missing audit", "missing automatic record", "conflict", "no assignment", "orphan automatic"} {
		t.Run(scenario, func(t *testing.T) {
			b := finFixture()
			at := finTime("01-02").Unix()
			b.addCard("a", 1200, at)
			b.addCard("b", 1500, at)
			if scenario != "no assignment" {
				b.event("exclusive.assign", "shop:o", "a", at)
			}
			if scenario != "missing audit" && scenario != "orphan automatic" {
				b.event("shop.reissue", autoReissueActor, "o", at+1)
			}
			if scenario != "missing automatic record" && scenario != "missing audit" {
				id := "a"
				if scenario == "conflict" {
					id = "b"
				}
				b.auto[finMoment{"o", at + 1}] = []string{id}
			}
			b.event("exclusive.assign", "shop:o", "b", at+2)
			b.reconcile()
			if len(b.issues) != 1 || b.cards["a"].lost != 0 || b.cards["b"].lost != 0 {
				t.Fatal(b.issues)
			}
			r := FinanceRecord{Kind: "match", Account: "a", Ref: b.issues[0].Ref, Name: "补发"}
			exclusiveOK(t, b.checkRecord(r, "2026-01-02"))
		})
	}
}

func TestFinanceStoreGiftAndTeam(t *testing.T) {
	report := func(f *shopFixture) FinanceTotals {
		t.Helper()
		r, err := f.st.Finance(t.Context(), "2026-12-01", finDay(f.now.Unix()), "", "")
		exclusiveOK(t, err)
		return r.Total
	}
	t.Run("gift", func(t *testing.T) {
		f := newShop(t)
		f.openGifts(FeatureOn)
		buyer := f.quickUser("buyer")
		recipient := f.quickUser("recipient")
		f.fund(buyer, 12000, 500)
		g := f.buyGift(buyer, f.plus(10000))
		if v := report(f); v.Income != 9500 || v.Bonus != 500 || v.Sold != 1 {
			t.Fatal(v)
		}
		f.readyCard("gift", "plus")
		o := f.redeem(recipient, g.Code)
		f.dispatch()
		if v := report(f); v.Income != 9500 || v.Bonus != 500 || v.Sold != 1 {
			t.Fatal(v)
		}
		f.now = f.now.Add(14 * day)
		_, err := f.st.RefundOrder(o.ID, "", "platform")
		exclusiveOK(t, err)
		if v := report(f); v.Income != 4750 || v.Bonus != 250 || v.Sold != 1 {
			t.Fatal(v)
		}
	})
	t.Run("team", func(t *testing.T) {
		f := newShop(t)
		p := f.teams()
		u := f.rich("first", "second", "third")
		v := f.team(u[0], p, "")
		f.team(u[1], p, v.Code)
		if got := report(f); got.Income != 0 || got.Bonus != 0 || got.Sold != 0 {
			t.Fatal(got)
		}
		f.team(u[2], p, v.Code)
		if got := report(f); got.Income != 24000 || got.Bonus != 3000 || got.Sold != 3 {
			t.Fatal(got)
		}
	})
}

func TestFinanceFeesOnlyOnPaidTopups(t *testing.T) {
	f := newShop(t)
	u := f.user("sample", "")
	f.fund(u, 9000, 500)
	v, err := f.topup(u, 5000, "demo")
	exclusiveOK(t, err)
	today := finDay(f.now.Unix())
	fees := func(want int64) {
		t.Helper()
		r, err := f.st.Finance(t.Context(), today, today, "", "")
		exclusiveOK(t, err)
		if r.Total.Income != 0 || r.Total.Fees != want || r.Total.Profit != -want {
			t.Fatal(r.Total)
		}
	}
	fees(0)
	pay := Payment{No: v.No, Provider: "zpay", ProviderNo: "sample", Amount: 5000}
	for range 2 {
		_, err = f.st.CreditTopup(pay)
		exclusiveOK(t, err)
	}
	fees(0)
	exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{{Kind: "rate", Day: today, Amount: finAmount(51)}}, "platform"))
	fees(26)
	f.wallet(u, 14000, 500)
}

func TestFinanceChoicesFromThisOrder(t *testing.T) {
	b := finFixture()
	at := finTime("01-03").Unix()
	for _, id := range []string{"old", "deleted", "current", "elsewhere"} {
		b.addCard(id, 900, at)
	}
	b.orders["one"] = finSale{card: "current", last: "deleted"}
	b.event("exclusive.assign", "shop:one", "old", at)
	b.event("shop.reissue", "platform", "one", at)
	b.event("exclusive.assign", "shop:one", "deleted", at)
	b.cards["deleted"].deleted = at
	b.event("shop.reissue", autoReissueActor, "one", at)
	b.event("exclusive.assign", "shop:one", "current", at)
	b.event("exclusive.assign", "shop:two", "elsewhere", at)
	b.reconcile()
	want := FinanceChoice{ID: "deleted", Assigned: "2026-01-03", Deleted: true}
	if len(b.issues) != 1 || len(b.issues[0].Choices) != 1 || b.issues[0].Choices[0] != want {
		t.Fatal(b.issues)
	}
}

func TestFinanceUnpricedFirstDelivery(t *testing.T) {
	f := newShop(t)
	id := f.readyCard("again", "plus").ID
	financeAudit(t, f, "d1", "exclusive.assign", "platform", id, "")
	f.now = f.now.Add(40 * day)
	financeAudit(t, f, "d2", "exclusive.assign", "platform", id, "")
	save := func(r FinanceRecord) {
		t.Helper()
		exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{r}, "platform"))
	}
	save(FinanceRecord{Kind: "sale", Account: id, Amount: finAmount(8000)})
	r := financeRange(t, f, "2027-01-01", "2027-01-28")
	if r.Total.Income != 8000 || r.Previous.Total.Income != 0 {
		t.Fatal(r.Total, r.Previous.Total)
	}
	rows, _ := r.Accounts("", id, 0)
	if len(rows) != 1 || len(rows[0].Sales) != 2 || rows[0].Sales[0].Amount != nil || rows[0].Sales[1].Ref != "d2" {
		t.Fatal(rows)
	}
	save(FinanceRecord{Kind: "sale", Ref: "d1", Account: id, Amount: finAmount(4500)})
	r = financeRange(t, f, "2027-01-01", "2027-01-28")
	if r.Total.Income != 8000 || r.Previous.Total.Income != 4500 {
		t.Fatal(r.Total, r.Previous.Total)
	}
}

func TestFinanceMatchBeforeLaterDelivery(t *testing.T) {
	b := finFixture()
	at := finTime("01-01").Unix()
	b.addCard("old", 2500, at)
	b.orders["one"] = finSale{last: "old"}
	ref := b.event("shop.reissue", "platform", "one", at)
	b.records["match:"+ref] = FinanceRecord{ID: "match:" + ref, Kind: "match", Account: "old", Ref: ref, Name: "客户要求", Version: 1}
	b.event("exclusive.assign", "shop:two", "old", at+86400)
	b.cards["old"].deleted = at + 2*86400
	b.reconcile()
	r := b.report(finTime("01-01").AddDate(-1, 0, 0), finTime("01-01"), finTime("03-31"), "2025-12-31")
	if r.Total.Loss != 2500 || r.Total.Account != 0 || len(r.Losses) != 1 || r.Losses[0].Match == nil {
		t.Fatal(r.Total, r.Losses)
	}
}

func TestFinanceSplitSeries(t *testing.T) {
	f := newShop(t)
	old := FinanceRecord{Kind: "expense", ID: NewID("fin"), Category: "其他", Name: "示例", Day: "2026-08-15", Repeat: "month", Amount: finAmount(1000)}
	save := func(items ...FinanceRecord) error { return f.st.SaveFinance(t.Context(), items, "platform") }
	exclusiveOK(t, save(old))
	exclusiveOK(t, save(FinanceRecord{Kind: "skip", Ref: old.ID, Day: "2026-11-15"}))
	next := old
	next.Series, next.ID, next.Amount, next.Day = old.ID, NewID("fin"), finAmount(1500), "2026-10-10"
	old.Until, old.Version = "2026-10-15", 1
	bad := next
	bad.Amount = nil
	if save(old, bad) == nil {
		t.Fatal("accepted partial edit")
	}
	exclusiveOK(t, save(old, next))
	r := financeRange(t, f, "2026-08-01", "2026-12-19")
	if len(r.Entries) != 4 || r.Total.Other != 5000 || r.Days["2026-11-10"] != nil || r.Days["2026-09-15"].Other != 1000 || r.Days["2026-10-10"].Other != 1500 {
		t.Fatal(r.Total, r.Entries)
	}
}

func TestFinanceRecoveryAfterTransferAndPool(t *testing.T) {
	b := finFixture()
	at := finTime("01-01").Unix()
	b.addCard("pool", 3000, at)
	b.cards["pool"].pool = true
	b.addCard("x", 2500, at)
	b.event("exclusive.assign", "shop:o", "x", at)
	b.event("shop.reissue", "platform", "o", finTime("02-01").Unix())
	b.records["poolpay"] = FinanceRecord{Kind: "recovery", Account: "pool", Day: "2026-01-05", Amount: finAmount(1000)}
	b.records["pre"] = FinanceRecord{Kind: "recovery", Account: "x", Day: "2026-01-15", Amount: finAmount(400)}
	b.records["post"] = FinanceRecord{Kind: "recovery", Account: "x", Day: "2026-03-01", Amount: finAmount(1200)}
	b.reconcile()
	r := b.report(finTime("01-01").AddDate(-1, 0, 0), finTime("01-01"), finTime("03-31"), "2025-12-31")
	if r.Total.Cost != 2900 || r.Total.Pool != 2000 || r.Days["2026-01-15"].Account != -400 || r.Days["2026-03-01"].Loss != -1200 {
		t.Fatal(r.Total)
	}
}

func TestFinanceSplitShortMonth(t *testing.T) {
	f := newShop(t)
	for _, repeat := range []string{"month", "year"} {
		e := FinanceRecord{ID: NewID("fin"), Kind: "expense", Name: "示例", Category: "其他", Repeat: repeat, Day: "2026-01-31", Amount: finAmount(1000)}
		from, want := "2026-02-28", "2026-03-31"
		if repeat == "year" {
			e.Day, from, want = "2024-02-29", "2025-02-28", "2028-02-29"
		}
		exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{e}, "platform"))
		next := e
		e.Until, e.Version = from, 1
		next.Day, next.Series, next.ID, next.Amount = from, e.ID, NewID("fin"), finAmount(1200)
		exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{e, next}, "platform"))
		next.Version = 1
		exclusiveOK(t, f.st.SaveFinance(t.Context(), []FinanceRecord{next}, "platform"))
		b, err := f.st.readFinance(t.Context())
		exclusiveOK(t, err)
		d, err := finDate(want)
		exclusiveOK(t, err)
		if len(occurrences(b.records[next.ID], d, d)) != 1 {
			t.Fatal(repeat, want, b.records[next.ID])
		}
	}
}

func TestFinanceUndoZeroCostMatch(t *testing.T) {
	f := newShop(t)
	id := f.readyCard("again", "plus").ID
	save := func(items ...FinanceRecord) {
		t.Helper()
		exclusiveOK(t, f.st.SaveFinance(t.Context(), items, "platform"))
	}
	save(FinanceRecord{Kind: "cost", Account: id, Amount: finAmount(3000)}, FinanceRecord{Kind: "loss", Account: id, Day: "2026-12-19", Name: "过期"})
	financeAudit(t, f, "d", "exclusive.assign", "shop:demo", id, "")
	financeAudit(t, f, "r", "shop.reissue", autoReissueActor, "demo", "")
	m := FinanceRecord{Kind: "match", Account: id, Ref: "r", Name: "手动补发"}
	save(m)
	r := financeRange(t, f, "2026-12-01", "2026-12-19")
	if len(r.Losses) != 2 || r.Total.Loss != 3000 || len(r.Issues) != 0 {
		t.Fatal(r.Losses, r.Total, r.Issues)
	}
	for _, c := range r.Losses {
		if c.NoCharge && (c.Match == nil || c.Link == nil || c.Match.Ref != "r" || !c.Link.Confirmed) {
			t.Fatal(c)
		}
	}
	m.Version, m.Deleted = 1, true
	save(m)
	r = financeRange(t, f, "2026-12-01", "2026-12-19")
	if len(r.Losses) != 1 || r.Total.Loss != 3000 || len(r.Issues) != 1 {
		t.Fatal(r.Losses, r.Total, r.Issues)
	}
}

// A second delivery remains a valid candidate if its own reissue lacks
// corroboration. The earlier charge must not make the new gap unresolvable.
func TestFinanceSecondOrderMissingEvidence(t *testing.T) {
	b := finFixture()
	at := finTime("01-03").Unix()
	b.addCard("again", 900, at)
	b.event("exclusive.assign", "shop:first", "again", at)
	b.event("shop.reissue", "platform", "first", at+1)
	b.event("exclusive.assign", "shop:next", "again", at+2)
	b.event("shop.reissue", autoReissueActor, "next", at+3)
	b.reconcile()
	if len(b.issues) != 1 || len(b.issues[0].Choices) != 1 || b.issues[0].Choices[0].ID != "again" {
		t.Fatal(b.issues)
	}
}
