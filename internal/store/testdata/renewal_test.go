// Compiled against both 0.6.0 server revisions by TestUpgradeKeepsOldRenewals.
// Those extend the card of the earlier order as soon as a renewal is paid.
package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Set by the revision that can order after a payment.
var seedWaitingRenewal func(f *shopFixture, user string, renew Product, order Order)

func TestSeedRenewals(t *testing.T) {
	dir := os.Getenv("ACCTS_FIXTURE_DIR")
	if dir == "" {
		t.Fatal("missing fixture directory")
	}
	v, _ := vault.New(make([]byte, 32))
	s, err := Open(filepath.Join(dir, "accts.db"), v)
	exclusiveOK(t, err)
	defer s.Close()
	f := &shopFixture{poolFixture: &poolFixture{t: t, st: s, now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}}
	s.SetClock(func() time.Time { return f.now })
	p := f.plus(28000)
	renew := f.product(Product{Effect: EffectRenew, Plan: "plus", Price: 2800})

	// Renewed on day 5: the card already lasts 56 days.
	u := f.user("renewed", "")
	f.fund(u, 28000, 2800)
	f.readyCard("renewed", "plus")
	o := f.buy(u, p, "") // 25200 cash and 2800 bonus
	f.now = f.now.Add(5 * day)
	f.buy(u, renew, o.ID) // 2800 cash

	if seedWaitingRenewal != nil {
		w := f.user("waiting", "")
		f.fund(w, 28000, 0)
		f.readyCard("waiting", "plus")
		seedWaitingRenewal(f, w, renew, f.buy(w, p, ""))
	}
	f.now = f.now.Add(9 * day)
	quote, err := s.RefundQuote(o.ID)
	exclusiveOK(t, err)
	raw, err := json.Marshal(quote)
	exclusiveOK(t, err)
	exclusiveOK(t, os.WriteFile(filepath.Join(dir, "quote.json"), raw, 0600))
}
