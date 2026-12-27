package store

import (
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
)

// GiftCard contains only the sender's message. Product terms belong to the gift.
type GiftCard struct {
	Cover string `json:"cover"`
	To    string `json:"to,omitempty"`
	From  string `json:"from,omitempty"`
	Text  string `json:"text,omitempty"`
}

var cardLink = regexp.MustCompile(`(?i)(://|www[.。．]|(?:mailto|https?|tel|javascript|data):|[a-z0-9-]+[.。．][a-z]{2,}|[\p{L}0-9-]+[.．](?:com|cn|中国|公司|网络)|(?:[0-9]{1,3}\.){3}[0-9]{1,3})`)
var cardCode = regexp.MustCompile(`(?i)(?:[a-hjkmnp-z2-9]{4}[\s-]*){3}[a-hjkmnp-z2-9]{4}`)

func (c GiftCard) valid() error {
	switch c.Cover {
	case "moon", "birthday", "newyear", "thanks", "climb", "simple":
	default:
		return coded(ErrInvalid, "card_cover", "请重新选择封面")
	}
	for i, s := range []string{c.To, c.From, c.Text} {
		limit := 12
		if i == 2 {
			limit = 60
		}
		if len(s) > limit*32 || uniseg.GraphemeClusterCount(s) > limit {
			return coded(ErrInvalid, "card_length", "称呼和落款各限 12 字，祝福限 60 字")
		}
		if strings.ContainsFunc(s, func(r rune) bool {
			if r == '\n' && i == 2 {
				return false
			}
			return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) && r != '\u200d' || r == '\u2028' || r == '\u2029'
		}) || strings.Count(s, "\n") > 2 {
			return coded(ErrInvalid, "card_format", "请移除特殊控制字符，祝福最多换行两次")
		}
		if cardLink.MatchString(s) || cardCode.MatchString(s) {
			return coded(ErrInvalid, "card_link", "贺卡里不能放链接或礼品码")
		}
	}
	return nil
}

func (c GiftCard) normalized() (GiftCard, error) {
	if c.Cover == "" {
		c.Cover = "moon"
	}
	c.To, c.From, c.Text = strings.TrimSpace(c.To), strings.TrimSpace(c.From), strings.TrimSpace(strings.ReplaceAll(c.Text, "\r\n", "\n"))
	return c, c.valid()
}

var errCardChanged = conflict("card_changed", "贺卡已变化或不能修改，请刷新后重试")

func (s *Store) EditGiftCard(tenant, id string, in GiftCard) error {
	c, err := in.normalized()
	if err != nil {
		return err
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	enabled, err := featureOpen(tx, giftsKey, tenant)
	if err != nil {
		return err
	}
	if !enabled {
		return conflict("gifts_closed", "礼品码还没有开放")
	}
	res, err := tx.Exec(`UPDATE gift_codes SET card_cover=?,card_to=?,card_from=?,card_text=?
 WHERE id=? AND buyer_id=? AND status='open'
 AND EXISTS(SELECT 1 FROM tenants WHERE id=buyer_id AND status='active')
 AND NOT EXISTS(SELECT 1 FROM gift_card_reports WHERE gift_id=gift_codes.id AND state<>'kept')`, c.Cover, c.To, c.From, c.Text, id, tenant)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errCardChanged
	}
	// A new revision may be reported again.
	if _, err = tx.Exec("DELETE FROM gift_card_reports WHERE gift_id=? AND state='kept'", id); err != nil {
		return err
	}
	return s.commitTx(tx)
}

// ReportGiftCard pins the message the recipient actually saw, without affecting
// redemption or a return. Repeated reports of the same revision do nothing.
func (s *Store) ReportGiftCard(code string, seen GiftCard) error {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.rollbackTx(tx)
	g, err := giftByCodeTx(tx, code)
	if err != nil {
		return err
	}
	if err = g.usable(); err != nil {
		return err
	}
	if g.card != seen || g.card.Cover == "" || g.card.To+g.card.From+g.card.Text == "" {
		return errCardChanged
	}
	if g.review != "" {
		return nil
	}
	if _, err = tx.Exec("INSERT INTO gift_card_reports(gift_id,id,state) VALUES(?,?,'pending')", g.id, NewID("gcr")); err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, g.buyer, "recipient", "gift.card.report", "gift", g.id, "", s.Now().Unix()); err != nil {
		return err
	}
	return s.commitTx(tx)
}

// ReviewGiftCard requires a pending complaint even for a read. Commit the audit
// before releasing any text. The complaint ID prevents stale decisions.
func (s *Store) ReviewGiftCard(id, report, action, actor string) (GiftCard, error) {
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return GiftCard{}, err
	}
	defer s.rollbackTx(tx)
	g, err := scanGift(tx.QueryRow("SELECT "+giftColumns+"WHERE g.id=? AND r.id=? AND r.state='pending' AND g.card_cover<>'' AND g.status IN ('open','redeemed')", id, report))
	if errors.Is(err, sql.ErrNoRows) {
		return GiftCard{}, errCardChanged
	}
	if err != nil {
		return GiftCard{}, err
	}
	var out GiftCard
	switch action {
	case "view":
		out = g.card
	case "hide", "keep":
		state := "kept"
		if action == "hide" {
			state = "hidden"
			if err = requireOne(tx.Exec("UPDATE gift_codes SET card_cover='moon',card_to='',card_from='',card_text='' WHERE id=?", id)); err != nil {
				return GiftCard{}, err
			}
		}
		if err = requireOne(tx.Exec("UPDATE gift_card_reports SET state=? WHERE id=? AND state='pending'", state, report)); err != nil {
			return GiftCard{}, err
		}
	default:
		return GiftCard{}, coded(ErrInvalid, "card_action", "请选择处理方式")
	}
	if err = s.recordAuditTx(tx, g.buyer, actor, "gift.card."+action, "gift", id, "", s.Now().Unix()); err != nil {
		return GiftCard{}, err
	}
	if err = s.commitTx(tx); err != nil {
		return GiftCard{}, err
	}
	return out, nil
}
