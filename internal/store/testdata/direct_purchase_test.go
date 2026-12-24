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
	f := &shopFixture{poolFixture: &poolFixture{t: t, st: s, now: time.Now().Add(-2 * time.Second)}}
	// Old payments only record whole seconds. Make these separate
	// purchases unambiguous even when the fixture runs very quickly.
	s.SetClock(func() time.Time { return f.now })
	user := f.user("buyer", "")
	p := f.product(Product{Effect: EffectManual, Price: 1000})
	placed, err := f.payFor(user, p, "", 1000)
	exclusiveOK(t, err)
	f.arrive(placed)
	exclusiveOK(t, s.SettlePurchases())

	f.now = f.now.Add(time.Second)
	failed, err := f.payFor(user, p, "", 1000)
	exclusiveOK(t, err)
	p.Price = 1200
	_, err = s.SaveProduct(p, false, "platform")
	exclusiveOK(t, err)
	f.arrive(failed)
	exclusiveOK(t, s.SettlePurchases())
	f.wallet(user, 1000, 0)

	// Simulate a restart after crediting the difference but before ordering.
	// The old database records the two separate purchases in whole seconds.
	f.now = f.now.Add(time.Second)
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

		// The product of this one changes after the payment was opened.
		other := f.user("changed", "")
		f.fund(other, 28000, 0)
		f.readyCard("changed", "plus")
		p := f.plus(28000)
		o = f.buy(other, p, "")
		changed := f.product(Product{Name: "changed", Effect: EffectRenew, Plan: "plus", Price: 2700})
		f.now = f.now.Add(time.Minute)
		top, err = f.payFor(other, changed, o.ID, 2700)
		exclusiveOK(f.t, err)
		f.now = f.now.Add(time.Minute)
		changed.Days = 14
		_, err = f.st.SaveProduct(changed, false, "platform")
		exclusiveOK(f.t, err)
		f.arrive(top)
	}
}
