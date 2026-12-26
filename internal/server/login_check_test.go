package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (f *loginFixture) names(email, plan string) {
	s := fmt.Sprintf(`{"plan_type":%q,"email":%q,"account_id":"ws-one","rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":10},"secondary_window":{"limit_window_seconds":604800,"used_percent":5}}}`, plan, email)
	f.usage.Store(&s)
}

// unchecked is what the administrator sees of the only sign-in.
func (f *loginFixture) unchecked() bool {
	f.t.Helper()
	if err := f.store.CreateSession(f.sessionHash("later"), "platform", "", time.Hour); err != nil {
		f.t.Fatal(err)
	}
	card := exclusiveRequest(f.t, f.gatewayFixture, "GET", "/api/state", "later", nil, 200)["exclusiveAccounts"].([]any)[0].(map[string]any)
	return card["logins"].([]any)[0].(map[string]any)["unchecked"] == true
}

// A customer who signs in notices nothing of the look that the server takes,
// whatever comes of it.
func TestUploadedLoginIsLookedAtLater(t *testing.T) {
	f := newLoginFixture(t)
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f.store.SetClock(func() time.Time { return now })
	id := f.sell("plus")
	f.only()
	good := *f.usage.Load()
	works := func() {
		t.Helper()
		if card := f.only(); card["login"] != "device" || card["status"] != "assigned" || card["isCurrent"] != true {
			t.Fatal(card)
		}
	}

	down := "OpenAI is out of reach"
	f.usage.Store(&down)
	flow := f.agentCall("exclusive/login/start", map[string]any{"id": id}, 200)["flow"]
	if r := f.agentCall("exclusive/login/result", map[string]any{"id": id, "flow": flow, "version": 1, "accessToken": f.token("plus", 240*time.Hour), "refreshToken": "device-rt-1"}, 200); r["ok"] != true {
		t.Fatal(r)
	}
	if works(); f.reads.Load() != 0 || !f.unchecked() {
		t.Fatal("the sign-in waited for OpenAI")
	}
	for i, usage := range []string{down, good, ""} {
		if usage != "" {
			f.usage.Store(&usage)
		} else {
			f.names("two@example.test", "plus")
		}
		f.coord.CheckOwnLogins(t.Context())
		if works(); f.reads.Load() != int32(i+1) || !f.unchecked() {
			t.Fatal(i, f.reads.Load())
		}
		f.coord.CheckOwnLogins(t.Context())
		if f.reads.Load() != int32(i+1) {
			t.Fatal("asked again at once")
		}
		now = now.Add(time.Hour)
	}
	f.names("One@example.test", "plus")
	f.coord.CheckOwnLogins(t.Context())
	if works(); f.unchecked() {
		t.Fatal("still waits")
	}
	n := f.reads.Load()
	now = now.Add(24 * time.Hour)
	f.coord.CheckOwnLogins(t.Context())
	if f.reads.Load() != n {
		t.Fatal("looked at it for no reason")
	}

	f.agentCall("exclusive/login/tokens", map[string]any{"id": id, "version": 2, "accessToken": f.token("plus", 240*time.Hour), "refreshToken": "device-rt-2"}, 200)
	if works(); !f.unchecked() {
		t.Fatal("a renewed one counts at once")
	}
	f.coord.CheckOwnLogins(t.Context())
	if works(); f.unchecked() || f.reads.Load() != n+1 {
		t.Fatal(f.reads.Load())
	}
}

// The switch replaces a card that the server itself found to be gone.
func TestReplacementNeedsTheServersOwnWord(t *testing.T) {
	for _, tc := range []struct {
		name, email string
		looked      bool
		want        string
	}{
		{"seen before", "one@example.test", true, store.OrderActive},
		{"named now", "one@example.test", false, store.OrderActive},
		{"names nobody", "", false, store.OrderAftersale},
		{"names somebody else", "two@example.test", false, store.OrderActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, id := shopWithCards(t)
			flow := f.agentCall("exclusive/login/start", map[string]any{"id": id}, 200)["flow"]
			f.agentCall("exclusive/login/result", map[string]any{"id": id, "flow": flow, "version": 1, "accessToken": f.token("plus", 240*time.Hour), "refreshToken": "device-rt-1"}, 200)
			if tc.looked {
				f.names("one@example.test", "plus")
				f.coord.CheckOwnLogins(t.Context())
			}
			f.names(tc.email, "free")
			if err := f.coord.VerifyOwnPlan(t.Context(), id, f.device.ID); err != nil {
				t.Fatal(err)
			}
			orders, _, err := f.store.Orders("", "", 0, 10)
			if err != nil || orders[0].Status != tc.want {
				t.Fatal(orders[0].Status, err)
			}
			if kept := orders[0].CardID == id; kept != (tc.email != "one@example.test") {
				t.Fatal("card", orders[0].CardID)
			}
		})
	}
}

// shopWithCards has a customer with an order, two cards in stock, and the switch on.
func shopWithCards(t *testing.T) (f *loginFixture, order, card string) {
	f = newLoginFixture(t)
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"one", "two", "three"} {
		exclusiveRequest(t, f.gatewayFixture, "POST", "/api/admin/exclusive", "admin-session", map[string]any{"line": n + "@example.test----test-only-pass----JBSWY3DPEHPK3PXP", "plan": "plus"}, 201)
	}
	set, err := f.store.ShopSettings()
	if err == nil {
		set.AutoReissue, set.AutoReissueDaily = true, 5
		err = f.store.SaveShopSettings(set, "platform")
	}
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.store.SaveProduct(store.Product{Name: "Plus", Price: 1000, Effect: "exclusive", Plan: "plus", RebateBP: -1, Listed: true}, false, "platform")
	if err == nil {
		_, err = f.store.AdjustWallet(f.device.TenantID, 1000, 0, "x", "x1", "platform")
	}
	if err != nil {
		t.Fatal(err)
	}
	o, err := f.store.PlaceOrder(f.device.TenantID, store.OrderRequest{ProductID: p, Price: 1000, Idem: "o1"})
	if err != nil || o.CardID == "" {
		t.Fatal(o, err)
	}
	f.only()
	return f, o.ID, o.CardID
}

// A computer's own word replaces the first card once and nothing after that.
func TestReportedFaultReplacesOneCard(t *testing.T) {
	f, order, id := shopWithCards(t)
	fail := func(card, fault string) map[string]any {
		t.Helper()
		flow := f.agentCall("exclusive/login/start", map[string]any{"id": card}, 200)["flow"]
		return f.agentCall("exclusive/login/result", map[string]any{"id": card, "flow": flow, "fault": fault}, 200)
	}
	r := fail(id, "password")
	next, _ := r["newId"].(string)
	if r["outcome"] != "replaced" || next == "" {
		t.Fatal(r)
	}
	if r = fail(next, "blocked"); r["outcome"] != "manual" || r["newId"] != "" {
		t.Fatal(r)
	}
	orders, _, _ := f.store.Orders("", "", 0, 10)
	if len(orders) != 1 || orders[0].ID != order || orders[0].Status != store.OrderAftersale || orders[0].CardID != next || f.reads.Load() != 0 {
		t.Fatalf("%+v", orders[0])
	}
}
