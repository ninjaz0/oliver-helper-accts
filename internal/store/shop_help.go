package store

import (
	"cmp"
	"database/sql"
	"fmt"
	"strings"
)

func helpText(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" || len([]rune(text)) > 200 {
		return "", fmt.Errorf("%w: 请填写说明，最多 200 个字符", ErrInvalid)
	}
	return text, nil
}

// RequestHelp records that a user reports a problem with a delivered card. An
// administrator decides what follows, so neither the card nor its term change.
func (s *Store) RequestHelp(id, tenant, text string) error {
	text, err := helpText(text)
	if err != nil {
		return err
	}
	return s.withOrder(id, func(tx *sql.Tx, o Order, now int64) error {
		if o.TenantID != tenant {
			return fmt.Errorf("%w: 订单不存在", ErrNotFound)
		}
		if !o.takesCard() || o.Status != OrderAftersale && (o.Status != OrderActive || o.ends <= now) {
			return conflict("not_delivered", "只有使用中的独享订单可以申请售后")
		}
		if o.Excluded {
			return conflict("not_covered", "账号被封，不在质保内")
		}
		if o.Help != "" {
			return conflict("help_open", "售后申请已提交，请等待管理员处理")
		}
		if _, err := tx.Exec(`UPDATE shop_orders SET help=?,help_no=help_no+1,help_reply='' WHERE id=?`, text, id); err != nil {
			return err
		}
		if err := orderEventTx(tx, id, o.Status, "tenant:"+tenant, "申请售后："+text, now); err != nil {
			return err
		}
		return alertTx(tx, "order_help", id, clip(o.Name+"："+text, 300), now)
	})
}

// AnswerHelp settles a request without a replacement or a refund. Those two
// settle it by themselves. no is the request the administrator saw.
func (s *Store) AnswerHelp(id string, no int64, text, actor string) error {
	text, err := helpText(cmp.Or(strings.TrimSpace(text), "已处理"))
	if err != nil {
		return err
	}
	return s.withOrder(id, func(tx *sql.Tx, o Order, now int64) error {
		if o.Help == "" || o.HelpNo != no {
			return conflict("help_closed", "这个售后申请已经处理，请刷新后重试")
		}
		if _, err := tx.Exec(`UPDATE shop_orders SET help='',help_reply=? WHERE id=?`, text, id); err != nil {
			return err
		}
		if err := orderEventTx(tx, id, o.Status, actor, "回复售后申请："+text, now); err != nil {
			return err
		}
		return s.recordAuditTx(tx, o.TenantID, actor, "shop.answer", "order", id, text, now)
	})
}
