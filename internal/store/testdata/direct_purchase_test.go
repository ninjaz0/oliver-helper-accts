// Compiled only against the direct-purchase revision of the 0.6.0 server.
package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func TestSeedPurchases(t *testing.T) {
	TestSeedV060(t)
	v, _ := vault.New(make([]byte, 32))
	s, err := Open(filepath.Join(os.Getenv("ACCTS_FIXTURE_DIR"), "accts.db"), v)
	exclusiveOK(t, err)
	defer s.Close()
	f := &shopFixture{poolFixture: &poolFixture{t: t, st: s, now: time.Now()}}
	user := f.user("buyer", "")
	p := f.product(Product{Effect: EffectManual, Price: 1000})
	placed, err := f.payFor(user, p, "", 1000)
	exclusiveOK(t, err)
	f.arrive(placed)
	exclusiveOK(t, s.SettlePurchases())

	failed, err := f.payFor(user, p, "", 1000)
	exclusiveOK(t, err)
	p.Price = 1200
	_, err = s.SaveProduct(p, false, "platform")
	exclusiveOK(t, err)
	f.arrive(failed)
	exclusiveOK(t, s.SettlePurchases())
	f.wallet(user, 1000, 0)

	// Simulate a restart after crediting the difference but before ordering.
	waiting, err := f.payFor(user, p, "", 200)
	exclusiveOK(t, err)
	f.arrive(waiting)
	f.wallet(user, 1200, 0)
	if f.purchase(placed).Status != PurchasePlaced || f.purchase(failed).Status != PurchaseFailed || f.purchase(waiting).Status != PurchaseWaiting {
		t.Fatal("missing direct purchase state")
	}
}

func init() {
	// The payment has arrived, and the server restarts before it orders.
	seedWaitingRenewal = func(f *shopFixture, user string, renew Product, o Order) {
		top, err := f.payFor(user, renew, o.ID, 2800)
		exclusiveOK(f.t, err)
		f.arrive(top)
	}
}
