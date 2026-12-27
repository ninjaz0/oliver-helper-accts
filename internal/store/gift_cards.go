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

// Keep in sync with web/gift-card.js. Plain text is never linkified.
var cardLink = regexp.MustCompile(`(?i)(://|www[.。．]|(?:mailto|https?|tel|javascript|data):|[\p{L}0-9-]+[.。．](?:(?:com|cn|net|org|edu|gov|io|me|co|app|dev|xyz|top|info|cc|vip|tv|ai|uk|hk|tw|jp)(?:[^a-z0-9-]|$)|中国|公司|网络)|(?:[0-9]{1,3}\.){3}[0-9]{1,3})`)
var cardCode = regexp.MustCompile(`(?i)(?:[a-hjkmnp-z2-9]{4}-){3}[a-hjkmnp-z2-9]{4}`)
var compactCode = regexp.MustCompile(`(?i)\b[a-hjkmnp-z2-9]{16}\b`)

func containsCardCode(s string) bool {
	if cardCode.MatchString(s) {
		return true
	}
	for _, code := range compactCode.FindAllString(s, -1) {
		if strings.ContainsFunc(code, unicode.IsDigit) && strings.ContainsFunc(code, unicode.IsLetter) {
			return true
		}
	}
	return false
}

// Subdivision flags use invisible tag letters after a black flag.
var cardFlag = regexp.MustCompile(`🏴[\x{e0061}-\x{e007a}]{2,6}\x{e007f}`)

func validCardText(s string, multiline bool) bool {
	visible := s == ""
	if strings.Count(s, "\n") > 2 {
		return false
	}
	clusters := uniseg.NewGraphemes(cardFlag.ReplaceAllString(s, "🏴"))
	for clusters.Next() {
		marks := 0
		for _, r := range clusters.Str() {
			switch {
			case r == '\n' && multiline, r == '\u200d':
			case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == '\u2028', r == '\u2029':
				return false
			case unicode.IsMark(r), r == '\u0e33', r == '\u0eb3':
				// Thai and Lao AM also extend a grapheme but are classified as letters.
				marks++
				if marks > 4 {
					return false
				}
			case !unicode.IsSpace(r) && !strings.ContainsRune("\u115f\u1160\u2800\u3164\uffa0", r):
				visible = true
			}
		}
	}
	return visible
}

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
		if !validCardText(s, i == 2) {
			return coded(ErrInvalid, "card_format", "请检查空白和叠加符号，祝福最多换行两次")
		}
		if cardLink.MatchString(s) || containsCardCode(s) {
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
