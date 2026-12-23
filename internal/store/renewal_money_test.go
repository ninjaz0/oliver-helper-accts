package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

const modelTerm = 28 * 86400

// Count seconds consumed only while running. Neither the clock nor the
// amounts below are inferred from the store's orders or refund quotes.
type modelOrder struct {
	id, parent, card, status         string
	start, end, paused, closed, used int64
	reissue                          bool
	cash, bonus, backCash, backBonus int64
	rate, due                        int64
}

type renewalModel struct {
	now, cash, bonus int64
	first, next      modelOrder
}

func (m *renewalModel) buy(o *modelOrder, id, parent string, price, rate int64) {
	bonus := min(m.bonus, price)
	*o = modelOrder{id: id, parent: parent, status: OrderQueued, cash: price - bonus, bonus: bonus, rate: rate}
	m.cash -= o.cash
	m.bonus -= o.bonus
}

func (m *renewalModel) advance(seconds int64) {
	until := m.now + seconds
	for _, o := range []*modelOrder{&m.first, &m.next} {
		if o.status != OrderActive {
			continue
		}
		o.used += max(0, min(until, o.end)-max(m.now, o.start))
		if o.used == modelTerm {
			o.status, o.closed = OrderEnded, o.end
		}
	}
	m.now = until
}

func (m *renewalModel) stop(o *modelOrder, replace bool) {
	if o.status == OrderActive {
		o.status, o.paused = OrderAftersale, m.now
	}
	if replace {
		o.reissue, o.card = true, ""
	}
}

func (m *renewalModel) resume(o *modelOrder, card string) {
	// No credit for downtime before billing starts.
	o.end += max(0, m.now-max(o.paused, o.start))
	o.status, o.paused, o.reissue, o.card = OrderActive, 0, false, card
}

func (m *renewalModel) refund(o *modelOrder) {
	// Charge only whole fen for the time used, separately for each balance.
	o.backCash = o.cash - o.cash*o.used/modelTerm
	o.backBonus = o.bonus - o.bonus*o.used/modelTerm
	m.cash += o.backCash
	m.bonus += o.backBonus
	if o.status == OrderQueued {
		o.status = OrderCancelled
	} else {
		o.status = OrderRefunded
	}
	o.closed, o.reissue = m.now, false
}

func (m *renewalModel) deliver(card string) {
	a, b := &m.first, &m.next
	if a.reissue && b.status == OrderQueued && modelTerm-a.used < 86400 {
		m.refund(a)
	}
	for _, o := range []*modelOrder{a, b} {
		if o.reissue {
			m.resume(o, card)
			return
		}
	}
	o, start := a, m.now
	if a.status != OrderQueued {
		o = b
		if a.status == OrderActive {
			start = a.end
			a.status, a.closed = OrderEnded, a.end
		}
	}
	o.status, o.card, o.start, o.end = OrderActive, card, start, start+modelTerm
	if o.cash*o.rate/10000 > 0 {
		o.due = m.now + 7*86400
	}
}

func (m *renewalModel) check(f *shopFixture, buyer, host string) {
	t := f.t
	t.Helper()
	var count int
	var paid int64
	for _, want := range []*modelOrder{&m.first, &m.next} {
		if want.id == "" {
			continue
		}
		count++
		o := f.is(want.id, want.status, want.card, want.start, want.end)
		if o.ParentID != want.parent || o.Days != 28 || o.paused != want.paused || o.closed != want.closed || o.Reissue != want.reissue ||
			o.Cash != want.cash || o.Bonus != want.bonus || o.RefundedCash != want.backCash || o.RefundedBonus != want.backBonus {
			t.Fatalf("order %+v, want %+v", o, *want)
		}
		var amount, due int64
		var status, owner string
		err := f.st.db.QueryRow(`SELECT tenant_id,amount,due_at,status FROM rebates WHERE order_id=?`, want.id).Scan(&owner, &amount, &due, &status)
		if want.due == 0 {
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("unexpected rebate on %s: %d %s, %v", want.id, amount, status, err)
			}
			continue
		}
		exclusiveOK(t, err)
		keep := (want.cash - want.backCash) * want.rate / 10000
		state := "pending"
		if keep == 0 {
			state = "void"
		} else if m.now >= want.due {
			state = "paid"
			paid += keep
		}
		if owner != host || amount != keep || status != state || due != want.due {
			t.Fatalf("rebate on %s: %s %d %s at %d, want %s %d %s at %d", o.ID, owner, amount, status, due, host, keep, state, want.due)
		}
	}
	var got int
	exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM shop_orders`).Scan(&got))
	if got != count {
		t.Fatalf("%d orders, want %d", got, count)
	}
	f.wallet(buyer, m.cash, m.bonus)
	f.wallet(host, 0, paid)
	w, err := f.st.Wallet(host)
	exclusiveOK(t, err)
	if w.Owed != 0 {
		t.Fatal("unspent rebates left a debt", w.Owed)
	}
}

func TestRenewalMoneyModel(t *testing.T) {
	for i := range 16 {
		seed := int64(73100 + i)
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			var trace []string
			defer func() {
				if t.Failed() {
					t.Logf("seed %d: %s", seed, strings.Join(trace, " -> "))
				}
			}()
			logStep := func(format string, args ...any) { trace = append(trace, fmt.Sprintf(format, args...)) }
			f := newShop(t)
			host := f.user("host", "")
			invite, err := f.st.CreateInvite(InviteInput{TenantID: host}, "platform")
			exclusiveOK(t, err)
			buyer := f.user("guest", invite)
			m := renewalModel{now: f.unix(0)}
			a, b := &m.first, &m.next
			check := func() { t.Helper(); m.check(f, buyer, host) }

			buy := func(o *modelOrder, effect, parent string) {
				price := 1000 + rng.Int63n(19000)
				rate := 100 + rng.Int63n(4901)
				bonus := 1 + rng.Int63n(price-1)
				if (i == 0 || i == 7) && o == b {
					bonus = price
				}
				logStep("fund %d/%d", price, bonus)
				f.fund(buyer, price, bonus)
				m.cash += price
				m.bonus += bonus
				check()
				logStep("%s %d at %d bp", effect, price, rate)
				p := f.product(Product{Effect: effect, Plan: "plus", Price: price, RebateBP: rate, AllowQueue: true})
				order := f.buy(buyer, p, parent)
				m.buy(o, order.ID, parent, price, rate)
				check()
			}
			advance := func(seconds int64) {
				logStep("+%ds", seconds)
				if seconds < 0 {
					t.Fatal("clock moved backwards")
				}
				f.now = f.now.Add(time.Duration(seconds) * time.Second)
				exclusiveOK(t, f.st.ShopPass())
				m.advance(seconds)
				check()
			}
			deliver := func() {
				logStep("deliver")
				card := f.readyCard(fmt.Sprint("card", len(trace)), "plus").ID
				f.dispatch()
				m.deliver(card)
				check()
			}
			empty := func() {
				logStep("dispatch without stock")
				f.dispatch()
				check()
			}
			lose := func(o *modelOrder) {
				logStep("stop %s", o.id)
				f.lose(o.card, true)
				m.stop(o, false)
				check()
			}
			replace := func(o *modelOrder) {
				logStep("reissue %s", o.id)
				exclusiveOK(t, f.st.ReissueOrder(o.id, o.card, "", "platform"))
				m.stop(o, true)
				check()
			}
			refund := func(o *modelOrder) {
				logStep("refund %s", o.id)
				_, err := f.st.RefundOrder(o.id, "", "platform")
				exclusiveOK(t, err)
				m.refund(o)
				if o == a && b.status == OrderQueued {
					m.refund(b)
				}
				check()
			}

			// Mix outages, voluntary replacements and uninterrupted service.
			use := func(o *modelOrder) {
				for n := rng.Intn(5); n > 0; n-- {
					advance(rng.Int63n(2 * 86400))
					switch rng.Intn(4) {
					case 0:
						continue
					case 1:
						lose(o)
						advance(rng.Int63n(10 * 86400))
						logStep("restore")
						f.relogin(o.card)
						m.resume(o, o.card)
						check()
					case 2, 3:
						if rng.Intn(2) == 0 {
							lose(o)
							advance(rng.Int63n(86400))
						}
						replace(o)
						empty()
						advance(rng.Int63n(10 * 86400))
						deliver()
					}
				}
			}

			buy(a, EffectExclusive, "")
			advance(rng.Int63n(86400))
			deliver()
			use(a)
			buy(b, EffectRenew, a.id)
			use(a)

			// Visit both sides of the one-day and ten-minute boundaries.
			switch i % 8 {
			case 0:
				logStep("cancel renewal")
				exclusiveOK(t, f.st.CancelOrder(b.id, buyer, "tenant:"+buyer, ""))
				m.refund(b)
				check()
				refund(a)
			case 1:
				lose(a)
				advance(rng.Int63n(modelTerm))
				refund(a)
			case 2, 3:
				left := int64(86400)
				if i%8 == 3 {
					left = 1 + rng.Int63n(86399)
				}
				advance(a.end - m.now - left)
				lose(a)
				replace(a)
				advance(rng.Int63n(3 * 86400))
				deliver()
				if a.status == OrderActive {
					advance(a.end - m.now - 600)
					deliver()
				}
			case 4, 5:
				advance(a.end - m.now - 601)
				logStep("dispatch one second early")
				card := f.readyCard("early", "plus").ID
				f.dispatch()
				check()
				advance(1)
				logStep("handover")
				f.dispatch()
				m.deliver(card)
				check()
				lose(b)
				advance(rng.Int63n(1200))
				if i%8 == 4 {
					refund(b)
				} else {
					replace(b)
					deliver()
				}
			case 6, 7:
				advance(a.end - m.now + rng.Int63n(5*86400))
				empty()
				advance(rng.Int63n(86400))
				deliver()
			}
			if b.status == OrderActive {
				use(b)
				advance(rng.Int63n(b.end - m.now))
				if rng.Intn(2) == 0 {
					lose(b)
					advance(rng.Int63n(modelTerm))
				}
				refund(b)
			}
			advance(35 * 86400)
			empty()
			f.checkRenewalOrders()
		})
	}
}
