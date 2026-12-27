package store

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	PurchaseWaiting = "waiting"
	PurchasePlaced  = "placed"
	PurchaseFailed  = "failed"

	// A payment confirmed later than this after the time limit only tops up.
	// Its buyer has likely given up or bought in another way.
	purchaseGrace = 10 * 60
)

// TopupPurchase is the product a payment is meant to buy.
type TopupPurchase struct {
	ProductID string `json:"productId"`
	ParentID  string `json:"parentId,omitempty"`
	Name      string `json:"name"`
	Price     int64  `json:"price"`
	Status    string `json:"status"`
	OrderID   string `json:"orderId,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Effect    string `json:"effect,omitempty"`
	Plan      string `json:"plan,omitempty"`
	Days      int64  `json:"days,omitempty"`
	// Coupon is the one it is paid with.
	Coupon string `json:"coupon,omitempty"`
	// Team is the code of the one it is a place in, or TeamNew as long as there is none.
	Team string `json:"team,omitempty"`

	terms purchaseTerms // only set to create a payment
}

// purchaseTerms are the parts of a product that make up an order, besides its
// price.
type purchaseTerms struct {
	name, effect, plan string
	days, rebateBP     int64
	groupID, groupName string
	quote              *Quote // nil if an older server has opened the payment
	team               *teamTerms
}

// TeamNew is a payment that starts a team.
const TeamNew = "new"

// errPurchaseFault says that a payment is fine, but not what it was meant to buy.
var errPurchaseFault = errors.New("付款后下单失败")

func (p *TopupPurchase) same(q *TopupPurchase) bool {
	if p == nil || q == nil {
		return p == q
	}
	return p.ProductID == q.ProductID && p.ParentID == q.ParentID && p.Price == q.Price && p.Coupon == q.Coupon && p.Team == q.Team
}

// tryPurchaseTx places the order as if the money were there and undoes it, so
// nobody pays for something that would be refused afterwards. amount is what the
// user agreed to pay, the part of the price that the wallet does not cover.
func (s *Store) tryPurchaseTx(tx *sql.Tx, tenant string, amount int64, in OrderRequest) (v purchaseTerms, err error) {
	set, err := shopSettings(tx)
	if err != nil {
		return v, err
	}
	w, err := walletTx(tx, tenant)
	if err != nil {
		return v, err
	}
	short := in.Price - w.Cash - w.Bonus
	if short <= 0 {
		return v, conflict("balance_enough", "余额已足够，请直接用余额付款")
	}
	if amount != max(short, set.TopupMin) {
		return v, conflict("amount_changed", "余额已变化，请重新确认付款金额")
	}
	if _, err = tx.Exec(`SAVEPOINT trial`); err != nil {
		return v, err
	}
	// A number that no other order has, or an earlier one would pass for this.
	in.Idem = "try:" + NewSecret()
	if _, err = moveWalletTx(tx, walletMove{tenant: tenant, kind: "topup", ref: in.Idem, actor: "system", cash: amount}, s.Now().Unix()); err != nil {
		return v, err
	}
	if in.Team != nil {
		seat, err := s.takeSeatTx(tx, tenant, in)
		if err != nil {
			return v, err
		}
		if v, err = termsOfSeatTx(tx, seat, in.Team.Code != ""); err != nil {
			return v, err
		}
		_, err = tx.Exec(`ROLLBACK TO trial; RELEASE trial`)
		s.takeGrantActivity(tx)
		return v, err
	}
	o, _, err := s.placeOrderTx(tx, tenant, in)
	if err != nil {
		return v, err
	}
	v = purchaseTerms{name: o.Name, effect: o.Effect, plan: o.Plan, days: o.Days, rebateBP: o.rebateBP, groupName: o.GroupName}
	if err = tx.QueryRow(`SELECT group_id FROM shop_orders WHERE id=?`, o.ID).Scan(&v.groupID); err != nil {
		return v, err
	}
	if v.quote, err = quoteOf(tx, o.ID); err != nil {
		return v, err
	}
	_, err = tx.Exec(`ROLLBACK TO trial; RELEASE trial`)
	s.takeGrantActivity(tx) // of the trial
	return v, err
}

// purchaseRound is how many payments SettlePurchases tries at most, and teamRound how
// many of them for one team.
const (
	purchaseRound = 50
	teamRound     = 10
)

// SettlePurchases places the orders whose payment has arrived. Everything is
// in the database, so a restart in between loses nothing.
//
// Payments for the same team have an order among themselves. All others stand for
// themselves. Each of these lines has a turn before any has a second one, and one that
// has failed goes to the back in the next round, so nobody waits for the faults of others.
func (s *Store) SettlePurchases() error {
	lines, err := s.purchaseLines()
	if err != nil {
		return err
	}
	var failed error
	for turn, tried := 0, 0; turn < teamRound && len(lines) > 0; turn++ {
		var more []purchaseLine
		for _, l := range lines {
			if tried++; tried > purchaseRound {
				return failed
			}
			waits, err := s.settlePurchase(l.key, l.nos[turn])
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", l.nos[turn], err))
			}
			if !waits && turn+1 < len(l.nos) {
				more = append(more, l)
			}
		}
		lines = more
	}
	return failed
}

// purchaseWait is since when a payment could have had its order, and whether that was tried.
type purchaseWait struct {
	since  int64
	failed bool
}

type purchaseLine struct {
	key string
	nos []string
}

// purchaseLines are the payments that wait for their order, in the order in which the
// money came. The entries in the ledger have it, also within a second.
func (s *Store) purchaseLines() (lines []purchaseLine, err error) {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	set, err := s.ShopSettings()
	if err != nil {
		return nil, err
	}
	at, waits, now := map[string]int{}, map[string]purchaseWait{}, s.Now().Unix()
	err = eachRow(s.db, `SELECT p.topup_no,CASE WHEN m.team_id<>'' THEN m.team_id WHEN o.total>0 THEN 'new:'||p.product_id ELSE p.topup_no END
 FROM topup_purchases p CROSS JOIN topups u ON u.no=p.topup_no CROSS JOIN wallet_entries e ON e.tenant_id=u.tenant_id AND e.kind='topup' AND e.ref=u.no
 LEFT JOIN team_payments m ON m.topup_no=p.topup_no LEFT JOIN team_offers o ON m.team_id='' AND o.product_id=p.product_id
 WHERE p.status='waiting' AND u.status='paid' ORDER BY e.id`, func(rows *sql.Rows) error {
		var no, key string
		if err := rows.Scan(&no, &key); err != nil {
			return err
		}
		i, ok := at[key]
		if !ok {
			i, at[key] = len(lines), len(lines)
			lines = append(lines, purchaseLine{key: key})
		}
		lines[i].nos = append(lines[i].nos, no)
		if !set.Paused { // maintenance does not count
			waits[no] = purchaseWait{since: now}
			if before, ok := s.purchaseWaits[no]; ok {
				waits[no] = before
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.purchaseWaits = waits
	maps.DeleteFunc(s.purchaseFaults, func(key string, _ int64) bool { _, ok := at[key]; return !ok })
	slices.SortStableFunc(lines, func(a, b purchaseLine) int { return cmp.Compare(s.purchaseFaults[a.key], s.purchaseFaults[b.key]) })
	return lines, nil
}

// settlePurchase tries one payment. waits is true if it still has no order and may have
// one later.
func (s *Store) settlePurchase(line, no string) (waits bool, err error) {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	if err = s.placePurchase(no); err != nil {
		s.purchaseTurn++
		if s.purchaseFaults == nil {
			s.purchaseFaults = map[string]int64{}
		}
		s.purchaseFaults[line] = s.purchaseTurn
		if w, ok := s.purchaseWaits[no]; ok && w.failed && s.Now().Unix()-w.since >= purchaseGrace {
			err = errors.Join(err, s.giveUpTeamPayment(no))
		} else if ok {
			w.failed = true // once is not enough: it may have been behind others until now
			s.purchaseWaits[no] = w
		}
	}
	if e := s.db.QueryRow(`SELECT status='waiting' FROM topup_purchases WHERE topup_no=?`, no).Scan(&waits); e != nil {
		return true, errors.Join(err, e)
	}
	return waits, err
}

func (s *Store) placePurchase(no string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	t, err := topupTx(tx, no)
	if err != nil {
		return err
	}
	delivered, err := s.settleTx(tx, t)
	if err != nil {
		return err
	}
	return s.commitOrder(tx, t.TenantID, delivered)
}

// settleTx places the order that a credited payment was meant for, or notes why
// it cannot be. The money is in the wallet either way. An error means neither.
func (s *Store) settleTx(tx *sql.Tx, t Topup) (delivered bool, err error) {
	p := t.Purchase
	if t.Status != TopupPaid || p == nil || p.Status != PurchaseWaiting {
		return false, nil
	}
	in := OrderRequest{ProductID: p.ProductID, ParentID: p.ParentID, Price: p.Price, Idem: "topup:" + t.No, Coupon: p.Coupon, agreed: t.created}
	v := purchaseTerms{name: p.Name}
	if err = tx.QueryRow(`SELECT effect,plan,days,rebate_bp,group_id,group_name FROM topup_purchases WHERE topup_no=?`, t.No).
		Scan(&v.effect, &v.plan, &v.days, &v.rebateBP, &v.groupID, &v.groupName); err != nil {
		return false, err
	}
	if v.quote, err = quoteOf(tx, t.No); err != nil {
		return false, err
	}
	if v.team, err = teamPaymentTx(tx, t.No); err != nil {
		return false, err
	}
	if done, err := purchaseDoneTx(tx, t); err != nil {
		return false, err
	} else if done {
		return false, requireOne(tx.Exec(`UPDATE topup_purchases SET status='failed',reason='付款期间已购买过这件商品' WHERE topup_no=? AND status='waiting'`, t.No))
	}
	if v.team != nil {
		// Whoever paid before goes first, see SettlePurchases.
		if behind, err := teamBehindTx(tx, v.team.id, p.ProductID, t.No); err != nil || behind {
			return false, err
		}
	}
	if _, err = tx.Exec(`SAVEPOINT purchase`); err != nil {
		return false, err
	}
	var o Order
	var active bool
	if err = tx.QueryRow(`SELECT status='active' FROM tenants WHERE id=?`, t.TenantID).Scan(&active); err != nil {
		return false, err
	}
	switch {
	case !active:
		// Decided now. Otherwise it could be charged long after, when the user is
		// back, if the shop is closed at the moment.
		err = fmt.Errorf("%w: 账号已停用", ErrForbidden)
	case v.effect == EffectRenew:
		// Paid in time is in time, whatever happened to the product or how
		// long this took.
		in.terms, in.paid = &v, t.paid
		o, delivered, err = s.placeOrderTx(tx, t.TenantID, in)
	case p.ParentID != "":
		err = conflict("terms_unknown", "商品在付款后有变动，没有自动续费")
	// It counts when the money arrived, not when this got its turn.
	case v.team != nil && t.paid > t.created+topupTTL+purchaseGrace, v.team == nil && s.Now().Unix() > t.created+topupTTL+purchaseGrace:
		err = conflict("paid_late", "付款到账太晚，没有自动下单")
	case v.team != nil:
		in.paidFor, in.paid, in.Team = &v, t.paid, &TeamClaim{terms: v.team}
		var place seat
		place, err = s.takeSeatTx(tx, t.TenantID, in)
		o.ID = place.id // that of the order it becomes
	default:
		if v.effect != "" {
			in.paidFor = &v
		}
		o, delivered, err = s.placeOrderTx(tx, t.TenantID, in)
	}
	if err == nil {
		return delivered, requireOne(tx.Exec(`UPDATE topup_purchases SET status='placed',order_id=? WHERE topup_no=? AND status='waiting'`, o.ID, t.No))
	}
	reason, final := refusal(err)
	if !final {
		return false, err
	}
	if _, e := tx.Exec(`ROLLBACK TO purchase`); e != nil {
		return false, e
	}
	s.takeGrantActivity(tx) // of the attempt
	if DenialCode(err) == "shop_paused" {
		return false, nil // tried again after maintenance
	}
	return false, requireOne(tx.Exec(`UPDATE topup_purchases SET status='failed',reason=? WHERE topup_no=? AND status='waiting'`, reason, t.No))
}

// purchaseDoneTx reports whether the user has got the product since this payment
// was started. The money then stays in the balance. Renewals have a rule of
// their own: an order has only one.
func purchaseDoneTx(tx *sql.Tx, t Topup) (done bool, err error) {
	if t.Purchase.ParentID != "" {
		return false, nil
	}
	// Orders and payments can start in the same second. Only an older
	// payment without an order sequence needs the conservative time check.
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_orders WHERE tenant_id=?1 AND product_id=?2
 AND COALESCE(seq > (SELECT min(after_order) FROM client_requests WHERE tenant_id=?1 AND topup_no=?3), paid_at>=?4)
 AND status NOT IN ('cancelled','refunded'))`, t.TenantID, t.Purchase.ProductID, t.No, t.created).Scan(&done)
	return done, err
}

// refusal separates a clear no, which leaves the money in the wallet, from a
// fault that is worth another try.
func refusal(err error) (string, bool) {
	for _, kind := range []error{ErrConflict, ErrInvalid, ErrForbidden, ErrNotFound} {
		if errors.Is(err, kind) {
			return strings.TrimPrefix(err.Error(), kind.Error()+": "), true
		}
	}
	return "", false
}
