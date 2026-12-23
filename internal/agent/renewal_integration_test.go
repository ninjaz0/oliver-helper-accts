package agent_test

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// When a renewal takes over, ChatGPT restarts once. The personal login does not
// come back in between, neither then nor when the old account ends.
func TestRenewalRestartsDesktopOnce(t *testing.T) {
	g, _ := newExclusiveGateway(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	stock := func(name string) string {
		t.Helper()
		id, err := g.db.CreateExclusive(store.ExclusiveInput{Email: name + "@example.test", Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP"}, "platform")
		must(err)
		must(g.db.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{Email: name + "@example.test", PlanType: "pro", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: time.Now().Add(72 * time.Hour).Unix(),
			Bundle: vault.TokenBundle{AccessToken: "at-" + name, RefreshToken: "secret-" + name, ChatGPTAccountID: id}, SourceKind: "login", Actor: "platform"}))
		return id
	}
	buy := func(effect, parent string) store.Order {
		t.Helper()
		product, err := g.db.SaveProduct(store.Product{Name: effect, Effect: effect, Plan: "pro", Price: 100, Listed: true, AllowQueue: true, RebateBP: -1}, false, "platform")
		must(err)
		o, err := g.db.PlaceOrder(g.tenant, store.OrderRequest{ProductID: product, Price: 100, ParentID: parent, Idem: effect})
		must(err)
		return o
	}
	_, err := g.db.AdjustWallet(g.tenant, 1000, 0, "test", "fund", "platform")
	must(err)
	// 20 minutes of the first term are left.
	const term = 28 * 24 * time.Hour
	g.offset.Store(int64(20*time.Minute - term))
	first := stock("first")
	o := buy(store.EffectExclusive, "")
	g.offset.Store(0)

	g.app.running.Store(true)
	restarted := func(times int32) {
		t.Helper()
		for until := time.Now().Add(5 * time.Second); g.app.opens.Load() != times || !g.app.running.Load(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(until) {
				t.Fatalf("quit %d and opened %d times, want %d", g.app.quits.Load(), g.app.opens.Load(), times)
			}
		}
		if g.app.quits.Load() != times {
			t.Fatalf("quit %d times, want %d", g.app.quits.Load(), times)
		}
	}
	g.signIn(t, first)
	g.wait(t, first, "first")
	g.waitAck(t, first)
	restarted(1)

	second := stock("second")
	buy(store.EffectRenew, o.ID)
	g.offset.Store(int64(10*time.Minute + time.Second))
	must(g.db.DispatchShop())
	g.wait(t, second, "second")
	g.waitAck(t, second)
	restarted(2)

	g.offset.Store(int64(21 * time.Minute))
	must(g.sched.ExpireGrants())
	_, err = g.db.EndDeviceLogins()
	must(err)
	g.core.TriggerGrantsRefresh()
	time.Sleep(700 * time.Millisecond) // longer than the app needs to restart
	g.wait(t, second, "second")
	restarted(2)
}
