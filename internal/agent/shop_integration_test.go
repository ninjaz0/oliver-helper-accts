package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/server"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/zpay"
)

// testPay is a provider where nobody has paid yet.
type testPay struct {
	mu   sync.Mutex
	paid map[string]zpay.Payment
	made map[string]int64 // got a code: known, and not paid
}

func (p *testPay) Form(no, _ string, _ int64) (string, map[string]string) {
	return "https://pay.test/submit", map[string]string{"no": no}
}
func (p *testPay) Verify(url.Values) (zpay.Payment, error) {
	return zpay.Payment{}, zpay.ErrSignature
}
func (p *testPay) Code(_ context.Context, no, _ string, amount int64, _ string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.made[no] = amount
	return "https://qr.alipay.com/" + no, nil
}
func (p *testPay) Refund(context.Context, string, int64) error { return zpay.ErrRefused }
func (p *testPay) Query(_ context.Context, no string) (zpay.Payment, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.paid[no]; ok {
		return v, nil
	}
	if n, ok := p.made[no]; ok {
		return zpay.Payment{No: no, Amount: n}, nil
	}
	return zpay.Payment{}, zpay.ErrUnknown
}
func (p *testPay) pay(no string, amount int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paid[no] = zpay.Payment{No: no, TradeNo: "Z" + no, Amount: amount, Paid: true}
}

type shopGateway struct {
	*exclusiveGateway
	t       *testing.T
	pay     *testPay
	product string
	password,
	invite string
}

func newShopGateway(t *testing.T) *shopGateway {
	g := &shopGateway{t: t, pay: &testPay{paid: map[string]zpay.Payment{}, made: map[string]int64{}}, password: "password-managed-1"}
	gatewayConfig = func(c *server.Config) { c.Payments = g.pay }
	defer func() { gatewayConfig = nil }()
	g.exclusiveGateway, _ = newIdleGateway(t)
	set, err := g.db.ShopSettings()
	g.ok(err)
	set.ClientShop = store.ClientShopOn
	g.ok(g.db.SaveShopSettings(set, "platform"))
	g.product, err = g.db.SaveProduct(store.Product{Name: "人工", Effect: store.EffectManual, Price: 5000, Listed: true, RebateBP: -1}, false, "platform")
	g.ok(err)
	g.invite, err = g.db.CreateInvite(store.InviteInput{Note: "x"}, "platform")
	g.ok(err)
	g.run(t)
	return g
}

func (g *shopGateway) ok(err error) {
	g.t.Helper()
	if err != nil {
		g.t.Fatal(err)
	}
}

func (g *shopGateway) login() {
	g.t.Helper()
	g.call(g.t, "login", `{"username":"demo","password":"password-managed-1"}`)
}

func (g *shopGateway) fund(cash int64) {
	g.t.Helper()
	_, err := g.db.AdjustWallet(g.tenant, cash, 0, "test", store.NewSecret(), "platform")
	g.ok(err)
}

func (g *shopGateway) shop(method string, params any) agent.ShopReply {
	g.t.Helper()
	raw, _ := json.Marshal(params)
	v, err := g.core.Call(g.ctx, method, raw)
	g.ok(err)
	return *v.(*agent.ShopReply)
}

func (g *shopGateway) buy(more map[string]any) agent.ShopReply {
	g.t.Helper()
	p := map[string]any{"buy": map[string]any{"productId": g.product, "price": 5000, "seen": g.seen()}}
	for k, v := range more {
		p[k] = v
	}
	return g.shop("shop_buy", p)
}

// seen is what the window goes by after it has read the shop.
func (g *shopGateway) seen() store.SeenShop {
	g.t.Helper()
	v, err := g.db.Shop(g.tenant)
	g.ok(err)
	return store.SeenShop{After: v.LastOrder, Version: v.Products[0].Version}
}

// books checks what is left on the server, and that no money is missing.
func (g *shopGateway) books(orders int, cash int64) {
	g.t.Helper()
	list, _, err := g.db.Orders(g.tenant, "", 0, 100)
	g.ok(err)
	w, err := g.db.Wallet(g.tenant)
	g.ok(err)
	bad, err := g.db.WalletMismatches()
	g.ok(err)
	if len(list) != orders || w.Cash != cash || len(bad) != 0 {
		g.t.Fatalf("%d orders and %d, want %d and %d (%v)", len(list), w.Cash, orders, cash, bad)
	}
}

// during runs do while f stands between the computer and the shop of the server.
func (g *shopGateway) during(f func(w http.ResponseWriter, r *http.Request, next http.Handler), do func()) {
	wrapped := func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if strings.HasPrefix(r.URL.Path, "/agent/v1/shop") || r.URL.Path == "/agent/v1/register" {
			f(w, r, next)
			return
		}
		next.ServeHTTP(w, r)
	}
	g.tamper.Store(&wrapped)
	defer g.tamper.Store(nil)
	do()
}

func cut(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

// restart ends the program and starts it again on the same files.
func (g *shopGateway) restart() {
	g.t.Helper()
	g.core.ShutdownLocal(context.Background())
	core, err := agent.NewCore(g.dir, []string{filepath.Dir(g.path)})
	g.ok(err)
	core.DesktopRunning, core.Desktop, core.HostMode = g.app.running.Load, agent.NewDesktopManager(g.app), "background"
	g.core = core
	g.run(g.t)
}

func TestShopBuysOnce(t *testing.T) {
	// What happens to the request, to its answer, and to the question afterwards.
	for _, c := range []struct {
		name                 string
		arrives, answers     bool
		status               int
		silent               int // questions that get no answer either
		restart, wantOrdered bool
	}{
		{name: "nothing lost", arrives: true, answers: true, wantOrdered: true},
		{name: "request lost"},
		{name: "answer lost", arrives: true, wantOrdered: true},
		{name: "proxy fails", status: 502},
		{name: "proxy fails afterwards", arrives: true, status: 504, wantOrdered: true},
		{name: "request lost, offline for a while", silent: 2},
		{name: "answer lost, offline for a while", arrives: true, silent: 2, wantOrdered: true},
		{name: "request lost, restarted", silent: 2, restart: true},
		{name: "answer lost, restarted", arrives: true, silent: 2, restart: true, wantOrdered: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newShopGateway(t)
			g.fund(12000)
			g.login()
			var r agent.ShopReply
			g.during(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if strings.HasSuffix(r.URL.Path, "/close") {
					cut(w)
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/orders") || c.answers {
					next.ServeHTTP(w, r)
					return
				}
				if c.arrives {
					next.ServeHTTP(httptest.NewRecorder(), r)
				}
				if c.status != 0 {
					w.WriteHeader(c.status)
					return
				}
				cut(w)
			}, func() {
				r = g.buy(nil)
				if c.answers {
					return
				}
				if !r.Checking || r.Order != nil {
					t.Fatalf("%+v", r)
				}
				for range c.silent {
					if r = g.shop("shop_get", nil); !r.Checking || r.Products == nil {
						t.Fatalf("%+v", r)
					}
					// Nothing new meanwhile, whatever a window asks for.
					if r = g.buy(nil); !r.Checking {
						t.Fatalf("%+v", r)
					}
				}
			})
			if !c.answers {
				if c.restart {
					g.restart()
				}
				if r = g.shop("shop_get", nil); r.Balance != map[bool]int64{true: 7000, false: 12000}[c.wantOrdered] {
					t.Fatalf("%+v", r)
				}
			}
			if (r.Order != nil) != c.wantOrdered || r.Ended == c.wantOrdered || r.Checking || r.Error != nil {
				t.Fatalf("%+v", r)
			}
			if c.wantOrdered {
				g.books(1, 7000)
			} else {
				g.books(0, 12000)
				if r = g.buy(map[string]any{"password": g.password}); r.Order == nil {
					t.Fatalf("%+v %+v", r, r.Error)
				}
				g.books(1, 7000)
			}
			if r = g.shop("shop_get", nil); r.Ended || r.Order != nil || r.Checking {
				t.Fatal("told twice")
			}
			if left, _ := readLive(filepath.Join(g.dir, "shop-request.json")); string(left) != "{}" {
				t.Fatalf("left behind: %s", left)
			}
		})
	}
}

func TestShopTakesThePassword(t *testing.T) {
	g := newShopGateway(t)
	g.fund(20000)
	g.login()
	if s := g.core.Snapshot(); !s.View.Shop {
		t.Fatal("no shop")
	}
	if r := g.shop("shop_get", nil); !r.Confirmed || r.Balance != 20000 || !r.CanTopup || !strings.Contains(string(r.Products), g.product) {
		t.Fatalf("%+v", r)
	}
	if r := g.buy(nil); r.Order == nil {
		t.Fatalf("%+v", r.Error)
	}
	g.restart() // forgets it
	if r := g.shop("shop_get", nil); r.Confirmed {
		t.Fatal("confirmed after a restart")
	}
	if r := g.buy(nil); r.Error == nil || r.Error.Code != "confirm_required" {
		t.Fatalf("%+v", r)
	}
	if r := g.buy(map[string]any{"password": "wrong"}); r.Error == nil || r.Error.Code != "wrong_password" || r.Confirmed {
		t.Fatalf("%+v", r)
	}
	g.books(1, 15000)
	if r := g.buy(map[string]any{"password": g.password}); r.Order == nil || !r.Confirmed {
		t.Fatalf("%+v", r.Error)
	}
	if r := g.buy(nil); r.Order == nil {
		t.Fatalf("%+v", r.Error)
	}
	// Somebody ends the confirmation elsewhere. The window has to know.
	g.ok(g.db.UpdateTenant(g.tenant, store.TenantInput{Name: "demo", Username: "demo", Password: "password-managed-2", MaxDevices: 2, MaxSharedGrants: 1, MaxLeases: 1, Status: "active", UserKind: "exclusive"}, "platform"))
	if r := g.buy(nil); r.Error == nil || r.Error.Code != "confirm_required" || r.Confirmed {
		t.Fatalf("%+v", r)
	}
	// The login of this computer is over: that is not the end of a request.
	devices, err := g.db.ListTenantActiveDevices(g.tenant)
	g.ok(err)
	_, err = g.db.RevokeDevice(devices[0], "", "", "platform")
	g.ok(err)
	if r := g.shop("shop_get", nil); r.Error == nil || r.Error.Code != "login_required" {
		t.Fatalf("%+v", r)
	}
	g.books(3, 5000)
	g.noSecrets("password-managed", "wrong")
}

// noSecrets searches everything that the program has written.
func (g *shopGateway) noSecrets(words ...string) {
	g.t.Helper()
	stateFiles(g.t, g.dir, func(path string, raw []byte) {
		for _, word := range append(words, "?k=", "proof") {
			if strings.Contains(string(raw), word) {
				g.t.Errorf("%s holds %q", path, word)
			}
		}
	})
	raw, _ := json.Marshal(g.core.Snapshot())
	diag, err := g.core.Call(g.ctx, "export_diagnostics", nil)
	g.ok(err)
	more, _ := json.Marshal(diag)
	for _, word := range append(words, "?k=") {
		if strings.Contains(string(raw)+string(more), word) {
			g.t.Errorf("snapshot or diagnostics hold %q", word)
		}
	}
}

func (g *shopGateway) topup(amount int) agent.ShopReply {
	g.t.Helper()
	return g.shop("shop_buy", map[string]any{"amount": amount})
}

func (g *shopGateway) link(no string) (string, error) {
	v, err := g.core.Call(g.ctx, "shop_payment_link", json.RawMessage(`{"no":"`+no+`"}`))
	if err != nil {
		return "", err
	}
	return v.(map[string]string)["url"], nil
}

func TestShopPaysOnPage(t *testing.T) {
	g := newShopGateway(t)
	g.login()
	a := g.topup(5000).Payment
	if a == nil || a.Path != "" || a.Status != "pending" || a.Amount != 5000 {
		t.Fatalf("%+v", a)
	}
	u, err := g.link(a.No)
	g.ok(err)
	if !strings.HasPrefix(u, g.server.URL+"/pay/"+a.No+"?k=") {
		t.Fatal("wrong link")
	}
	g.noSecrets()
	b := g.topup(4000).Payment
	if b == nil || b.No == a.No {
		t.Fatalf("%+v", b)
	}
	// An unpaid one is not listed. The window only looks again.
	if r := g.shop("shop_get", nil); len(r.Payments) != 0 || !r.Pending || len(r.Results) != 0 {
		t.Fatalf("%+v", r)
	}
	// Nobody pays for a product here, or for nothing.
	for _, bad := range []map[string]any{
		{"amount": 4000, "buy": map[string]any{"productId": g.product, "price": 5000, "seen": g.seen()}}, {}, {"amount": -1},
	} {
		raw, _ := json.Marshal(bad)
		if _, err := g.core.Call(g.ctx, "shop_buy", raw); err == nil {
			t.Fatal("asked for", bad)
		}
	}

	// The server cannot be read: no payment at all is better than an earlier one.
	g.during(func(w http.ResponseWriter, _ *http.Request, _ http.Handler) { w.WriteHeader(500) }, func() {
		r := g.shop("shop_get", nil)
		if raw, _ := json.Marshal(r); r.Error == nil || strings.Contains(string(raw), "payment") || strings.Contains(string(raw), "products") {
			t.Fatalf("%s", raw)
		}
		if r := g.shop("shop_payment", map[string]any{"no": b.No}); r.Error == nil || r.Payment != nil {
			t.Fatalf("%+v", r)
		}
		if _, err := g.link(b.No); err == nil {
			t.Fatal("a link from memory")
		}
	})

	// Both are paid while no window is open.
	g.pay.pay(b.No, 4000)
	g.pay.pay(a.No, 5000)
	g.restart()
	for _, no := range []string{a.No, b.No} {
		if r := g.shop("shop_payment", map[string]any{"no": no, "check": true}); r.Payment == nil || r.Payment.Status != "paid" {
			t.Fatalf("%+v", r.Payment)
		}
		if _, err := g.link(no); err == nil {
			t.Fatal("opened a payment that is over")
		}
	}
	for _, n := range []int{2, 1, 1} { // until the user has seen it
		r := g.shop("shop_get", nil)
		if len(r.Results) != n || len(r.Payments) != 0 || r.Balance != 9000 || r.Pending {
			t.Fatalf("%+v", r)
		}
		if n == 2 {
			_, err = g.core.Call(g.ctx, "shop_seen", json.RawMessage(`{"no":"`+b.No+`"}`))
			g.ok(err)
		} else if r.Results[0].No != a.No {
			t.Fatal("money without a word")
		}
	}
	g.books(0, 9000)
	// It takes another click to buy. Nothing is ordered by itself.
	if r := g.buy(map[string]any{"password": g.password}); r.Order == nil {
		t.Fatalf("%+v", r.Error)
	}
	g.books(1, 4000)
}

func TestShopWatchesPaymentWithoutAnswer(t *testing.T) {
	g := newShopGateway(t)
	g.login()
	lost := func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == http.MethodGet {
			next.ServeHTTP(w, r)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/close") {
			next.ServeHTTP(httptest.NewRecorder(), r)
		}
		cut(w)
	}
	g.during(lost, func() {
		r := g.topup(4000)
		if !r.Checking || r.Payment != nil {
			t.Fatalf("%+v", r)
		}
		for range 2 {
			if r = g.shop("shop_get", nil); !r.Checking || r.Products == nil || r.Pending {
				t.Fatalf("%+v", r)
			}
		}
	})
	// It is known now, but the page cannot be read: still nothing to buy from.
	g.during(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == http.MethodGet {
			cut(w)
			return
		}
		next.ServeHTTP(w, r)
	}, func() {
		if r := g.shop("shop_get", nil); r.Checking || r.Error == nil {
			t.Fatalf("%+v", r)
		}
	})
	r := g.shop("shop_get", nil)
	if r.Checking || r.Ended || !r.Pending || len(r.Payments) != 0 {
		t.Fatalf("%+v", r)
	}
}

// Another computer or the website buys the same while the window is open.
func TestShopDoesNotBuyWhatWasJustBought(t *testing.T) {
	g := newShopGateway(t)
	g.fund(20000)
	g.login()
	seen := g.seen()
	elsewhere := func() {
		_, err := g.db.PlaceOrder(g.tenant, store.OrderRequest{ProductID: g.product, Price: 5000, Idem: store.NewSecret()})
		g.ok(err)
	}
	elsewhere()
	buy := map[string]any{"buy": map[string]any{"productId": g.product, "price": 5000, "seen": seen}}
	if r := g.shop("shop_buy", buy); r.Error == nil || r.Error.Code != "already_bought" {
		t.Fatalf("%+v", r)
	}
	g.books(1, 15000)
	if r := g.buy(nil); r.Order == nil {
		t.Fatalf("%+v", r.Error)
	}
	g.books(2, 10000)
	if _, err := g.core.Call(g.ctx, "shop_buy", json.RawMessage(`{"buy":{"productId":"`+g.product+`","price":5000}}`)); err == nil {
		t.Fatal("bought without saying what was seen")
	}
}

// Whoever signs in next is not asked about the purchase of somebody else, and it
// is still there when that user is back.
func TestShopKeepsUsersApart(t *testing.T) {
	g := newShopGateway(t)
	g.fund(5000)
	_, err := g.db.CreateTenant(store.TenantInput{Name: "other", Username: "other", Password: "password-other-1", MaxDevices: 2}, "platform")
	g.ok(err)
	g.login()
	g.during(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if strings.HasSuffix(r.URL.Path, "/orders") {
			next.ServeHTTP(httptest.NewRecorder(), r)
		}
		cut(w)
	}, func() {
		if r := g.buy(nil); !r.Checking {
			t.Fatalf("%+v", r)
		}
	})
	g.call(t, "logout", `{}`)
	g.call(t, "login", `{"username":"other","password":"password-other-1"}`)
	if r := g.shop("shop_get", nil); r.Order != nil || r.Ended || r.Checking || r.Balance != 0 {
		t.Fatalf("%+v", r)
	}
	g.call(t, "logout", `{}`)
	g.login() // as a new device
	if r := g.shop("shop_get", nil); r.Order == nil {
		t.Fatalf("%+v", r)
	}
	g.books(1, 0)
}

func TestRegisterOnThisComputer(t *testing.T) {
	for _, lost := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(lost, " answers lost"), func(t *testing.T) {
			g := newShopGateway(t)
			left := lost
			open, err := g.core.Call(g.ctx, "can_register", nil)
			g.ok(err)
			if !open.(map[string]bool)["open"] {
				t.Fatal("closed")
			}
			in := `{"username":"Newbie","password":"a decent secret","invite":"https://accts.test/#invite=` + g.invite + `"}`
			g.during(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if left--; left >= 0 {
					next.ServeHTTP(httptest.NewRecorder(), r)
					cut(w)
					return
				}
				next.ServeHTTP(w, r)
			}, func() {
				_, err = g.core.Call(g.ctx, "register", json.RawMessage(in))
				if lost == 2 {
					if err == nil {
						t.Fatal("nobody heard the answer")
					}
					_, err = g.core.Call(g.ctx, "register", json.RawMessage(in)) // the user tries again
				}
				g.ok(err)
			})
			s := g.core.Snapshot()
			if !s.Enrolled || s.Config.Username != "newbie" || !s.View.Shop {
				t.Fatalf("%+v", s.Config)
			}
			devices, err := g.db.ListTenantActiveDevices(s.Config.TenantID)
			g.ok(err)
			if len(devices) != 1 {
				t.Fatal("devices", devices)
			}
			if r := g.shop("shop_get", nil); !r.Confirmed || r.Error != nil {
				t.Fatalf("%+v", r)
			}
			if _, err = g.core.Call(g.ctx, "register", json.RawMessage(in)); err == nil {
				t.Fatal("registered while signed in")
			}
			g.noSecrets("a decent secret", g.invite)
		})
	}
	g := newShopGateway(t)
	for in, want := range map[string]string{
		`{"username":"x1","password":"a decent secret","invite":""}`:                   "邀请码",
		`{"username":"x1","password":"a decent secret","invite":"wrong"}`:              "邀请码",
		`{"username":"demo","password":"a decent secret","invite":"` + g.invite + `"}`: "占用",
		`{"username":"x1","password":"short","invite":"` + g.invite + `"}`:             "密码",
	} {
		if _, err := g.core.Call(g.ctx, "register", json.RawMessage(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Error(in, err)
		}
	}
}

func TestLoginSolvesChallenge(t *testing.T) {
	g := newShopGateway(t)
	for i := range 20 {
		_, err := g.db.AdmitLogin("demo", fmt.Sprint("198.18.0.", i), false)
		g.ok(err)
	}
	start := time.Now()
	g.login()
	if !g.core.Snapshot().Enrolled {
		t.Fatal("not signed in")
	}
	t.Log(time.Since(start))
}

func TestNewUserHasNothingToHost(t *testing.T) {
	g := newShopGateway(t)
	g.call(t, "register", `{"username":"newbie","password":"a decent secret","invite":"`+g.invite+`"}`)
	v := g.core.Snapshot().View
	if !v.Shop || len(v.PrimaryActions) != 0 || v.Lifecycle.StatusLine != "" {
		t.Fatalf("%+v %q", v.PrimaryActions, v.Lifecycle.StatusLine)
	}
}

func TestShopRemembersWhatItChecks(t *testing.T) {
	g := newShopGateway(t)
	g.login()
	check := func(r agent.ShopReply) {
		t.Helper()
		data, err := json.Marshal(r)
		g.ok(err)
		if !strings.Contains(string(data), `"topupOnly":true`) {
			t.Fatal("top-up reported as a purchase")
		}
	}
	g.during(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		cut(w)
	}, func() {
		r := g.shop("shop_buy", map[string]any{"amount": 900})
		if !r.Checking {
			t.Fatalf("%+v", r)
		}
		check(g.shop("shop_get", nil))
	})
	g.restart()
	r := g.shop("shop_get", nil)
	if !r.Ended {
		t.Fatalf("%+v", r)
	}
	check(r)
	g.books(0, 0)
}

// A payment of the website is not announced here, but the balance counts.
func TestShopIsSilentAboutOtherPayments(t *testing.T) {
	g := newShopGateway(t)
	g.login()
	v, err := g.db.Checkout(store.Buyer{Tenant: g.tenant}, zpay.Provider, store.Checkout{Idem: store.NewSecret()[:32], Amount: 900})
	g.ok(err)
	if r := g.shop("shop_get", nil); r.Pending {
		t.Fatal("waits for a payment of the website")
	}
	g.pay.pay(v.Topup.No, 900)
	g.shop("shop_payment", map[string]any{"no": v.Topup.No, "check": true})
	if r := g.shop("shop_get", nil); len(r.Results) != 0 || r.Balance != 900 {
		t.Fatalf("%+v", r)
	}
}

// Whatever is edited on a product counts, also if its price stays.
func TestShopRefusesAnEditedProduct(t *testing.T) {
	g := newShopGateway(t)
	g.fund(5000)
	g.login()
	buy := map[string]any{"buy": map[string]any{"productId": g.product, "price": 5000, "seen": g.seen()}}
	list, err := g.db.Products(true)
	g.ok(err)
	p := list[0]
	p.Name = "另一项服务"
	_, err = g.db.SaveProduct(p, false, "platform")
	g.ok(err)
	if r := g.shop("shop_buy", buy); r.Error == nil || r.Error.Code != "product_changed" {
		t.Fatalf("%+v", r)
	}
	g.books(0, 5000)
}

func TestShopShowsCode(t *testing.T) {
	g := newShopGateway(t)
	g.login()
	if g.shop("shop_get", nil).Codes {
		t.Fatal("offered while switched off")
	}
	set, err := g.db.ShopSettings()
	g.ok(err)
	set.ClientCodes = true
	g.ok(g.db.SaveShopSettings(set, "platform"))
	if !g.shop("shop_get", nil).Codes {
		t.Fatal("not offered")
	}
	// Nothing was made here before: then it is known that nothing was paid.
	g.during(func(w http.ResponseWriter, _ *http.Request, _ http.Handler) { cut(w) }, func() { g.topup(4000) })
	if r := g.shop("shop_get", nil); !r.Ended || !r.TopupOnly || r.Others || r.Again {
		t.Fatalf("%+v", r)
	}
	ask := func(instead string) agent.ShopReply {
		t.Helper()
		return g.shop("shop_buy", map[string]any{"amount": 5000, "way": "code", "instead": instead})
	}
	a := ask("").Payment
	if a == nil || a.Code != "https://qr.alipay.com/"+a.No || a.CodeSeconds < 170 || a.Path != "" {
		t.Fatalf("%+v", a)
	}
	if _, err := g.link(a.No); err == nil {
		t.Fatal("a page beside the code")
	}
	if p := g.shop("shop_payment", map[string]any{"no": a.No}).Payment; p.Code != "" || p.Status != "pending" {
		t.Fatalf("%+v", p)
	}
	g.noSecrets("qr.alipay.com")

	// The answer is lost: the window learns nothing, asks again and gets the same.
	g.during(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		next.ServeHTTP(httptest.NewRecorder(), r)
		cut(w)
	}, func() {
		if r := ask(""); !r.Checking || !r.TopupOnly || r.Payment != nil {
			t.Fatalf("%+v", r)
		}
	})
	g.noSecrets("qr.alipay.com")
	if r := g.shop("shop_get", nil); r.Checking || !r.Pending {
		t.Fatalf("%+v", r)
	}
	if b := ask("").Payment; b.No != a.No || b.Code != a.Code {
		t.Fatalf("%+v", b)
	}

	// A request for another code never arrives. That says nothing about the first.
	g.during(func(w http.ResponseWriter, _ *http.Request, _ http.Handler) { cut(w) }, func() {
		if r := ask(a.No); !r.Checking {
			t.Fatalf("%+v", r)
		}
	})
	if r := g.shop("shop_get", nil); !r.Ended || !r.TopupOnly || !r.Others || !r.Again {
		t.Fatalf("%+v", r)
	}

	// Paid, but nobody has said so when the next code is wanted, after a restart.
	g.restart()
	g.pay.pay(a.No, 5000)
	if b := ask(a.No).Payment; b == nil || b.No != a.No {
		t.Fatalf("%+v", b)
	}
	if r := g.shop("shop_payment", map[string]any{"no": a.No, "check": true}); r.Payment.Status != "paid" {
		t.Fatalf("%+v", r.Payment)
	}
	if b := ask(a.No).Payment; b.No != a.No || b.Status != "paid" || b.Code != "" {
		t.Fatalf("%+v", b)
	}
	g.books(0, 5000)
	if r := g.shop("shop_get", nil); len(r.Results) != 1 || r.Balance != 5000 {
		t.Fatalf("%+v", r)
	}
	g.noSecrets("qr.alipay.com")
}
