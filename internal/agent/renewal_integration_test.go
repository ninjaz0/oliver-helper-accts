package agent_test

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// renewalShop sells one account whose service ends in 20 minutes.
type renewalShop struct {
	*exclusiveGateway
	t *testing.T
}

func (g *renewalShop) must(err error) {
	g.t.Helper()
	if err != nil {
		g.t.Fatal(err)
	}
}

func (g *renewalShop) stock(name string) string {
	g.t.Helper()
	id, err := g.db.CreateExclusive(store.ExclusiveInput{Email: name + "@example.test", Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP"}, "platform")
	g.must(err)
	g.must(g.db.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: name + "@example.test", PlanType: "pro", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: time.Now().Add(72 * time.Hour).Unix(),
		Bundle: vault.TokenBundle{AccessToken: "at-" + name, RefreshToken: "secret-" + name, ChatGPTAccountID: id}, SourceKind: "login", Actor: "platform"}))
	return id
}

func (g *renewalShop) buy(effect, parent string) store.Order {
	g.t.Helper()
	product, err := g.db.SaveProduct(store.Product{Name: effect, Effect: effect, Plan: "pro", Price: 100, Listed: true, AllowQueue: true, RebateBP: -1}, false, "platform")
	g.must(err)
	o, err := g.db.PlaceOrder(g.tenant, store.OrderRequest{ProductID: product, Price: 100, ParentID: parent, Idem: effect})
	g.must(err)
	return o
}

func (g *renewalShop) restarted(times int32) {
	g.t.Helper()
	for until := time.Now().Add(5 * time.Second); g.app.opens.Load() != times || !g.app.running.Load(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			g.t.Fatalf("quit %d and opened %d times, want %d", g.app.quits.Load(), g.app.opens.Load(), times)
		}
	}
	if g.app.quits.Load() != times {
		g.t.Fatalf("quit %d times, want %d", g.app.quits.Load(), times)
	}
}

// newRenewalShop returns with the computer on the first card.
func newRenewalShop(t *testing.T) (*renewalShop, store.Order) {
	idle, _ := newExclusiveGateway(t)
	g := &renewalShop{idle, t}
	_, err := g.db.AdjustWallet(g.tenant, 1000, 0, "test", "fund", "platform")
	g.must(err)
	g.offset.Store(int64(20*time.Minute - 28*24*time.Hour))
	first := g.stock("first")
	o := g.buy(store.EffectExclusive, "")
	g.offset.Store(0)
	g.app.running.Store(true)
	g.signIn(t, first)
	g.wait(t, first, "first")
	g.waitAck(t, first)
	g.restarted(1)
	return g, o
}

// When a renewal takes over, ChatGPT restarts once. The personal login does not
// come back in between, neither then nor when the old account ends.
func TestRenewalRestartsDesktopOnce(t *testing.T) {
	g, o := newRenewalShop(t)
	second := g.stock("second")
	g.buy(store.EffectRenew, o.ID)
	g.offset.Store(int64(10*time.Minute + time.Second))
	g.must(g.db.DispatchShop())
	g.wait(t, second, "second")
	g.waitAck(t, second)
	g.restarted(2)

	g.offset.Store(int64(21 * time.Minute))
	g.must(g.sched.ExpireGrants())
	_, err := g.db.EndDeviceLogins()
	g.must(err)
	g.core.TriggerGrantsRefresh()
	time.Sleep(700 * time.Millisecond) // longer than the app needs to restart
	g.wait(t, second, "second")
	g.restarted(2)
}

// A computer that lost its card to a deletion goes on with the next one by
// itself. One that its user stopped meanwhile does not.
func TestComputerGoesOnAfterADeletion(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(map[bool]string{false: "goes on", true: "stopped"}[stopped], func(t *testing.T) {
			g, o := newRenewalShop(t)
			p, err := g.db.PreviewAccountDeletion(o.CardID)
			g.must(err)
			post := cleanupAdmin(t, g.server)
			post("/api/accounts/"+o.CardID+"/deletion", `{"impactVersion":"`+p.ImpactVersion+`","revokeUpstream":false,"orderAction":"reissue"}`)
			g.wait(t, "", "personal")
			if stopped {
				g.call(t, "set_hosting_intent", `{"intent":"stopped"}`)
			}
			second := g.stock("second")
			g.must(g.db.DispatchShop())
			for range 5 {
				g.core.TriggerGrantsRefresh()
				time.Sleep(100 * time.Millisecond)
			}
			if stopped {
				g.wait(t, "", "personal")
			} else {
				g.wait(t, second, "second")
			}
		})
	}
}
