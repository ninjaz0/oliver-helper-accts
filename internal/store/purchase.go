package store

import (
	"errors"
	"fmt"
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
}

func (p *TopupPurchase) same(q *TopupPurchase) bool {
	if p == nil || q == nil {
		return p == q
	}
	return p.ProductID == q.ProductID && p.ParentID == q.ParentID && p.Price == q.Price
}

// CreatePurchase starts a payment for the part of a price the wallet does not
// cover. The order follows by itself once the money has arrived. amount is
// what the user agreed to pay and must still be right.
func (s *Store) CreatePurchase(tenant, provider string, amount int64, in OrderRequest) (Topup, error) {
	if err := in.check(); err != nil {
		return Topup{}, err
	}
	buy := &TopupPurchase{ProductID: in.ProductID, ParentID: in.ParentID, Price: in.Price}
	var known bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM topups WHERE tenant_id=? AND idem=?)`, tenant, in.Idem).Scan(&known); err != nil {
		return Topup{}, err
	}
	if !known {
		name, err := s.tryPurchase(tenant, amount, in)
		if err != nil {
			return Topup{}, err
		}
		buy.Name = name
	}
	return s.createTopup(tenant, provider, amount, in.Idem, buy)
}

// tryPurchase places the order as if the money were there and undoes it, so
// nobody pays for something that would be refused afterwards.
func (s *Store) tryPurchase(tenant string, amount int64, in OrderRequest) (string, error) {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer s.rollbackTx(tx)
	set, err := shopSettings(tx)
	if err != nil {
		return "", err
	}
	w, err := walletTx(tx, tenant)
	if err != nil {
		return "", err
	}
	short := in.Price - w.Cash - w.Bonus
	if short <= 0 {
		return "", conflict("balance_enough", "余额已足够，请直接用余额付款")
	}
	if amount != max(short, set.TopupMin) {
		return "", conflict("amount_changed", "余额已变化，请重新确认付款金额")
	}
	if _, err = moveWalletTx(tx, walletMove{tenant: tenant, kind: "topup", ref: "try", actor: "system", cash: amount}, s.Now().Unix()); err != nil {
		return "", err
	}
	in.Idem = "topup:try"
	o, _, err := s.placeOrderTx(tx, tenant, in)
	return o.Name, err
}

// SettlePurchases places the orders whose payment has arrived. Everything is
// in the database, so a restart in between loses nothing.
func (s *Store) SettlePurchases() error {
	rows, err := s.db.Query(`SELECT b.topup_no FROM topup_purchases b JOIN topups u ON u.no=b.topup_no WHERE b.status='waiting' AND u.status='paid' ORDER BY u.paid_at,u.no LIMIT 50`)
	if err != nil {
		return err
	}
	var due []string
	for rows.Next() {
		var no string
		if err = rows.Scan(&no); err != nil {
			rows.Close()
			return err
		}
		due = append(due, no)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var failed error
	for _, no := range due {
		if err := s.settlePurchase(no); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", no, err))
		}
	}
	return failed
}

func (s *Store) settlePurchase(no string) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	t, err := scanTopup(tx.QueryRow(`SELECT `+topupColumns+` FROM topups u WHERE u.no=?`, no))
	if err != nil {
		return err
	}
	p := t.Purchase
	if t.Status != TopupPaid || p == nil || p.Status != PurchaseWaiting {
		return nil
	}
	var o Order
	var delivered bool
	if s.Now().Unix() > t.created+topupTTL+purchaseGrace {
		err = conflict("paid_late", "付款到账太晚，没有自动下单")
	} else {
		o, delivered, err = s.placeOrderTx(tx, t.TenantID, OrderRequest{ProductID: p.ProductID, ParentID: p.ParentID, Price: p.Price, Idem: "topup:" + no})
	}
	if err == nil {
		if err = requireOne(tx.Exec(`UPDATE topup_purchases SET status='placed',order_id=? WHERE topup_no=? AND status='waiting'`, o.ID, no)); err != nil {
			return err
		}
		return s.commitOrder(tx, t.TenantID, delivered)
	}
	if DenialCode(err) == "shop_paused" {
		return nil // tried again after maintenance
	}
	reason, final := refusal(err)
	if !final {
		return err
	}
	s.rollbackTx(tx)
	_, err = s.db.Exec(`UPDATE topup_purchases SET status='failed',reason=? WHERE topup_no=? AND status='waiting'`, reason, no)
	return err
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
