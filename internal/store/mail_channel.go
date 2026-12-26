package store

import (
	"fmt"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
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

// fill says where a card's codes come from.
func (m *MailSource) fill(p vault.ExclusiveProfile) {
	channel, address := mailSource(p)
	m.Kind, _ = inbox.ChannelOf(channel)
	m.URL = address
	if w, ok := inbox.WebsiteOf(channel); ok {
		m.URL, m.Website = w.Address(), w
	}
	if m.Kind == inbox.Proof {
		m.Proof = inbox.ProofOf(m.Address, p.TOTPSecret)
	}
}

// Box is what the methods of internal/inbox want to know.
func (m MailSource) Box() inbox.Box {
	return inbox.Box{URL: m.URL, Email: m.Address, Proof: m.Proof}
}
