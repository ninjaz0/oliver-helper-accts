package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestDeviceReportWaitsForTheAdministrator(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	f.autoReissue(true, 5)
	u := f.user("alice", "")
	d := f.laptop(u)
	card := f.unseen("one", "plus")
	f.fund(u, 1000, 0)
	o := f.buy(u, f.plus(1000), "")
	f.signIn(u, d, card, "a")
	f.now = f.now.Add(day)
	own, err := f.st.OwnLogins(card)
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.LoginChecked(own[0], true, 0))
	exclusiveOK(t, f.st.LoseDeviceLogin(u, d, card, 1))
	next := f.unseen("two", "plus")
	out, err := f.refuse(u, d, card, "blocked")
	exclusiveOK(t, err)
	if got := f.order(o.ID); out.Outcome != FaultManual || out.CardID != "" || got.Status != OrderAftersale || got.paused != f.unix(0) || got.AutoReissues != 0 {
		t.Fatalf("report: %+v, order: %+v", out, got)
	}
	f.unsold(next)
	if note := loadExclusiveTest(t, f.st, card).LoginNote; note != NoteBlocked+noteReported {
		t.Fatal(note)
	}
	// The administrator sends another one, as before.
	exclusiveOK(t, f.st.ReissueOrder(o.ID, card, "", "platform"))
	f.dispatch()
	if got := f.order(o.ID); got.Status != OrderActive || got.CardID != next {
		t.Fatalf("%+v", got)
	}
	f.wallet(u, 0, 0)
	f.checkRenewalOrders()
}

func TestAutoReissueDoesNotAdoptEarlierFaultInSameSecond(t *testing.T) {
	f, u, _, o, _ := renewed(t)
	f.lose(o.CardID, true)
	f.autoReissue(true, 5)
	out := f.lose(o.CardID, true)
	if got := f.order(o.ID); out.Outcome != FaultManual || got.Reissue || got.AutoReissues != 0 {
		t.Fatalf("repeated fault: %+v, order: %+v", out, got)
	}
	f.wallet(u, 3400, 0)
	f.checkRenewalOrders()
}

// Release all callers together and check their results on the test goroutine.
func raceShop(calls ...func() error) []error {
	start := make(chan struct{})
	var ready, done sync.WaitGroup
	ready.Add(len(calls))
	errs := make([]error, len(calls))
	for i, call := range calls {
		done.Go(func() {
			ready.Done()
			<-start
			errs[i] = call()
		})
	}
	ready.Wait()
	close(start)
	done.Wait()
	return errs
}

func repeatShopRace(t *testing.T, run func(*testing.T)) {
	t.Helper()
	for i := range 5 {
		t.Run(fmt.Sprint(i), run)
	}
}

func (f *shopFixture) checkRenewalOrders() {
	f.t.Helper()
	for what, query := range map[string]string{
		"shared card":       `SELECT card_id FROM shop_orders WHERE card_id<>'' GROUP BY card_id HAVING count(*)>1`,
		"duplicate renewal": `SELECT parent_id FROM shop_orders WHERE parent_id<>'' AND status='queued' GROUP BY parent_id HAVING count(*)>1`,
		"wrong charge": `SELECT o.id FROM shop_orders o LEFT JOIN wallet_entries e ON e.kind='order' AND e.ref=o.id
			GROUP BY o.id HAVING count(e.id)<>1 OR sum(e.cash)<>-o.cash OR sum(e.bonus)<>-o.bonus`,
		"wrong refund": `SELECT o.id FROM shop_orders o LEFT JOIN wallet_entries e ON e.kind='order_refund' AND e.ref=o.id
			GROUP BY o.id HAVING count(e.id)>1 OR COALESCE(sum(e.cash),0)<>o.refunded_cash OR COALESCE(sum(e.bonus),0)<>o.refunded_bonus`,
		"delivery after cancellation": `SELECT id FROM shop_orders o WHERE status='cancelled' AND (card_id<>'' OR started_at<>0 OR
            EXISTS(SELECT 1 FROM shop_order_events WHERE order_id=o.id AND status='active'))`,
		"refund on a live order": `SELECT id FROM shop_orders WHERE status NOT IN ('cancelled','refunded') AND (refunded_cash<>0 OR refunded_bonus<>0)`,
		"delivery after refund": `SELECT r.order_id FROM shop_order_events r JOIN shop_order_events d ON d.order_id=r.order_id
            WHERE r.status='refunded' AND d.status='active' AND d.id>r.id`,
	} {
		ids, err := f.st.queryIDs(query)
		exclusiveOK(f.t, err)
		if len(ids) > 0 {
			f.t.Fatal(what, ids)
		}
	}
}

// Use the same lock and transaction as a fault report, even if the order
// has ended by the time the report gets the lock.
func (f *shopFixture) reportLoss(o Order) (out FaultOutcome, err error) {
	err = f.st.withOrder(o.ID, func(tx *sql.Tx, _ Order, now int64) error {
		if _, err := tx.Exec(`UPDATE exclusive_accounts SET fault='blocked',fault_at=? WHERE id=?`, now, o.CardID); err != nil {
			return err
		}
		out, err = f.st.loseOrderTx(tx, o.CardID, "blocked", true, true, now)
		return err
	})
	return out, err
}

func TestRenewalRaceLastCard(t *testing.T) {
	repeatShopRace(t, func(t *testing.T) {
		f, u, _, o, r := renewed(t)
		other := f.user("other", "")
		f.fund(other, 1200, 100)
		p := f.plus(1000)
		f.now = time.Unix(o.ends, 0)
		last := f.readyCard("last", "plus").ID
		var fresh Order
		errs := raceShop(f.st.DispatchShop, func() error {
			var err error
			fresh, err = f.st.PlaceOrder(other, OrderRequest{ProductID: p.ID, Price: p.Price, Idem: "new"})
			return err
		})
		exclusiveOK(t, errors.Join(errs...))
		f.is(o.ID, OrderEnded, o.CardID, o.started, o.ends)
		f.is(r.ID, OrderActive, last, o.ends, o.ends+28*86400)
		f.is(fresh.ID, OrderQueued, "", 0, 0)
		f.wallet(other, 300, 0)
		f.wallet(u, 3400, 0)
		f.checkRenewalOrders()
	})
}

func TestRenewalRaceHandover(t *testing.T) {
	for _, action := range []string{"refund", "delete", "loss", "cancel"} {
		t.Run(action, func(t *testing.T) {
			repeatShopRace(t, func(t *testing.T) {
				f, u, _, o, r := renewed(t)
				f.now = time.Unix(o.ends-600, 0)
				two := f.readyCard("two", "plus").ID
				f.renewTokens()
				var change func() error
				switch action {
				case "refund":
					change = func() error { _, err := f.st.RefundOrder(o.ID, "", "platform"); return err }
				case "delete":
					p, err := f.st.PreviewAccountDeletion(o.CardID)
					exclusiveOK(t, err)
					change = func() error {
						_, err := f.st.ConfirmAccountDeletion(o.CardID, "platform", DeletionInput{ImpactVersion: p.ImpactVersion, OrderAction: "refund"})
						return err
					}
				case "loss":
					change = func() error { _, err := f.reportLoss(o); return err }
				case "cancel":
					change = func() error { return f.st.CancelOrder(r.ID, u, "tenant:"+u, "") }
				}
				errs := raceShop(change, f.st.DispatchShop)
				exclusiveOK(t, errs[1])
				if f.order(r.ID).Status == OrderActive {
					switch action {
					case "refund":
						wantCode(t, errs[0], "not_refundable")
					case "delete":
						if !errors.Is(errs[0], ErrDeletionChanged) {
							t.Fatal("stale preview", errs[0])
						}
					case "loss":
						exclusiveOK(t, errs[0])
					case "cancel":
						wantCode(t, errs[0], "not_cancellable")
					}
					f.is(o.ID, OrderEnded, o.CardID, o.started, o.ends)
					f.is(r.ID, OrderActive, two, o.ends, o.ends+28*86400)
					f.wallet(u, 3400, 0)
				} else {
					exclusiveOK(t, errs[0])
					if loadOwner(t, f.st.db, two) != "" {
						t.Fatal("delivered without handover")
					}
					switch action {
					case "refund", "delete":
						parent := f.order(o.ID)
						if parent.Status != OrderRefunded || parent.RefundedCash != 1 || parent.RefundedBonus != 1 {
							t.Fatalf("refund: %+v", parent)
						}
						f.is(r.ID, OrderCancelled, "", 0, 0)
						f.wallet(u, 4301, 1)
					case "loss":
						if got := f.is(o.ID, OrderAftersale, o.CardID, o.started, o.ends); got.paused != f.unix(0) || got.Reissue {
							t.Fatalf("pause: %+v", got)
						}
						f.is(r.ID, OrderQueued, "", 0, 0)
						f.wallet(u, 3400, 0)
					case "cancel":
						f.is(o.ID, OrderActive, o.CardID, o.started, o.ends)
						f.is(r.ID, OrderCancelled, "", 0, 0)
						f.wallet(u, 4300, 0)
					}
				}
				f.checkRenewalOrders()
			})
		})
	}
}

func TestRenewalRaceRequests(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("same=%t", same), func(t *testing.T) {
			repeatShopRace(t, func(t *testing.T) {
				f := newShop(t)
				u := f.user("alice", "")
				f.fund(u, 21000, 0)
				f.readyCard("one", "plus")
				o := f.buy(u, f.plus(1000), "")
				p := f.renewal(900)
				var calls []func() error
				var results [20]Order
				for i := range results {
					key := "renew"
					if !same {
						key += fmt.Sprint(i)
					}
					calls = append(calls, func() error {
						var err error
						results[i], err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, ParentID: o.ID, Price: p.Price, Idem: key})
						return err
					})
				}
				errs := raceShop(calls...)
				r := f.orders(u, 2)[0]
				if r.ParentID != o.ID || r.Status != OrderQueued {
					t.Fatalf("renewal: %+v", r)
				}
				successes := 0
				for i, err := range errs {
					if err != nil && !same {
						wantCode(t, err, "renewal_exists")
						continue
					}
					exclusiveOK(t, err)
					if results[i].ID != r.ID {
						t.Fatal(i, results[i].ID, r.ID)
					}
					successes++
				}
				if same && successes != 20 || !same && successes != 1 {
					t.Fatal("accepted", successes)
				}
				f.wallet(u, 19100, 0)
				f.checkRenewalOrders()
			})
		})
	}
}

func TestRenewalRacePayments(t *testing.T) {
	for _, kind := range []string{"wallet", "duplicates", "refund", "refund waiting"} {
		t.Run(kind, func(t *testing.T) {
			repeatShopRace(t, func(t *testing.T) {
				f := newShop(t)
				u, p, o, top := f.payRenewal()
				payment := Payment{No: top.No, Provider: top.Provider, ProviderNo: "Z" + top.No, Amount: top.Amount}
				var accepted [20]bool
				notify := func(i int) func() error {
					return func() error {
						var err error
						accepted[i], err = f.st.CreditTopup(payment)
						return err
					}
				}
				wantCredits := 1
				var walletOrder Order
				var walletErr, refundErr error
				switch kind {
				case "wallet":
					f.fund(u, 900, 0)
					errs := raceShop(notify(0), func() error {
						var err error
						walletOrder, err = f.st.PlaceOrder(u, OrderRequest{ProductID: p.ID, Price: p.Price, ParentID: o.ID, Idem: "wallet"})
						return err
					})
					exclusiveOK(t, errs[0])
					walletErr = errs[1]
				case "duplicates":
					var calls []func() error
					for i := range accepted {
						calls = append(calls, notify(i))
					}
					exclusiveOK(t, errors.Join(raceShop(calls...)...))
				case "refund", "refund waiting":
					// Also race a retry after a payment was credited alone.
					if kind == "refund waiting" {
						ok, err := f.st.creditTopup(payment, false)
						exclusiveOK(t, err)
						if !ok || f.purchase(top).Status != PurchaseWaiting {
							t.Fatal("missing pending purchase")
						}
						wantCredits = 0
					}
					errs := raceShop(notify(0), f.st.SettlePurchases, func() error {
						_, err := f.st.BeginTopupRefund(top.No, "test", "platform")
						return err
					})
					exclusiveOK(t, errors.Join(errs[:2]...))
					refundErr = errs[2]
				}
				credits := 0
				for _, ok := range accepted {
					if ok {
						credits++
					}
				}
				if credits != wantCredits {
					t.Fatalf("%d credits, want %d", credits, wantCredits)
				}
				got, err := f.st.Topup(top.No, u)
				exclusiveOK(t, err)
				buy := got.Purchase
				if got.Status == TopupRefunding {
					exclusiveOK(t, refundErr)
					if kind != "refund waiting" || buy.Status != PurchaseFailed || buy.OrderID != "" || buy.Reason == "" {
						t.Fatalf("refunded purchase: %+v", buy)
					}
					f.wallet(u, 0, 0)
					exclusiveOK(t, f.st.FinishTopupRefund(top.No, false, "refused", "platform"))
					exclusiveOK(t, f.st.SettlePurchases())
					f.orders(u, 1)
					f.wallet(u, 900, 0)
				} else {
					if got.Status != TopupPaid {
						t.Fatal(got.Status)
					}
					r := f.orders(u, 2)[0]
					if r.ParentID != o.ID || r.Status != OrderQueued || r.Cash != 900 {
						t.Fatalf("renewal: %+v", r)
					}
					if kind == "wallet" && walletErr == nil {
						if walletOrder.ID != r.ID || buy.Status != PurchaseFailed || buy.OrderID != "" || buy.Reason == "" {
							t.Fatalf("wallet won: %+v", buy)
						}
					} else {
						if buy.Status != PurchasePlaced || buy.OrderID != r.ID {
							t.Fatalf("channel won: %+v", buy)
						}
						if kind == "wallet" {
							wantCode(t, walletErr, "renewal_exists")
						}
					}
					switch kind {
					case "refund":
						// Before credit there is nothing to refund. After it the money is spent.
						if DenialCode(refundErr) != "not_refundable" {
							wantCode(t, refundErr, "already_spent")
						}
					case "refund waiting":
						wantCode(t, refundErr, "already_spent")
					}
					if kind == "wallet" {
						f.wallet(u, 900, 0)
					} else {
						f.wallet(u, 0, 0)
					}
				}
				f.checkRenewalOrders()
			})
		})
	}
}

func TestRenewalRaceManualReissue(t *testing.T) {
	repeatShopRace(t, func(t *testing.T) {
		f, u, _, o, r := renewed(t)
		two := f.readyCard("two", "plus").ID
		three := f.readyCard("three", "plus").ID
		replace := func() error { return f.st.ReissueOrder(o.ID, o.CardID, "", "platform") }
		exclusiveOK(t, errors.Join(raceShop(replace, replace, f.st.DispatchShop)...))
		// The dispatcher may have run before both requests.
		f.dispatch()
		f.is(o.ID, OrderActive, two, o.started, o.ends)
		f.is(r.ID, OrderQueued, "", 0, 0)
		if loadOwner(t, f.st.db, three) != "" {
			t.Fatal("used both replacements")
		}
		f.wallet(u, 3400, 0)
		f.checkRenewalOrders()
	})
}

func TestRenewalRaceAutoReissueLimit(t *testing.T) {
	repeatShopRace(t, func(t *testing.T) {
		f := newShop(t)
		f.autoReissue(true, 5)
		u := f.user("alice", "")
		f.fund(u, 6000, 0)
		p := f.plus(1000)
		var orders [6]Order
		for i := range orders {
			f.readyCard(fmt.Sprint("old", i), "plus")
			orders[i] = f.buy(u, p, "")
		}
		f.now = f.now.Add(day + 17*time.Second)
		paused := f.unix(0)
		for _, o := range orders[:4] {
			if out := f.lose(o.CardID, true); out.Outcome != FaultWaiting {
				t.Fatal(out)
			}
		}
		var outcomes [2]FaultOutcome
		lose := func(i int) func() error {
			return func() error {
				var err error
				outcomes[i], err = f.reportLoss(orders[4+i])
				return err
			}
		}
		exclusiveOK(t, errors.Join(raceShop(lose(0), lose(1))...))
		winner, loser := 4, 5
		if outcomes[1].Outcome == FaultWaiting {
			winner, loser = 5, 4
		}
		if outcomes[winner-4].Outcome != FaultWaiting || outcomes[loser-4].Outcome != FaultManual {
			t.Fatal(outcomes)
		}

		check := func(recent int64, delivered bool) {
			t.Helper()
			var alerts, total int
			exclusiveOK(t, f.st.db.QueryRow(`SELECT COALESCE(sum(n),0) FROM security_alerts WHERE kind='auto_reissue_limit'`).Scan(&alerts))
			exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM shop_auto_reissues`).Scan(&total))
			v, err := f.st.ShopOverview(0)
			exclusiveOK(t, err)
			if alerts != 1 || total != 5 || v.AutoReissued != recent {
				t.Fatalf("alerts %d, total %d, recent %d, want 1/5/%d", alerts, total, v.AutoReissued, recent)
			}
			for i, old := range orders {
				o := f.order(old.ID)
				if i == loser {
					if o.Status != OrderAftersale || o.paused != paused || o.CardID != old.CardID || o.Reissue || o.AutoReissues != 0 {
						t.Fatalf("manual: %+v", o)
					}
					continue
				}
				if o.AutoReissues != 1 {
					t.Fatalf("count: %+v", o)
				}
				if delivered {
					if o.CardID == "" || o.CardID == old.CardID || o.Reissue {
						t.Fatalf("replacement: %+v", o)
					}
					f.is(o.ID, OrderActive, o.CardID, old.started, f.unix(0)+old.ends-paused)
				} else if o.Status != OrderAftersale || !o.Reissue || o.CardID != "" || o.paused != paused {
					t.Fatalf("queue: %+v", o)
				}
			}
			f.wallet(u, 0, 0)
			f.checkRenewalOrders()
		}
		check(5, false)
		var path string
		exclusiveOK(t, f.st.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path))
		v := f.st.vault
		exclusiveOK(t, f.st.Close())
		reopened, err := Open(path, v)
		exclusiveOK(t, err)
		t.Cleanup(func() { exclusiveOK(t, reopened.Close()) })
		f.st = reopened
		f.st.SetClock(func() time.Time { return f.now })
		check(5, false)
		f.lose(orders[winner].CardID, true)
		f.lose(orders[loser].CardID, true)
		f.now = f.now.Add(day - time.Second)
		check(5, false)
		f.now = f.now.Add(time.Second)
		check(0, false)
		f.now = f.now.Add(time.Hour)
		for i := range 6 {
			f.readyCard(fmt.Sprint("new", i), "plus")
		}
		f.dispatch()
		check(0, true)
		overview, err := f.st.ShopOverview(0)
		exclusiveOK(t, err)
		if overview.Stock["plus"] != 1 {
			t.Fatal("remaining stock", overview.Stock)
		}
	})
}
