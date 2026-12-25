package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
)

// Who waited for a code that OpenAI sent by email is noted until the account is
// signed in to. An older server ignores these notes.

const mailWaitKey = "mail_wait:"

// mailMissedFor is how long such a note is of interest.
const mailMissedFor = 3 * 24 * time.Hour

type mailNote struct {
	Device string `json:"device"`
	At     int64  `json:"at"`
}

// unusedCard: no computer can use the card x.
const unusedCard = `(x.generation=0 OR x.needs_relogin=1) AND NOT EXISTS(SELECT 1 FROM exclusive_logins l WHERE l.card_id=x.id AND l.state='active')`

// MailMissed is a sign-in that got no code.
type MailMissed struct {
	CardID   string `json:"cardId"`
	Customer string `json:"customer"`
	Email    string `json:"email"`
	Device   string `json:"device"`
	OrderID  string `json:"orderId,omitempty"`
	At       string `json:"at"`
}

// SigninSince reports whether a computer has begun to sign in after that. It
// knows so after a restart as well.
func (s *Store) SigninSince(device string, at time.Time) (yes bool, err error) {
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM exclusive_signins WHERE device_id=? AND began_at>?)`, device, at.Unix()).Scan(&yes)
	return yes, err
}

// SigninBegan says when a sign-in of a computer began, while its result counts.
func (s *Store) SigninBegan(device, card, flow string) (time.Time, error) {
	var at int64
	err := s.db.QueryRow(`SELECT began_at FROM exclusive_signins WHERE flow=? AND card_id=? AND device_id=? AND began_at>?`, flow, card, device, s.Now().Unix()-signinLife).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return time.Unix(at, 0), err
}

// NoteMailWait notes that a computer needs a code from the administrator.
func (s *Store) NoteMailWait(card, device string) error {
	raw, err := json.Marshal(mailNote{device, s.Now().Unix()})
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM meta WHERE substr(key,1,?)=? AND json_extract(CAST(value AS TEXT),'$.at')<?`, len(mailWaitKey), mailWaitKey, s.Now().Add(-mailMissedFor).Unix()); err != nil {
		return err
	}
	if err = setMetaTx(tx, mailWaitKey+card, string(raw)); err != nil {
		return err
	}
	return tx.Commit()
}

// mailCameTx: somebody has signed in, or the card is gone. So nothing is missing.
func mailCameTx(tx *sql.Tx, card string) error {
	_, err := tx.Exec(`DELETE FROM meta WHERE key=?`, mailWaitKey+card)
	return err
}

// MailsMissed lists the accounts whose owner still cannot use them, the latest
// first. Another card, a login of any kind or the end of the service settle it.
func (s *Store) MailsMissed() ([]MailMissed, error) {
	now := s.Now()
	rows, err := s.db.Query(`SELECT x.id,x.email,t.name,CAST(m.value AS TEXT),
 COALESCE((SELECT o.id FROM shop_orders o WHERE o.card_id=x.id AND o.status='active' AND o.reissue=0 AND o.ends_at>?1),'')
 FROM meta m JOIN exclusive_accounts x ON x.id=substr(m.key,?2) JOIN tenants t ON t.id=x.tenant_id
 WHERE substr(m.key,1,?2-1)=?3 AND x.ends_at>?1 AND x.fault='' AND t.status='active' AND `+unusedCard, now.Unix(), len(mailWaitKey)+1, mailWaitKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MailMissed
	for rows.Next() {
		var m MailMissed
		var raw string
		var note mailNote
		if err = rows.Scan(&m.CardID, &m.Email, &m.Customer, &raw, &m.OrderID); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(raw), &note) != nil || now.Sub(time.Unix(note.At, 0)) > mailMissedFor {
			continue
		}
		m.Device, m.At = note.Device, time.Unix(note.At, 0).UTC().Format(time.RFC3339)
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b MailMissed) int { return strings.Compare(b.At, a.At) })
	return out, rows.Err()
}

// addMailSourcesTx names the channel of each card for the administrator.
func (s *Store) addMailSourcesTx(tx *sql.Tx, cards []ExclusiveCard) error {
	rows, err := tx.Query(`SELECT id,email,enc_profile FROM exclusive_accounts WHERE has_inbox=0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	kinds := map[string]string{}
	for rows.Next() {
		var id, email string
		var sealed []byte
		if err = rows.Scan(&id, &email, &sealed); err != nil {
			return err
		}
		if p, err := s.vault.OpenExclusiveProfile(id, email, sealed); err == nil {
			kinds[id], _ = mailSource(p)
		}
	}
	for i := range cards {
		if cards[i].MailSource = kinds[cards[i].ID]; cards[i].HasInbox {
			cards[i].MailSource = inbox.Link
		}
	}
	return rows.Err()
}

const mailSiteKey = "mail_site"

// MailSite is the website that clients look for codes on, empty for none.
func (s *Store) MailSite() (string, error) {
	var raw string
	err := s.db.QueryRow(`SELECT COALESCE((SELECT CAST(value AS TEXT) FROM meta WHERE key=?),'')`, mailSiteKey).Scan(&raw)
	return raw, err
}

// SetMailSite stores what the caller has checked, or removes it if it is empty.
func (s *Store) SetMailSite(raw, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	detail := "取件网站的设置已更新"
	if raw == "" {
		detail = "取件网站的设置已删除"
		_, err = tx.Exec(`DELETE FROM meta WHERE key=?`, mailSiteKey)
	} else {
		err = setMetaTx(tx, mailSiteKey, raw)
	}
	if err != nil {
		return err
	}
	if err = s.recordAuditTx(tx, "", actor, "exclusive.mail_site", "settings", mailSiteKey, detail, s.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// MailVisit gives a computer what it needs to look for a code on that website.
// This is the only way that the key of the two-step codes ever leaves the server,
// so the caller has to know that the computer waits for a code right now. What
// the website does not ask for is not given out.
func (s *Store) MailVisit(tenant, device, card string, needPassword, needSecret bool) (email, password, secret string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", "", "", err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	a, err := ownedExclusiveTx(tx, tenant, device, card, now)
	if err != nil {
		return "", "", "", err
	}
	var sealed []byte
	if err = tx.QueryRow(`SELECT enc_profile FROM exclusive_accounts WHERE id=?`, card).Scan(&sealed); err != nil {
		return "", "", "", err
	}
	p, err := s.vault.OpenExclusiveProfile(card, a.Email, sealed)
	if err != nil {
		return "", "", "", err
	}
	if kind, _ := mailSource(p); kind != inbox.Visit {
		return "", "", "", conflict("no_visit", "这个账号不从取件网站取验证码")
	}
	detail := "电脑取得了查邮件用的资料：邮箱"
	if needPassword {
		password, detail = p.Password, detail+"、密码"
	}
	if needSecret {
		secret, detail = p.TOTPSecret, detail+"、两步验证密钥"
	}
	if err = s.recordAuditTx(tx, tenant, DeviceOwner(device), "exclusive.mail_visit", "exclusive", card, detail, now); err != nil {
		return "", "", "", err
	}
	return a.Email, password, secret, tx.Commit()
}
