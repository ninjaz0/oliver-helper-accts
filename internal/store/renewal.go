package store

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
)

// A renewal is an order of its own. It is paid while the earlier order runs
// and waits until that one is about to end. Then it takes a new card, and the
// earlier order is closed in the same transaction. From then on it is like any
// other order for a card. See docs/shop/renewal.md.
//
// Two things always hold. An order has one queued renewal at most, see
// idx_orders_renewal. And while an order is active or in after-sales, the only
// ended orders that name it as their parent are renewals of the old kind,
// which extended its card.

const (
	// handoverLead is how long before the end of a card its successor comes. A
	// computer restores the personal login when the time is up, so a card that
	// came later would restart ChatGPT twice.
	handoverLead = 10 * 60
	// shortRest is a rest of a term that does not get a replacement of its own
	// when a renewal follows. It is paid back, and the renewal starts.
	shortRest = 86400
	// renewalOutlook is how far ahead the administrator sees renewals coming.
	renewalOutlook = 3 * 86400

	// autoReissueLimit is how often one order gets another card because the
	// account was lost, before somebody looks at it.
	autoReissueLimit = 2
	// autoReissueWindow is the time to which ShopSettings.AutoReissueDaily applies.
	autoReissueWindow = 86400
	autoReissueActor  = "system:auto_reissue"
)

// left is what remains of the term at some moment. A renewal can have its card
// a few minutes before its own term begins, and those do not count.
func (o *Order) left(at int64) int64 { return max(o.ends-max(at, o.started), 0) }

// endAfter is when a term ends that goes on now with the given rest.
func (o *Order) endAfter(left, now int64) int64 { return max(now, o.started) + left }

// takesCard is true for orders that are delivered with a card of their own.
func (o *Order) takesCard() bool { return o.Effect == EffectExclusive || o.Effect == EffectRenew }

// renewalPendingSQL is true for a renewal (alias o) whose turn has not come:
// the earlier order still runs, or somebody has to settle it first. now is the
// parameter for the time.
func renewalPendingSQL(o, now string) string {
	return `(` + o + `.status='queued' AND ` + o + `.effect='exclusive_renew' AND EXISTS(SELECT 1 FROM shop_orders rp WHERE rp.id=` + o + `.parent_id
 AND (rp.status='aftersale' OR rp.status='active' AND rp.ends_at>` + now + `+` + fmt.Sprint(handoverLead) + `)))`
}

// cardRenewalSQL is true for a row of exclusive_accounts whose order has a paid
// renewal.
const cardRenewalSQL = `EXISTS(SELECT 1 FROM shop_orders co JOIN shop_orders cr ON cr.parent_id=co.id AND cr.status='queued'
 WHERE co.card_id=exclusive_accounts.id AND co.card_id<>'' AND co.status IN ('active','aftersale'))`

// cardStandsSQL is true for a card (alias x) that its owner has besides others.
// One in after-sales does not count, nor one whose order was closed because its
// successor is here already. Renewals of the old kind closed at once as well,
// but there the order that they extended still runs.
const cardStandsSQL = `NOT EXISTS(SELECT 1 FROM shop_orders o WHERE o.card_id=x.id AND o.card_id<>'' AND o.status='aftersale')
 AND (NOT EXISTS(SELECT 1 FROM shop_orders o WHERE o.card_id=x.id AND o.card_id<>'' AND o.status='ended') OR EXISTS(SELECT 1 FROM shop_orders o WHERE o.card_id=x.id AND o.card_id<>'' AND o.status='active'))`

// orderWaitsSQL is true for an order (alias o) that would take a card now.
func orderWaitsSQL(o, now string) string {
	return `(` + o + `.status='aftersale' AND ` + o + `.reissue=1 OR ` + o + `.status='queued' AND ` + o + `.effect IN ('exclusive','exclusive_renew') AND NOT ` + renewalPendingSQL(o, now) + `)`
}

// orderTurnSQL sorts waiting orders: replacements, renewals, then new orders.
func orderTurnSQL(o string) string {
	return `CASE WHEN ` + o + `.status='aftersale' THEN 0 WHEN ` + o + `.effect='exclusive_renew' THEN 1 ELSE 2 END,` + o + `.paid_at,` + o + `.seq`
}

// queuedRenewalTx returns the renewal that waits for an order, if any.
func queuedRenewalTx(q queryRower, order string) (Order, bool, error) {
	o, err := scanOrder(q.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.parent_id=? AND o.status='queued'`, order))
	if errors.Is(err, ErrNotFound) {
		return Order{}, false, nil
	}
	return o, err == nil, err
}

// openOrderTx fails while a user has an order for a card that is not settled,
// and names the one to deal with first. Refunding an order cancels the renewal
// that waits for it, so that one comes last. The end of the number is what the
// list of orders shows.
func openOrderTx(tx *sql.Tx, tenant string) error {
	o, err := scanOrder(tx.QueryRow(`SELECT `+orderColumns+` FROM shop_orders o WHERE o.tenant_id=? AND o.effect IN ('exclusive','exclusive_renew')
 AND o.status IN ('queued','active','aftersale') ORDER BY o.status='queued',o.seq LIMIT 1`, tenant))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	what := map[string]string{
		OrderActive: "还在服务期内，请等它到期或先退款", OrderAftersale: "还在售后中，请先退款", OrderQueued: "已付款，还没有交付，请先取消",
	}[o.Status]
	return fmt.Errorf("%w: 该用户的订单 …%s（%s）%s", ErrConflict, o.ID[max(len(o.ID)-8, 0):], o.Name, what)
}

var errRenewalExists = conflict("renewal_exists", "该订单已经续费")

// renewableTx checks that a renewal can follow an order. paid is the moment the
// money arrived if that was meant for this renewal, or 0. Then the order may be
// in after-sales or over by now, as long as it was not over at that moment.
func renewableTx(tx *sql.Tx, id, tenant, plan string, paid, now int64) error {
	parent, err := orderTx(tx, id)
	if err != nil {
		return err
	}
	if parent.TenantID != tenant {
		return fmt.Errorf("%w: 订单不存在", ErrNotFound)
	}
	fits := parent.Status == OrderActive && parent.ends > cmp.Or(paid, now)
	if paid != 0 && !fits {
		fits = parent.Status == OrderAftersale || parent.Status == OrderEnded && parent.closed == parent.ends && parent.ends > paid
	}
	if !parent.takesCard() || parent.Plan != plan || !fits {
		return conflict("not_renewable", "该订单已到期、正在售后或套餐不同，不能续费")
	}
	// While the order runs, only a queued renewal can follow it. Once it is
	// over, the one that took its place counts as well.
	var taken bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_orders WHERE parent_id=?1 AND effect='exclusive_renew'
 AND (status='queued' OR ?2='ended' AND status<>'cancelled' AND started_at>=?3))`, id, parent.Status, parent.ends).Scan(&taken)
	if err == nil && taken {
		err = errRenewalExists
	}
	return err
}

// deliverRenewalTx gives a renewal its card. The new term follows the old one
// without a gap or an overlap, or starts now if the old one is over.
func (s *Store) deliverRenewalTx(tx *sql.Tx, o Order, card string, now int64) error {
	parent, err := orderTx(tx, o.ParentID)
	if err != nil {
		return err
	}
	start := now
	switch {
	case parent.TenantID != o.TenantID || parent.Status == OrderAftersale || parent.Status == OrderActive && parent.ends > now+handoverLead:
		return conflict("not_due", "上一单还没有结束，不能换上续费的新账号")
	case parent.Status == OrderActive:
		// Its card goes on until the end, but the order is done. Whatever
		// happens to the old account from here on concerns nobody any more.
		start = max(now, parent.ends)
		if err = requireOne(tx.Exec(`UPDATE shop_orders SET status='ended',closed_at=ends_at WHERE id=? AND status='active' AND ends_at=?`, parent.ID, parent.ends)); err != nil {
			return err
		}
		if err = orderEventTx(tx, parent.ID, OrderEnded, "system", "已换上续费的新账号", now); err != nil {
			return err
		}
	}
	return s.startRenewalTx(tx, o, cmp.Or(parent.CardID, parent.lastCard), card, start, now)
}

// startRenewalTx begins the full term of a renewal at start. from is the card
// that its owner has used so far.
func (s *Store) startRenewalTx(tx *sql.Tx, o Order, from, card string, start, now int64) error {
	ends := start + o.Days*86400
	if err := s.deliverCardTx(tx, card, o.TenantID, now, ends, "shop:"+o.ID); err != nil {
		return err
	}
	if err := requireOne(tx.Exec(`UPDATE shop_orders SET status='active',card_id=?,started_at=?,ends_at=? WHERE id=? AND status='queued'`, card, start, ends, o.ID)); err != nil {
		return err
	}
	if err := orderEventTx(tx, o.ID, OrderActive, "system", "已换上新账号", now); err != nil {
		return err
	}
	if err := followCardTx(tx, o.TenantID, from, card, "已换上续费的新账号", now); err != nil {
		return err
	}
	return s.completePurchaseTx(tx, o, now)
}

// followCardTx moves the computers that use one card to the card that takes
// its place. While the old one still works, a computer that has to sign in to
// the new one first stays where it is. The choice of any other card stands.
func followCardTx(tx *sql.Tx, tenant, from, to, reason string, now int64) error {
	if from == "" {
		return nil
	}
	// Deleting the old card stopped these computers, not their user.
	if _, err := tx.Exec(`UPDATE devices SET dispatch_enabled=1,resume_card_id='',device_seq=device_seq+1,grant_seq=grant_seq+1
 WHERE tenant_id=? AND status='active' AND resume_card_id=? AND exclusive_current_id IN ('',?2)`, tenant, from); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id FROM devices WHERE tenant_id=? AND status='active' AND exclusive_current_id=?`, tenant, from)
	if err != nil {
		return err
	}
	var devices []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		devices = append(devices, id)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil || len(devices) == 0 {
		return err
	}
	var works bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_accounts WHERE id=? AND tenant_id=? AND ends_at>? AND fault='')`, from, tenant, now).Scan(&works); err != nil {
		return err
	}
	for _, id := range devices {
		if works {
			a, err := scanExclusive(tx.QueryRow(`SELECT `+exclusiveColumns+` FROM exclusive_accounts WHERE id=?`, to), now)
			if err == nil {
				err = reachTx(tx, id, &a)
			}
			if err != nil {
				return err
			}
			if !a.delivers() || a.Login == LoginServer && a.ATExpiresAt <= now {
				continue
			}
		}
		if _, err = tx.Exec(`UPDATE devices SET exclusive_current_id=?,exclusive_switch_reason=?,exclusive_switch_at=? WHERE id=?`, to, reason, now, id); err != nil {
			return err
		}
	}
	return nil
}

// ---------- replacement without an administrator ----------

// loseOrderTx stops the clock of the order behind a card that cannot be used.
// lost says that the account itself is gone, and proven that the server has
// found that out itself. With both, the switch can give the order another card at
// once, up to its limits. Everything else waits for the administrator, who is not
// bound by them.
func (s *Store) loseOrderTx(tx *sql.Tx, card, note string, lost, proven bool, now int64) (FaultOutcome, error) {
	out := FaultOutcome{Outcome: FaultManual}
	if lost && note == NoteBlocked {
		if excluded, err := excludeOrderTx(tx, card, now); err != nil || excluded {
			return out, err
		}
	}
	// An order that waited before is in somebody's hands, whether or not the
	// switch has been turned on since.
	id, err := pauseOrderTx(tx, card, note, now)
	if err != nil || id == "" || !lost || !proven {
		return out, err
	}
	set, err := shopSettings(tx)
	if err != nil || !set.AutoReissue {
		return out, err
	}
	o, err := orderTx(tx, id)
	if err != nil {
		return out, err
	}
	if o.AutoReissues >= autoReissueLimit {
		return out, orderEventTx(tx, o.ID, OrderAftersale, "system", fmt.Sprintf("已自动补发 %d 次，等待管理员处理", o.AutoReissues), now)
	}
	recent, last, err := autoReissuedTx(tx, now)
	if err != nil {
		return out, err
	}
	if recent >= set.AutoReissueDaily {
		if err = orderEventTx(tx, o.ID, OrderAftersale, "system", "自动补发已达 24 小时上限，等待管理员处理", now); err != nil {
			return out, err
		}
		// Once until there is room again. The switch does nothing before that,
		// so an alert since its last replacement is about the same limit.
		var told bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM security_alerts WHERE kind='auto_reissue_limit' AND last_at>=?)`, last).Scan(&told); err != nil || told {
			return out, err
		}
		return out, alertTx(tx, "auto_reissue_limit", "shop", fmt.Sprintf("24 小时内已自动补发 %d 单，之后的订单停在售后中", recent), now)
	}
	if err = s.reissueTx(tx, o, note+"，自动补发", autoReissueActor, now); err != nil {
		return out, err
	}
	if _, err = tx.Exec(`INSERT INTO shop_auto_reissues(order_id,card_id,note,at) VALUES(?,?,?,?)`, o.ID, card, note, now); err != nil {
		return out, err
	}
	out.Outcome = FaultWaiting
	if out.CardID, err = s.deliverWaitingTx(tx, o.ID, now); err == nil && out.CardID != "" {
		out.Outcome = FaultReplaced
	}
	return out, err
}

// autoReissuedTx counts what the switch did within the last 24 hours, and says
// when it did so last.
func autoReissuedTx(q queryRower, now int64) (n, last int64, err error) {
	err = q.QueryRow(`SELECT count(*),COALESCE(max(at),0) FROM shop_auto_reissues WHERE at>?`, now-autoReissueWindow).Scan(&n, &last)
	return n, last, err
}
