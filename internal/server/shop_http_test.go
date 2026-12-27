package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
	"github.com/ninjaz0/oliver-helper-accts/internal/zpay"
)

// fakePay plays the provider. A notice is valid when its sign field is "ok".
type fakePay struct {
	mu     sync.Mutex
	paid   map[string]zpay.Payment
	down   bool
	refund error
	asked  int
	noCode error
	coded  []string         // numbers it was asked to make a code for
	made   map[string]int64 // those that got one: known, and not paid
	onCode func(no string)
	hang   bool // no code, and no answer either
}

func (p *fakePay) Code(ctx context.Context, no, _ string, amount int64, _ string) (string, error) {
	p.mu.Lock()
	p.coded = append(p.coded, no)
	on := p.onCode
	p.mu.Unlock()
	if on != nil {
		on(no)
	}
	p.mu.Lock()
	err := p.noCode
	p.mu.Unlock()
	if p.hang {
		<-ctx.Done()
	}
	if ctx.Err() != nil {
		return "", zpay.ErrUnclear
	}
	if err == nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.made == nil {
			p.made = map[string]int64{}
		}
		p.made[no] = amount
	}
	return "https://qr.alipay.com/" + no, err
}

func (p *fakePay) Form(no, title string, amount int64) (string, map[string]string) {
	return "https://pay.test/submit.php", map[string]string{"out_trade_no": no, "name": title}
}

func (p *fakePay) Verify(q url.Values) (zpay.Payment, error) {
	if q.Get("sign") != "ok" {
		return zpay.Payment{}, zpay.ErrSignature
	}
	n, err := zpay.ParseYuan(q.Get("money"))
	return zpay.Payment{No: q.Get("out_trade_no"), TradeNo: q.Get("trade_no"), Amount: n, Paid: true}, err
}

func (p *fakePay) Query(ctx context.Context, no string) (zpay.Payment, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked++
	if p.down || ctx.Err() != nil {
		return zpay.Payment{}, zpay.ErrUnclear
	}
	if v, ok := p.paid[no]; ok {
		return v, nil
	}
	if n, ok := p.made[no]; ok {
		return zpay.Payment{No: no, Amount: n}, nil
	}
	return zpay.Payment{}, zpay.ErrUnknown
}

func (p *fakePay) Refund(context.Context, string, int64) error { return p.refund }

type shopServer struct {
	*authFixture
	pay        *fakePay
	user, boss *browser
	id         string
}

func newShopServer(t *testing.T) *shopServer {
	f := &shopServer{authFixture: newAuthFixture(t), pay: &fakePay{paid: map[string]zpay.Payment{}}}
	f.Server.pay = f.pay
	f.id = f.authFixture.user(t, "alice", false)
	f.user, f.boss = f.at(t, "198.51.100.7"), f.at(t, "198.51.100.9")
	f.user.login("alice", "right-password", 200)
	f.boss.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	return f
}

func (f *shopServer) topup(t *testing.T, amount int64) string {
	t.Helper()
	out := f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": amount, "idem": store.NewID("i")}, 200)
	return out["topup"].(map[string]any)["no"].(string)
}

func (f *shopServer) notice(no, trade, money, sign string, status int) string {
	q := url.Values{"out_trade_no": {no}, "trade_no": {trade}, "money": {money}, "sign": {sign}}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, httptest.NewRequest("GET", "/api/payments/zpay/notify?"+q.Encode(), nil))
	if w.Code != status {
		f.user.t.Helper()
		f.user.t.Fatalf("notice: %d, want %d", w.Code, status)
	}
	return w.Body.String()
}

func (f *shopServer) cash(t *testing.T, want float64) {
	t.Helper()
	if w := f.user.do("GET", "/api/wallet", nil, 200)["wallet"].(map[string]any); w["cash"] != want {
		t.Fatalf("balance %v, want %v", w["cash"], want)
	}
}

func TestTopupNotice(t *testing.T) {
	f := newShopServer(t)
	no := f.topup(t, 5000)
	pay := func(trade string, amount int64) {
		f.pay.paid[no] = zpay.Payment{No: no, TradeNo: trade, Amount: amount, Paid: true}
	}
	f.notice(no, "Z1", "50.00", "forged", 400)
	f.notice(no, "Z1", "50.00", "ok", 503) // the provider knows no such payment
	pay("Z1", 5000)
	f.notice(no, "Z1", "5000.00", "ok", 503)
	f.notice(no, "Z9", "50.00", "ok", 503)
	f.cash(t, 0)
	if got := f.notice(no, "Z1", "50.00", "ok", 200); got != "success" {
		t.Fatal(got)
	}
	f.pay.down = true // a repeated notice needs no second question
	if got := f.notice(no, "Z1", "50.00", "ok", 200); got != "success" {
		t.Fatal(got)
	}
	f.pay.down = false
	f.cash(t, 5000)

	// Numbers of another format are not ours.
	f.notice("123456789012345678", "Z2", "50.00", "ok", 404)
	f.notice("86"+strings.Repeat("0", 21), "Z3", "50.00", "ok", 404)
	f.cash(t, 5000)

	// A payment of another amount is kept for the administrator.
	no = f.topup(t, 5000)
	pay("Z4", 100)
	f.notice(no, "Z4", "1.00", "ok", 409)
	f.cash(t, 5000)
	list := f.boss.do("GET", "/api/admin/shop/topups?attention=1", nil, 200)["topups"].([]any)
	if len(list) != 1 || !strings.Contains(list[0].(map[string]any)["problem"].(string), "1.00") {
		t.Fatal(list)
	}

	// Maintenance turns notices away. They are asked about afterwards.
	no = f.topup(t, 700)
	pay("Z5", 700)
	settings := map[string]any{"paused": true, "rebateBp": 1000, "rebateDays": 7, "topupMin": 100, "topupMax": 200000}
	f.boss.do("PUT", "/api/admin/shop/settings", settings, 200)
	f.notice(no, "Z5", "7.00", "ok", 503)
	f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": 500, "idem": "p"}, 409)
	settings["paused"] = false
	f.boss.do("PUT", "/api/admin/shop/settings", settings, 200)
	f.checkTopups(t.Context())
	f.cash(t, 5700)
}

func TestTopupWithoutAnyNotice(t *testing.T) {
	f := newShopServer(t)
	no := f.topup(t, 5000)
	path := "/api/wallet/topups/" + no
	f.user.do("POST", path+"/check", nil, 200)
	f.user.do("POST", path+"/check", nil, 200) // too soon to ask again
	if f.pay.asked != 1 {
		t.Fatal(f.pay.asked)
	}
	f.pay.paid[no] = zpay.Payment{No: no, TradeNo: "Z1", Amount: 5000, Paid: true}
	f.pay.down = true
	f.now = f.now.Add(time.Minute)
	f.checkTopups(t.Context())
	f.cash(t, 0)
	f.pay.down = false
	f.now = f.now.Add(2 * time.Minute)
	f.checkTopups(t.Context())
	f.checkTopups(t.Context())
	f.cash(t, 5000)

	other := f.at(t, "198.51.100.33")
	f.authFixture.user(t, "mallory", false)
	other.login("mallory", "right-password", 200)
	other.do("GET", path, nil, 404)
	other.do("POST", path+"/check", nil, 404)

	// The next day the record is compared once more.
	f.pay.paid[no] = zpay.Payment{No: no, TradeNo: "Z1", Amount: 4000, Paid: true}
	f.now = f.now.Add(25 * time.Hour)
	f.checkTopups(t.Context())
	alerts, _ := f.store.Alerts(10)
	found := false
	for _, a := range alerts {
		found = found || a.Kind == "payment_mismatch" && a.Subject == no
	}
	if !found {
		t.Fatalf("%+v", alerts)
	}
}

func TestDirectPurchaseOverHTTP(t *testing.T) {
	f := newShopServer(t)
	id, err := f.store.SaveProduct(store.Product{Name: "人工 <服务>", Effect: store.EffectManual, Price: 5000, Listed: true, RebateBP: -1}, false, "platform")
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"amount": 5000, "idem": "d1", "buy": map[string]any{"productId": id, "parentId": "", "price": 5000}}
	out := f.user.do("POST", "/api/wallet/topups", body, 200)
	no := out["topup"].(map[string]any)["no"].(string)
	if again := f.user.do("POST", "/api/wallet/topups", body, 200); again["topup"].(map[string]any)["no"] != no {
		t.Fatal("a repeated request made a second record")
	}
	f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": 5000, "idem": "d1"}, 409)
	f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": 1, "idem": "d2", "buy": body["buy"]}, 409)

	r := httptest.NewRequest("GET", "https://accts.test/pay/"+no, nil)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.user.cookie})
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if page := w.Body.String(); !strings.Contains(page, "购买「人工 &lt;服务&gt;」") || !strings.Contains(page, "50.00") {
		t.Fatal(page)
	}

	f.pay.paid[no] = zpay.Payment{No: no, TradeNo: "Z1", Amount: 5000, Paid: true}
	for range 3 {
		if got := f.notice(no, "Z1", "50.00", "ok", 200); got != "success" {
			t.Fatal(got)
		}
	}
	top := f.user.do("GET", "/api/wallet/topups/"+no, nil, 200)
	bought := top["purchase"].(map[string]any)
	orders := f.user.do("GET", "/api/shop/orders", nil, 200)["orders"].([]any)
	if top["status"] != "paid" || bought["status"] != "placed" || len(orders) != 1 || orders[0].(map[string]any)["id"] != bought["orderId"] {
		t.Fatal(top, orders)
	}
	f.cash(t, 0)
}

func TestPayPage(t *testing.T) {
	f := newShopServer(t)
	no := f.topup(t, 1234)
	get := func(b *browser, path string) (int, http.Header, string) {
		r := httptest.NewRequest("GET", "https://accts.test"+path, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: b.cookie})
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		body, _ := io.ReadAll(w.Body)
		return w.Code, w.Header(), string(body)
	}
	code, head, body := get(f.user, "/pay/"+no)
	if code != 200 || !strings.Contains(body, `action="https://pay.test/submit.php"`) || !strings.Contains(body, no) || !strings.Contains(body, "12.34") {
		t.Fatal(code, body)
	}
	if csp := head.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action https:") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatal(csp)
	}
	if code, head, _ = get(f.user, "/pay/result"); code != 200 || !strings.Contains(head.Get("Content-Security-Policy"), "form-action 'self'") {
		t.Fatal(code, head)
	}
	if code, _, body = get(&browser{cookie: "none"}, "/pay/"+no); code != 401 || strings.Contains(body, "pay.test") {
		t.Fatal(code, body)
	}
	if code, _, _ = get(f.boss, "/pay/"+no); code != 401 {
		t.Fatal(code)
	}
	f.now = f.now.Add(31 * time.Minute)
	if _, _, body = get(f.user, "/pay/"+no); strings.Contains(body, "pay.test") {
		t.Fatal("expired record still payable")
	}
	for _, asset := range []string{"/pay.js", "/pay.css"} {
		if code, _, _ = get(f.user, asset); code != 200 {
			t.Fatal(asset, code)
		}
	}
}

func TestTopupRefundOutcomes(t *testing.T) {
	f := newShopServer(t)
	paid := func(trade string) string {
		no := f.topup(t, 1000)
		f.pay.paid[no] = zpay.Payment{No: no, TradeNo: trade, Amount: 1000, Paid: true}
		f.notice(no, trade, "10.00", "ok", 200)
		return "/api/admin/shop/topups/" + no
	}
	a, b := paid("A"), paid("B")
	why := map[string]string{"reason": "付重复了"}
	f.pay.refund = zpay.ErrRefused
	f.boss.do("POST", a+"/refund", why, 409)
	f.cash(t, 2000)
	f.pay.refund = nil
	f.boss.do("POST", a+"/refund", why, 200)
	f.cash(t, 1000)
	f.boss.do("POST", a+"/refund", why, 409)
	f.pay.refund = zpay.ErrUnclear
	if out := f.boss.do("POST", b+"/refund", why, 200); out["status"] != "refunding" {
		t.Fatal(out)
	}
	f.cash(t, 0)
	f.boss.do("POST", b+"/refund", why, 409) // never asked twice
	f.boss.do("POST", b+"/refund-result", map[string]bool{"refunded": false}, 200)
	f.cash(t, 1000)
	f.user.do("POST", b+"/refund", why, 403)
}

func TestShopOverHTTP(t *testing.T) {
	f := newShopServer(t)
	save := map[string]any{"name": "Plus 28 天", "price": 9900, "effect": "exclusive", "plan": "plus", "allowQueue": true, "listed": true, "rebateBp": -1}
	product := f.boss.do("POST", "/api/admin/shop/products", save, 200)["id"].(string)
	f.user.do("POST", "/api/admin/shop/products", save, 403)
	f.boss.do("POST", "/api/admin/shop/wallets/"+f.id+"/adjust", map[string]any{"cash": 20000, "reason": "线下收款", "idem": "1"}, 200)
	group := f.boss.do("POST", "/api/admin/shop/groups", map[string]any{"name": "老用户", "prices": map[string]int64{product: 8000}}, 200)["id"].(string)
	f.boss.do("POST", "/api/admin/shop/groups/"+group+"/members", map[string]any{"ids": []string{f.id}}, 200)

	shop := f.user.do("GET", "/api/shop", nil, 200)
	p := shop["products"].([]any)[0].(map[string]any)
	if p["price"] != 8000.0 || p["special"] != true || strings.Contains(fmt.Sprint(shop), "9900") || strings.Contains(fmt.Sprint(shop), "老用户") {
		t.Fatal(shop)
	}
	buy := map[string]any{"productId": product, "price": 9900, "idem": "a"}
	if out := f.user.do("POST", "/api/shop/orders", buy, 409); out["code"] != "price_changed" {
		t.Fatal(out)
	}
	buy["price"] = 8000
	order := f.user.do("POST", "/api/shop/orders", buy, 200)
	if order["status"] != "queued" || order["groupName"] != nil {
		t.Fatal(order)
	}
	id := order["id"].(string)
	rows := f.boss.do("GET", "/api/admin/shop/orders?status=queued", nil, 200)["orders"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["groupName"] != "老用户" {
		t.Fatal(rows)
	}

	// A saved login is all it takes to serve the queue.
	card, err := f.store.CreateExclusive(store.ExclusiveInput{Line: fakeProfile}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.SaveExclusiveLogin(card, 0, store.AccountUpsertInput{
		Email: "example@example.test", ChatGPTAccountID: "ws", ChatGPTUserID: "u", PlanType: "plus", ATExpiresAt: f.now.Add(time.Hour).Unix(), SourceKind: "login", Actor: "platform",
		Bundle: vault.TokenBundle{ChatGPTAccountID: "ws", AccessToken: "at", RefreshToken: "rt"},
	}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { f.RunShop(ctx); close(done) }()
	f.wakeShop()
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		o := f.user.do("GET", "/api/shop/orders", nil, 200)["orders"].([]any)[0].(map[string]any)
		if o["status"] == "active" {
			if o["endsAt"] != store.FormatTime(f.now.Add(28*24*time.Hour).Unix()) || o["cardEmail"] != "example@example.test" {
				t.Fatal(o)
			}
			break
		}
		if time.Now().After(until) {
			t.Fatal("not delivered", o)
		}
	}
	stop()
	<-done
	f.user.do("POST", "/api/shop/orders/"+id+"/cancel", nil, 409)
	f.now = f.now.Add(14 * 24 * time.Hour)
	f.boss.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	detail := f.boss.do("GET", "/api/admin/shop/orders/"+id, nil, 200)
	if detail["refund"].(map[string]any)["cash"] != 4000.0 {
		t.Fatal(detail)
	}
	f.boss.do("POST", "/api/admin/shop/orders/"+id+"/refund", nil, 200)
	f.user.login("alice", "right-password", 200)
	f.cash(t, 16000)
	if v := f.user.do("GET", "/api/invite", nil, 200); len(v["code"].(string)) != 10 || v["shareCode"] != v["code"] {
		t.Fatal(v)
	}
}

// Everything a user can name belongs to that user, whatever they try.
func TestShopKeepsUsersApart(t *testing.T) {
	f := newShopServer(t)
	f.authFixture.user(t, "bob", false)
	bob := f.at(t, "198.51.100.8")
	bob.login("bob", "right-password", 200)
	manual := f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": "协助", "price": 100, "effect": "manual", "listed": true, "rebateBp": -1}, 200)["id"].(string)
	renew := f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": "续期", "price": 100, "effect": "exclusive_renew", "plan": "plus", "days": 28, "listed": true, "rebateBp": -1}, 200)["id"].(string)
	for i, id := range []string{f.id, bobID(t, f)} {
		f.boss.do("POST", "/api/admin/shop/wallets/"+id+"/adjust", map[string]any{"cash": 1000, "reason": "内部原因 alice", "idem": fmt.Sprint(i)}, 200)
	}
	order := f.user.do("POST", "/api/shop/orders", map[string]any{"productId": manual, "price": 100, "idem": "a"}, 200)["id"].(string)
	no := f.topup(t, 500)

	bob.do("POST", "/api/shop/orders/"+order+"/cancel", map[string]any{}, 404)
	bob.do("POST", "/api/shop/orders/"+order+"/help", map[string]any{"text": "x"}, 404)
	bob.do("GET", "/api/wallet/topups/"+no, nil, 404)
	bob.do("POST", "/api/wallet/topups/"+no+"/check", map[string]any{}, 404)
	bob.do("POST", "/api/shop/orders", map[string]any{"productId": renew, "parentId": order, "price": 100, "idem": "b"}, 404)
	for _, path := range []string{"/api/shop", "/api/shop/orders", "/api/shop/orders?tenant=" + f.id, "/api/wallet?tenant=" + f.id, "/api/invite", "/api/auth/sessions"} {
		if got := fmt.Sprint(bob.do("GET", path, nil, 200)); strings.Contains(got, order) || strings.Contains(got, no) || strings.Contains(got, f.id) || strings.Contains(got, "platform") {
			t.Fatal(path, got)
		}
	}
	// Alice still has the order, once.
	if rows := f.user.do("GET", "/api/shop/orders", nil, 200)["orders"].([]any); len(rows) != 1 || rows[0].(map[string]any)["status"] != "queued" {
		t.Fatal(rows)
	}
}

func bobID(t *testing.T, f *shopServer) string {
	t.Helper()
	for _, u := range f.boss.do("GET", "/api/admin/shop/groups", nil, 200)["users"].([]any) {
		if v := u.(map[string]any); v["name"] == "bob" {
			return v["id"].(string)
		}
	}
	t.Fatal("no bob")
	return ""
}

// Every route that changes money, prices or passwords asks who is there, and
// no administrator route answers a user.
func TestShopAdminRoutesAreGuarded(t *testing.T) {
	f := newShopServer(t)
	protected := []string{
		"PUT /api/admin/shop/settings", "POST /api/admin/shop/products", "POST /api/admin/shop/orders/x/cancel", "POST /api/admin/shop/orders/x/refund",
		"POST /api/admin/shop/wallets/x/adjust", "POST /api/admin/shop/topups/x/refund", "POST /api/admin/shop/topups/x/refund-result",
		"POST /api/admin/shop/groups", "DELETE /api/admin/shop/groups/x", "POST /api/admin/shop/groups/x/members", "POST /api/admin/shop/groups/x/members/remove",
		"POST /api/tenants/x/reset-password", "POST /api/tenants/x/reset-totp",
	}
	open := []string{
		"GET /api/admin/shop", "GET /api/admin/shop/orders", "GET /api/admin/shop/orders/x", "POST /api/admin/shop/orders/x/answer", "POST /api/admin/shop/orders/x/complete",
		"POST /api/admin/shop/orders/x/reissue", "GET /api/admin/shop/wallets/x", "GET /api/admin/shop/entries", "GET /api/admin/shop/topups", "GET /api/admin/shop/invites",
		"POST /api/admin/shop/invites", "PUT /api/admin/shop/invites/x", "GET /api/admin/shop/groups", "GET /api/admin/alerts", "POST /api/admin/alerts/seen",
	}
	for _, route := range append(slices.Clone(protected), open...) {
		method, path, _ := strings.Cut(route, " ")
		f.user.do(method, path, map[string]any{}, 403)
		f.at(t, "198.51.100.10").do(method, path, map[string]any{}, 401)
	}
	f.now = f.now.Add(11 * time.Minute)
	for _, route := range protected {
		method, path, _ := strings.Cut(route, " ")
		if out := f.boss.do(method, path, map[string]any{}, 403); out["code"] != "verify_required" {
			t.Fatal(route, out)
		}
	}
	group := map[string]any{"priceGroup": "x", "maxUses": 1, "expiresAt": f.now.Add(time.Hour).Unix()}
	if out := f.boss.do("POST", "/api/admin/shop/invites", group, 403); out["code"] != "verify_required" {
		t.Fatal(out)
	}
	f.boss.do("GET", "/api/admin/shop", nil, 200)
}

// The switch is off until somebody turns it on. A page from before the update
// does not know it and must not change it.
func TestAutoReissueSettingOverHTTP(t *testing.T) {
	f := newShopServer(t)
	read := func() (any, any) {
		v := f.boss.do("GET", "/api/admin/shop", nil, 200)["settings"].(map[string]any)
		return v["autoReissue"], v["autoReissueDaily"]
	}
	if on, daily := read(); on != false || daily != 5.0 {
		t.Fatal(on, daily)
	}
	set := map[string]any{"paused": false, "rebateBp": 1000, "rebateDays": 7, "topupMin": 100, "topupMax": 200000, "autoReissue": true, "autoReissueDaily": 0}
	f.boss.do("PUT", "/api/admin/shop/settings", set, 400)
	set["autoReissueDaily"] = 8
	f.boss.do("PUT", "/api/admin/shop/settings", set, 200)
	delete(set, "autoReissue")
	delete(set, "autoReissueDaily")
	f.boss.do("PUT", "/api/admin/shop/settings", set, 200)
	if on, daily := read(); on != true || daily != 8.0 {
		t.Fatal(on, daily)
	}
	f.user.do("PUT", "/api/admin/shop/settings", set, 403)
	f.boss.do("POST", "/api/admin/shop/orders/none/reissue", map[string]any{"note": ""}, 400)
}

// The background worker read an unpaid record. Before its query returns,
// a notice credits it and schedules the following day's reconciliation.
func TestStaleCheckPreservesNextDayReconciliation(t *testing.T) {
	for _, unclear := range []bool{false, true} {
		t.Run(fmt.Sprint("unclear=", unclear), func(t *testing.T) {
			f := newShopServer(t)
			no := f.topup(t, 100)
			before, err := f.store.Topup(no, f.id)
			if err != nil {
				t.Fatal(err)
			}
			f.pay.paid[no] = zpay.Payment{No: no, TradeNo: "Z1", Amount: 100, Paid: true}
			f.notice(no, "Z1", "1.00", "ok", 200)
			delete(f.pay.paid, no)
			f.pay.down = unclear
			if err := f.checkTopup(t.Context(), before); err != nil {
				t.Fatal(err)
			}
			f.cash(t, 100)
			for _, count := range []int{0, 1} {
				f.now = f.now.Add(12 * time.Hour)
				due, err := f.store.DueTopups(10)
				if err != nil || len(due) != count || count == 1 && due[0].No != no {
					t.Fatalf("due after %d hours: %v, want %d (%v)", 12*(count+1), due, count, err)
				}
			}
		})
	}
}
