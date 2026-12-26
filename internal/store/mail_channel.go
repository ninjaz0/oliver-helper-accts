package store

import (
	"database/sql"
	"fmt"
	"net/url"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// MailWebsite is a website of inbox.Websites as the administrator's page needs
// it.
type MailWebsite struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Method string `json:"method"`
}

func mailWebsites() (out []MailWebsite) {
	for _, w := range inbox.Websites {
		out = append(out, MailWebsite{w.ID, w.Name, w.Method})
	}
	return out
}

// checkProofKey refuses a channel that needs a key which the account lacks.
func checkProofKey(channel, seed string) error {
	if w, _ := inbox.WebsiteOf(channel); w.Method == inbox.Proof && seed == "" {
		return fmt.Errorf("%w: 「%s」要用两步验证密钥取码，请先填写密钥", ErrInvalid, w.Name)
	}
	return nil
}

// Before the list, an administrator entered one website to visit, and cards only
// noted that they use it. An older server still needs both, so they stay as they
// are. Cards that chose a website of the list have its ID instead, which an older
// server leaves to the administrator.
const mailSiteKey = "mail_site"

// oldVisitTx returns the ID of the website that was entered then, or nothing if
// there is none or the list does not have it. What a card has must not get to a
// website that nobody chose for it.
func oldVisitTx(q queryRower) (string, error) {
	var raw string
	if err := q.QueryRow(`SELECT COALESCE((SELECT CAST(value AS TEXT) FROM meta WHERE key=?),'')`, mailSiteKey).Scan(&raw); err != nil {
		return "", err
	}
	entered, err := mailsite.ParseSite([]byte(raw))
	if err != nil {
		return "", nil // the server from then did not use it either
	}
	for _, w := range inbox.Websites {
		if w.Method == inbox.Visit && samePage(entered.URL, w.Rules.URL) {
			return w.ID, nil
		}
	}
	return "", nil
}

func samePage(a, b string) bool {
	x, err1 := url.Parse(a)
	y, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && x.Scheme == y.Scheme && pageHost(x) == pageHost(y) && pagePath(x) == pagePath(y)
}

func pageHost(u *url.URL) string { return strings.TrimSuffix(strings.ToLower(u.Host), ":443") }
func pagePath(u *url.URL) string { return "/" + strings.TrimPrefix(u.EscapedPath(), "/") }

// fillTx says where a card's codes come from.
func (m *MailSource) fillTx(tx *sql.Tx, p vault.ExclusiveProfile) error {
	old, err := oldVisitTx(tx)
	if err != nil {
		return err
	}
	channel, address := mailSource(p, old)
	m.Kind, _ = inbox.ChannelOf(channel)
	m.URL = address
	if w, ok := inbox.WebsiteOf(channel); ok {
		m.URL, m.Website = w.Address(), w
	}
	if m.Kind == inbox.Proof {
		m.Proof = inbox.ProofOf(m.Address, p.TOTPSecret)
	}
	return nil
}

// Box is what the methods of internal/inbox want to know.
func (m MailSource) Box() inbox.Box {
	return inbox.Box{URL: m.URL, Email: m.Address, Proof: m.Proof}
}
