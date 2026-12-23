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
	// Sold for other terms than 28 days, and one product nobody can buy.
	f.product(Product{Name: "month", Effect: EffectExclusive, Plan: "pro", Days: 30, Price: 31000, AllowQueue: true})
	f.product(Product{Name: "week", Effect: EffectRenew, Plan: "pro", Days: 7, Price: 900})
	f.product(Product{Name: "help", Effect: EffectManual, Price: 100})

	// This server delivers a renewal at once. Two that wait are damage.
	x := f.user("double", "")
	f.fund(x, 28000, 900)
	f.readyCard("double", "plus")
	d := f.buy(x, p, "") // 900 bonus and 27100 cash
	f.fund(x, 8000, 100)
	for range 3 {
		r := f.buy(x, renew, d.ID) // the first one has 100 bonus
		for _, q := range []string{`UPDATE shop_orders SET status='queued',card_id='',started_at=0,ends_at=0,closed_at=0 WHERE id=?1`,
			`DELETE FROM shop_order_events WHERE order_id=?1 AND status='ended'`} {
			_, err = s.db.Exec(q, r.ID)
			exclusiveOK(t, err)
		}
	}
	for _, q := range []string{`UPDATE shop_orders SET ends_at=?2 WHERE id=?1`, `UPDATE exclusive_accounts SET ends_at=?2 WHERE id=?3`} {
		_, err = s.db.Exec(q, d.ID, d.ends, d.CardID)
		exclusiveOK(t, err)
	}

	f.now = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	quote, err := s.RefundQuote(o.ID)
	exclusiveOK(t, err)
	raw, err := json.Marshal(quote)
	exclusiveOK(t, err)
	exclusiveOK(t, os.WriteFile(filepath.Join(dir, "quote.json"), raw, 0600))
}
