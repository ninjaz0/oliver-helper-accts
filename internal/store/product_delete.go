package store

import (
	"database/sql"
	"errors"
	"fmt"
)

var errProductDeleted = coded(ErrNotFound, "product_deleted", "商品已删除")

// DeleteProduct takes a product out of the shop for good. Nothing about money or
// orders changes: an order has its own copy of what was agreed, and a payment
// that is on its way is treated as if the product were not for sale any more.
// version is the one that the caller has read.
//
// The row goes too, unless an order, a payment, a gift code or a team that waits names it. Then it
// stays, marked and not for sale, so that an earlier server does not sell it either.
func (s *Store) DeleteProduct(id string, version int64, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	var name string
	var price int64
	err = tx.QueryRow(`UPDATE shop_products SET deleted_at=?1,listed=0,version=version+1,updated_at=?1 WHERE id=?2 AND version=?3 AND deleted_at=0 RETURNING name,price`, now, id, version).Scan(&name, &price)
	if errors.Is(err, sql.ErrNoRows) {
		return staleProductTx(tx, id)
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM group_prices WHERE product_id=?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM level_prices WHERE product_id=?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM product_floors WHERE product_id=?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM team_offers WHERE product_id=?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM shop_products WHERE id=?1 AND NOT EXISTS(SELECT 1 FROM shop_orders WHERE product_id=?1)
 AND NOT EXISTS(SELECT 1 FROM topup_purchases WHERE product_id=?1) AND NOT EXISTS(SELECT 1 FROM gift_codes WHERE product_id=?1)
 AND NOT EXISTS(SELECT 1 FROM team_buys WHERE product_id=?1 AND status='waiting')`, id); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, "", actor, "shop.product_delete", "product", id, fmt.Sprintf("%s · %d 分", name, price), now); err != nil {
		return err
	}
	return tx.Commit()
}

// staleProductTx says why a version of a product is not there.
func staleProductTx(tx *sql.Tx, id string) error {
	var there bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM shop_products WHERE id=? AND deleted_at=0)`, id).Scan(&there); err != nil {
		return err
	}
	if !there {
		return errProductDeleted
	}
	return conflict("product_changed", "商品已被修改，请刷新后重试")
}
