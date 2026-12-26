package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/zpay"
)

// computer is a desktop client. It fails the test on any 401 it did not expect,
// because that would end its login.
type computer struct {
	t         *testing.T
	h         http.Handler
	ip, token string
	proof     string
}

func (c *computer) send(method, path string, body any) (int, map[string]any) {
	c.t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(method, "https://accts.test"+path, bytes.NewReader(raw))
	r.Header.Set(buildHeader, "720")
	r.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		r.Header.Set("Authorization", "Bearer "+c.token)
	}
	r.RemoteAddr = c.ip + ":5000"
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (c *computer) do(method, path string, body any, status int, code string) map[string]any {
	c.t.Helper()
	got, out := c.send(method, path, body)
	if got != status || code != "" && out["code"] != code {
		c.t.Fatalf("%s %s: %d %v, want %d %s", method, path, got, out, status, code)
	}
	return out
}

func idem() string { return store.HashSHA256(store.NewSecret())[:32] }

type clientShop struct {
	*shopServer
	pc      *computer
	product string
}

func (f *shopServer) setting(t *testing.T, key string, v any) {
	t.Helper()
	set := f.boss.do("GET", "/api/admin/shop", nil, 200)["settings"].(map[string]any)
	set[key] = v
	f.boss.do("PUT", "/api/admin/shop/settings", set, 200)
}

func newClientShop(t *testing.T) *clientShop {
	f := &clientShop{shopServer: newShopServer(t)}
	f.pc = &computer{t: t, h: f.h, ip: "203.0.113.5"}
	f.product = f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": "人工", "effect": "manual", "price": 5000, "listed": true, "rebateBp": -1}, 200)["id"].(string)
	f.setting(t, "clientShop", 2)
	f.signIn(f.pc)
	return f
}

func (f *clientShop) signIn(c *computer) {
	c.t.Helper()
	out := c.do("POST", "/agent/v1/login", map[string]string{"username": "alice", "password": "right-password", "name": "Mac"}, 200, "")
	c.token, c.proof = out["token"].(string), out["proof"].(string)
}

func (f *clientShop) fund(t *testing.T, cash int) {
	t.Helper()
	f.boss.do("POST", "/api/admin/shop/wallets/"+f.id+"/adjust", map[string]any{"cash": cash, "reason": "test", "idem": idem()}, 200)
}

func (f *clientShop) version() int64 {
	list, err := f.store.Products(true)
	if err != nil {
		f.pc.t.Fatal(err)
	}
	return list[0].Version
}

func (f *clientShop) order(price int) map[string]any {
	return map[string]any{"productId": f.product, "price": price, "idem": idem(), "proof": f.pc.proof}
}

func TestClientShopIsClosedAtFirst(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientShop", 0)
	shop := func(want bool) {
		t.Helper()
		new := &computer{t: t, h: f.h, ip: "203.0.113.78"}
		if got := new.do("GET", "/agent/v1/register", nil, 200, "")["open"]; got != false {
			t.Fatal("registration open", got)
		}
		if got := f.pc.do("GET", "/agent/v1/state", nil, 200, "")["shop"] == true; got != want {
			t.Fatal("shop", got)
		}
		status, code := 403, "client_shop_off"
		if want {
			status, code = 200, ""
		}
		f.pc.do("GET", "/agent/v1/shop", nil, status, code)
		f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 500, "idem": idem()}, status, code)
	}
	shop(false)
	f.setting(t, "clientShop", 1)
	shop(false)
	register := map[string]string{"username": "newbie", "password": "a decent secret", "invite": "x", "idem": idem(), "name": "PC"}
	new := &computer{t: t, h: f.h, ip: "203.0.113.77"}
	code := f.boss.do("POST", "/api/admin/shop/invites", map[string]any{"note": "x"}, 200)["code"].(string)
	register["invite"] = code
	new.do("POST", "/agent/v1/register", register, 403, "client_shop_off")
	f.boss.do("PATCH", "/api/tenants/"+f.id, map[string]any{"name": "alice", "username": "alice", "status": "active", "insider": true, "maxDevices": 5, "maxSharedGrants": 5, "maxLeases": 1}, 200)
	shop(true)
	f.boss.do("PUT", "/api/admin/shop/settings", map[string]any{"clientShop": 3}, 400)
	// A pool and an account of one's own exclude each other.
	pool, err := f.store.CreatePool("P", "", nil, "platform")
	if err != nil {
		t.Fatal(err)
	}
	set := func(pools []map[string]any) {
		t.Helper()
		f.boss.do("PATCH", "/api/tenants/"+f.id, map[string]any{"name": "alice", "username": "alice", "status": "active", "maxDevices": 5, "maxSharedGrants": 5, "maxLeases": 1, "pools": pools}, 200)
	}
	set([]map[string]any{{"poolId": pool}})
	if got := f.pc.do("GET", "/agent/v1/state", nil, 200, "")["shop"]; got != nil {
		t.Fatal("offered to a pool user", got)
	}
}

// The checks of docs/shop/client.md, section 2: every one of them on every way in.
func TestClientShopGate(t *testing.T) {
	f := newClientShop(t)
	f.fund(t, 20000)
	paths := func(b *clientShop) [][3]any {
		return [][3]any{
			{"GET", "/agent/v1/shop", nil}, {"POST", "/agent/v1/shop/confirm", map[string]string{"password": "right-password"}},
			{"POST", "/agent/v1/shop/orders", b.order(5000)}, {"POST", "/agent/v1/shop/topups", map[string]any{"amount": 500, "idem": idem()}},
		}
	}
	all := func(status int, code string) {
		t.Helper()
		for _, p := range paths(f) {
			f.pc.do(p[0].(string), p[1].(string), p[2], status, code)
		}
	}
	kept := f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 700, "idem": idem()}, 200, "")["payment"].(map[string]any)["no"].(string)
	for _, x := range []struct{ set, back, code string }{
		{"suspended", "active", "account_suspended"},
	} {
		f.status(t, x.set)
		all(403, x.code)
		// It still hears about what it paid.
		f.pc.do("GET", "/agent/v1/shop/topups/"+kept, nil, 200, "")
		f.pc.do("POST", "/agent/v1/shop/topups/"+kept+"/check", nil, 200, "")
		f.pc.do("POST", "/agent/v1/shop/requests/"+idem()+"/close", nil, 200, "")
		f.status(t, x.back)
	}
	// A suspension ends the confirmation, also when it is over.
	f.pc.do("POST", "/agent/v1/shop/orders", f.order(5000), 403, "confirm_required")
	f.boss.do("POST", "/api/tenants/"+f.id+"/reset-password", map[string]bool{"logoutDevices": false}, 200)
	all(403, "password_change_required")

	// Neither a session of the website nor a request of a page gets in, and the
	// login of a computer opens nothing on the website.
	r := httptest.NewRequest("GET", "https://accts.test/agent/v1/shop", nil)
	r.Header.Set(buildHeader, "720")
	r.Header.Set("Origin", "https://accts.test")
	r.Header.Set("Authorization", "Bearer "+f.pc.token)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
	for _, p := range []string{"/api/shop", "/api/wallet", "/api/state", "/api/auth/sessions", "/api/invite"} {
		if code, _ := f.pc.send("GET", p, nil); code != 401 {
			t.Fatal(p, code)
		}
	}
}

func (f *clientShop) status(t *testing.T, status string) {
	t.Helper()
	f.boss.do("PATCH", "/api/tenants/"+f.id, map[string]any{"name": "alice", "username": "alice", "status": status, "maxDevices": 5, "maxSharedGrants": 5, "maxLeases": 1}, 200)
}

func TestClientConfirmsBeforeBuying(t *testing.T) {
	f := newClientShop(t)
	f.fund(t, 50000)
	buy := func(proof string, status int, code string) {
		t.Helper()
		o := f.order(5000)
		o["proof"] = proof
		f.pc.do("POST", "/agent/v1/shop/orders", o, status, code)
	}
	buy(f.pc.proof, 200, "") // has just signed in
	buy("", 403, "confirm_required")
	buy("made up", 403, "confirm_required")
	f.now = f.now.Add(proofFor)
	buy(f.pc.proof, 403, "confirm_required")
	confirm := func(c *computer, password string, status int, code string) string {
		t.Helper()
		p, _ := c.do("POST", "/agent/v1/shop/confirm", map[string]string{"password": password}, status, code)["proof"].(string)
		return p
	}
	proof := confirm(f.pc, "right-password", 200, "")
	buy(proof, 200, "")
	// Another computer of the same user cannot use it.
	other := &computer{t: t, h: f.h, ip: "203.0.113.6"}
	f.signIn(other)
	o := f.order(5000)
	o["proof"] = proof
	other.do("POST", "/agent/v1/shop/orders", o, 403, "confirm_required")

	// Topping up takes no password. Paying for a product is not for a computer.
	top := map[string]any{"amount": 20000, "idem": idem()}
	f.pc.do("POST", "/agent/v1/shop/topups", top, 200, "")
	top["buy"] = map[string]any{"productId": f.product, "price": 5000}
	f.pc.do("POST", "/agent/v1/shop/topups", top, 400, "")

	// Guessing stops for this computer, and nothing changes elsewhere.
	for range confirmTries {
		confirm(other, "wrong", 403, "wrong_password")
	}
	confirm(other, "right-password", 429, "too_many_attempts")
	confirm(f.pc, "right-password", 200, "")
	for range 3 {
		f.now = f.now.Add(16 * time.Minute)
		for range confirmTries {
			confirm(other, "wrong", 403, "wrong_password")
		}
	}
	f.now = f.now.Add(16 * time.Minute)
	confirm(other, "right-password", 429, "too_many_attempts")
	alerts := f.boss.do("GET", "/api/admin/alerts", nil, 200)["alerts"].([]any)
	if !strings.Contains(fmt.Sprint(alerts), "shop_guessing") {
		t.Fatal(alerts)
	}
	f.at(t, "203.0.113.6").login("alice", "right-password", 200)
	other.do("GET", "/agent/v1/shop", nil, 200, "")

	// A new password ends what the old one confirmed.
	proof = confirm(f.pc, "right-password", 200, "")
	f.user.login("alice", "right-password", 200)
	f.user.do("POST", "/api/auth/password", map[string]string{"old": "right-password", "new": "another secret 1"}, 200)
	buy(proof, 403, "confirm_required")
	confirm(f.pc, "right-password", 403, "wrong_password")
	buy(confirm(f.pc, "another secret 1", 200, ""), 200, "")
}

func TestClientPaysOnPage(t *testing.T) {
	f := newClientShop(t)
	top := map[string]any{"amount": 5000, "idem": idem()}
	var wg sync.WaitGroup
	var got [8]map[string]any
	for i := range got {
		wg.Go(func() { _, got[i] = f.pc.send("POST", "/agent/v1/shop/topups", top) })
	}
	wg.Wait()
	p := got[0]["payment"].(map[string]any)
	no, path := p["no"].(string), p["path"].(string)
	for _, g := range got {
		if g, _ := g["payment"].(map[string]any); g == nil || g["no"] != no || g["path"] != path {
			t.Fatal(g)
		}
	}
	if list := f.pc.do("GET", "/agent/v1/shop", nil, 200, ""); list["lastOrder"] != "" || list["payments"].([]any)[0].(map[string]any)["path"] != path {
		t.Fatal(list)
	}
	// The link opens this payment without a session, and nothing else does.
	open := func(path string) string {
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, httptest.NewRequest("GET", "https://accts.test"+path, nil))
		return w.Body.String()
	}
	if !strings.Contains(open(path), "<form") {
		t.Fatal(path)
	}
	other := f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 900, "idem": idem()}, 200, "")["payment"].(map[string]any)["no"].(string)
	for _, bad := range []string{"/pay/" + other + path[strings.Index(path, "?"):], path[:len(path)-1] + "x", strings.Split(path, "?")[0]} {
		if body := open(bad); strings.Contains(body, "<form") {
			t.Fatal(bad)
		}
	}
	f.pay.paid[no] = zpay.Payment{No: no, TradeNo: "Z1", Amount: 5000, Paid: true}
	f.notice(no, "Z1", "50.00", "ok", 200)
	end := f.pc.do("GET", "/agent/v1/shop/topups/"+no, nil, 200, "")
	if end["status"] != "paid" || end["path"] != nil {
		t.Fatal(end)
	}
	shop := f.pc.do("GET", "/agent/v1/shop", nil, 200, "")
	if len(shop["orders"].([]any)) != 0 || shop["balance"] != 5000.0 {
		t.Fatal(shop)
	}
	id := f.pc.do("POST", "/agent/v1/shop/orders", f.order(5000), 200, "")["order"].(map[string]any)["id"]
	if shop = f.pc.do("GET", "/agent/v1/shop", nil, 200, ""); shop["balance"] != 0.0 || shop["lastOrder"] != id {
		t.Fatal(shop)
	}
	if strings.Contains(open(path), "<form") {
		t.Fatal("a paid payment can be opened")
	}
}

// Another payment for the same product: the provider is asked about the first.
func TestWebsitePaysAnother(t *testing.T) {
	f := newClientShop(t)
	f.user.login("alice", "right-password", 200)
	seen := map[string]any{"after": "", "version": f.version()}
	ask := func(amount, status int, code string) map[string]any {
		t.Helper()
		out := f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": amount, "idem": idem(),
			"buy": map[string]any{"productId": f.product, "price": 5000, "seen": seen}}, status)
		if code != "" && out["code"] != code {
			t.Fatal(out)
		}
		p, _ := out["topup"].(map[string]any)
		return p
	}
	first := ask(5000, 200, "")["no"].(string)
	if again := ask(5000, 200, ""); again["no"] != first {
		t.Fatal("two payments for one thing")
	}
	f.fund(t, 1000)
	f.pay.down = true
	ask(4000, 409, "payment_unclear")
	f.pay.down = false
	next := ask(4000, 200, "")["no"].(string)
	if old := f.pc.do("GET", "/agent/v1/shop/topups/"+first, nil, 200, ""); next == first || old["status"] != "expired" || old["path"] != nil {
		t.Fatal(old)
	}
	// This one has been paid, only nobody knew.
	f.fund(t, 1000)
	f.pay.paid[next] = zpay.Payment{No: next, TradeNo: "Z1", Amount: 4000, Paid: true}
	if got := ask(3000, 200, ""); got["no"] != next || got["status"] != "paid" {
		t.Fatal(got)
	}
	ask(3000, 409, "already_bought")
	shop := f.pc.do("GET", "/agent/v1/shop", nil, 200, "")
	if len(shop["orders"].([]any)) != 1 || shop["balance"] != 1000.0 || len(shop["payments"].([]any)) != 0 {
		t.Fatal(shop)
	}
	// Now the user has seen it and wants a second one.
	seen["after"] = shop["lastOrder"]
	ask(4000, 200, "")
	seen["version"] = f.version() + 1
	ask(4000, 409, "product_changed")
}

// The answer that an earlier payment was paid gets lost, and the same request
// comes again from the website of 0.7.1, which does not say what it has seen.
func TestPaidMeanwhileIsTheAnswerForGood(t *testing.T) {
	for _, down := range []bool{false, true} { // the server stops right after the credit
		f := newClientShop(t)
		f.user.login("alice", "right-password", 200)
		web := func(id string) map[string]any {
			t.Helper()
			return f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": 5000, "idem": id, "buy": map[string]any{"productId": f.product, "parentId": "", "price": 5000}}, 200)["topup"].(map[string]any)
		}
		old := web("web-1")["no"].(string)
		f.now = f.now.Add(27 * time.Minute) // too late to be used again
		f.pay.paid[old] = zpay.Payment{No: old, TradeNo: "Z1", Amount: 5000, Paid: true}
		if down {
			c := store.Checkout{Idem: "web-2", Amount: 5000, Buy: &store.OrderRequest{ProductID: f.product, Price: 5000}}
			if _, err := f.Server.creditFor(f.pay.paid[old], c.Note(store.Buyer{Tenant: f.id})); err != nil {
				t.Fatal(err)
			}
		}
		for range 3 {
			if got := web("web-2"); got["no"] != old || got["status"] != "paid" || got["purchase"].(map[string]any)["status"] != "placed" {
				t.Fatal("a second payment", got)
			}
		}
		if orders := f.user.do("GET", "/api/shop/orders", nil, 200)["orders"].([]any); len(orders) != 1 {
			t.Fatal(orders)
		}
		if got := web("web-3"); got["no"] == old || got["status"] != "pending" {
			t.Fatal("nobody can buy another one", got)
		}
	}
}

// The website says what its user has seen as well. An older one does not.
func TestWebsiteSaysWhatWasSeen(t *testing.T) {
	f := newClientShop(t)
	f.fund(t, 20000)
	f.user.login("alice", "right-password", 200)
	shop := f.user.do("GET", "/api/shop", nil, 200)
	buy := func(seen any, status int) map[string]any {
		t.Helper()
		in := map[string]any{"productId": f.product, "price": 5000, "idem": idem()}
		if seen != nil {
			in["seen"] = seen
		}
		return f.user.do("POST", "/api/shop/orders", in, status)
	}
	seen := map[string]any{"after": shop["lastOrder"], "version": shop["products"].([]any)[0].(map[string]any)["version"]}
	buy(seen, 200)
	if got := buy(seen, 409); got["code"] != "already_bought" {
		t.Fatal(got)
	}
	if got := f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": 60000, "idem": idem(), "buy": map[string]any{"productId": f.product, "price": 75000, "seen": seen}}, 409); got["code"] != "already_bought" {
		t.Fatal(got)
	}
	buy(nil, 200)
	seen["after"] = f.user.do("GET", "/api/shop", nil, 200)["lastOrder"]
	buy(seen, 200)
}

func TestClientLosesAnswers(t *testing.T) {
	f := newClientShop(t)
	f.fund(t, 10000)
	o := f.order(5000)
	id := o["idem"].(string)
	close := func(c *computer, id string) map[string]any {
		t.Helper()
		return c.do("POST", "/agent/v1/shop/requests/"+id+"/close", nil, 200, "")
	}
	first := f.pc.do("POST", "/agent/v1/shop/orders", o, 200, "")["order"].(map[string]any)["id"]
	if got := close(f.pc, id)["order"].(map[string]any); got["id"] != first {
		t.Fatal(got)
	}
	o["proof"] = "" // over, but it only repeats the answer
	if got := f.pc.do("POST", "/agent/v1/shop/orders", o, 200, "")["order"].(map[string]any); got["id"] != first {
		t.Fatal(got)
	}
	o["price"] = 4000
	f.pc.do("POST", "/agent/v1/shop/orders", o, 409, "order_reused")
	late := f.order(5000)
	if got := close(f.pc, late["idem"].(string)); got["ended"] != true {
		t.Fatal(got)
	}
	f.pc.do("POST", "/agent/v1/shop/orders", late, 409, "request_ended")
	top := map[string]any{"amount": 900, "idem": idem()}
	no := f.pc.do("POST", "/agent/v1/shop/topups", top, 200, "")["payment"].(map[string]any)["no"]
	if got := close(f.pc, top["idem"].(string))["payment"].(map[string]any); got["no"] != no || got["path"] == nil {
		t.Fatal(got)
	}
	// Somebody else learns nothing and ends nothing.
	f.authFixture.user(t, "bob", false)
	bob := &computer{t: t, h: f.h, ip: "203.0.113.9"}
	out := bob.do("POST", "/agent/v1/login", map[string]string{"username": "bob", "password": "right-password", "name": "PC"}, 200, "")
	bob.token = out["token"].(string)
	if got := close(bob, id); got["ended"] != true {
		t.Fatal(got)
	}
	if got := close(f.pc, id)["order"].(map[string]any); got["id"] != first {
		t.Fatal(got)
	}
	bob.do("GET", "/agent/v1/shop/topups/"+no.(string), nil, 404, "")
}

func TestClientRegisters(t *testing.T) {
	f := newClientShop(t)
	if got := (&computer{t: t, h: f.h, ip: "192.0.2.9"}).do("GET", "/agent/v1/register", nil, 200, "")["open"]; got != true {
		t.Fatal(got)
	}
	code := f.boss.do("POST", "/api/admin/shop/invites", map[string]any{"note": "x"}, 200)["code"].(string)
	pc := &computer{t: t, h: f.h, ip: "192.0.2.1"}
	in := func(name string) map[string]any {
		return map[string]any{"username": name, "password": "a decent secret", "invite": code, "idem": idem(), "name": "PC", "os": "windows", "arch": "amd64", "hostname": "h"}
	}
	for change, want := range map[string]string{"invite": "invite_invalid", "password": "", "idem": ""} {
		bad := in("carol")
		bad[change] = "x"
		status := 400
		if change == "invite" {
			status = 403
		}
		if got, out := pc.send("POST", "/agent/v1/register", bad); got != status && got != 409 && got != 400 || want != "" && out["code"] != want {
			t.Fatal(change, got, out)
		}
	}
	taken := in("alice")
	pc.do("POST", "/agent/v1/register", taken, 409, "username_taken")
	pc.do("POST", "/agent/v1/register", in("carol"), 200, "")
	pc.do("POST", "/agent/v1/register", in("dave"), 200, "")
	last := in("erin")
	first := pc.do("POST", "/agent/v1/register", last, 200, "")
	pc.do("POST", "/agent/v1/register", in("frank"), 429, "too_many_attempts")
	f.at(t, pc.ip).do("POST", "/api/auth/register", map[string]string{"username": "frank", "password": "a decent secret", "invite": code}, 429)

	// The answer got lost. The last one that was allowed today can be asked for again.
	wrong := map[string]any{}
	for k, v := range last {
		wrong[k] = v
	}
	wrong["password"] = "another secret"
	pc.do("POST", "/agent/v1/register", wrong, 403, "wrong_password")
	again := pc.do("POST", "/agent/v1/register", last, 200, "")
	if again["deviceId"] != first["deviceId"] || again["tenantId"] != first["tenantId"] || again["token"] == first["token"] || again["name"] != "PC" {
		t.Fatal(again)
	}
	pc.token = first["token"].(string)
	if got, _ := pc.send("GET", "/agent/v1/shop", nil); got != 401 {
		t.Fatal("the login that got lost still works")
	}
	// Signed in, confirmed and ready to buy.
	pc.token, pc.proof = again["token"].(string), again["proof"].(string)
	pc.do("GET", "/agent/v1/shop", nil, 200, "")
	o := f.order(5000)
	o["proof"] = pc.proof
	pc.do("POST", "/agent/v1/shop/orders", o, 409, "insufficient_balance")
	f.now = f.now.Add(11 * time.Minute)
	pc.do("POST", "/agent/v1/register", last, 429, "") // no longer known as a repeat
}

// Clients from 0.7.2 solve the puzzle that the website solves in the browser.
func TestClientSolvesChallenge(t *testing.T) {
	f := newClientShop(t)
	for i := range 20 {
		f.at(t, fmt.Sprintf("198.18.%d.1", i)).login("alice", "wrong", 401)
	}
	pc := &computer{t: t, h: f.h, ip: "203.0.113.200"}
	in := map[string]any{"username": "alice", "password": "right-password", "name": "Mac"}
	out := pc.do("POST", "/agent/v1/login", in, 403, "challenge_required")
	if !strings.Contains(out["error"].(string), "网页") {
		t.Fatal("older clients show this text", out)
	}
	token := out["challenge"].(string)
	for n := 0; ; n++ {
		sum := sha256.Sum256([]byte(token + ":" + strconv.Itoa(n)))
		if sum[0] == 0 && sum[1] == 0 && sum[2] < 128 {
			in["challenge"], in["answer"] = token, strconv.Itoa(n)
			break
		}
	}
	pc.do("POST", "/agent/v1/login", in, 200, "")
	pc.ip = "203.0.113.201"
	pc.do("POST", "/agent/v1/login", in, 403, "challenge_required") // each works once
}

func TestClientScansCode(t *testing.T) {
	f := newClientShop(t)
	send := func(body map[string]any, status int, code string) map[string]any {
		t.Helper()
		if body["idem"] == nil {
			body["idem"] = idem()
		}
		return f.pc.do("POST", "/agent/v1/shop/topups", body, status, code)
	}
	ask := func(instead string) map[string]any {
		t.Helper()
		p := send(map[string]any{"amount": 5000, "way": "code", "instead": instead}, 200, "")["payment"].(map[string]any)
		if p["code"] != nil && p["path"] != nil {
			t.Fatal("two ways to pay", p)
		}
		return p
	}
	status := func(no any) any {
		t.Helper()
		return f.pc.do("GET", "/agent/v1/shop/topups/"+no.(string), nil, 200, "")["status"]
	}
	paid := func(no any) {
		f.pay.paid[no.(string)] = zpay.Payment{No: no.(string), TradeNo: "Z" + no.(string), Amount: 5000, Paid: true}
	}
	balance := func(want float64) {
		t.Helper()
		if got := f.pc.do("GET", "/agent/v1/shop", nil, 200, "")["balance"]; got != want {
			t.Fatal("balance", got, "want", want)
		}
	}

	// Off at first. A window that does not know yet pays in the browser.
	if f.pc.do("GET", "/agent/v1/shop", nil, 200, "")["codes"] != false {
		t.Fatal("offered")
	}
	page := ask("")
	if page["path"] == nil || len(f.pay.coded) != 0 {
		t.Fatal(page)
	}
	f.setting(t, "clientCodes", true)
	if f.pc.do("GET", "/agent/v1/shop", nil, 200, "")["codes"] != true {
		t.Fatal("not offered")
	}

	a := ask("")
	no := a["no"].(string)
	if no == page["no"] || a["code"] != "https://qr.alipay.com/"+no || a["codeSeconds"] != 180.0 || a["path"] != nil || a["byCode"] != true || status(page["no"]) != "expired" {
		t.Fatal(a)
	}
	// The code is for the window that asked, and there is no page beside it.
	if got := f.pc.do("GET", "/agent/v1/shop/topups/"+no, nil, 200, ""); got["code"] != nil || got["path"] != nil {
		t.Fatal(got)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, httptest.NewRequest("GET", "https://accts.test/pay/"+no+"?k="+f.payKey(no), nil))
	if strings.Contains(w.Body.String(), "<form") {
		t.Fatal("a page for a code")
	}
	// Closed and opened again: the same code, for as long as it lasts.
	f.now = f.now.Add(time.Minute)
	if got := ask(""); got["no"] != no || got["code"] != a["code"] || got["codeSeconds"] != 120.0 {
		t.Fatal(got)
	}
	// Whoever cannot be sure gets no other code.
	f.now = f.now.Add(2 * time.Minute)
	f.pay.down = true
	send(map[string]any{"amount": 5000, "way": "code", "instead": no}, 409, "payment_unclear")
	f.pay.down = false
	if status(no) != "pending" || len(f.pay.coded) != 1 {
		t.Fatal("something changed", f.pay.coded)
	}
	b := ask(no)
	if b["no"] == no || b["code"] == nil || status(no) != "expired" {
		t.Fatal(b)
	}
	// This one is paid at the last moment, and nobody has said so. There is no
	// third code, and the money is there once.
	f.now = f.now.Add(3 * time.Minute)
	paid(b["no"])
	if got := ask(b["no"].(string)); got["no"] != b["no"] || got["status"] != "paid" || got["code"] != nil || len(f.pay.coded) != 2 {
		t.Fatal(got)
	}
	if got := ask(b["no"].(string)); got["no"] != b["no"] || got["status"] != "paid" {
		t.Fatal(got) // clicked just after the notice
	}
	balance(5000)
	// So is the one before, after its code was replaced.
	paid(no)
	f.notice(no, "Z"+no, "50.00", "ok", 200)
	f.notice(no, "Z"+no, "50.00", "ok", 200)
	balance(10000)

	// No code: the browser, with another number. The provider may have made one
	// all the same, and whatever is paid for it counts.
	f.now = f.now.Add(10 * time.Minute)
	f.pay.noCode = zpay.ErrUnclear
	c := ask("")
	reserved := f.pay.coded[2]
	if c["path"] == nil || c["code"] != nil || c["byCode"] != nil || c["no"] == reserved || status(reserved) != "expired" {
		t.Fatal(c)
	}
	paid(reserved)
	f.notice(reserved, "Z"+reserved, "50.00", "ok", 200)
	balance(15000)
	f.pay.noCode = nil

	// The server restarts: it no longer knows the code, and looks first.
	f.now = f.now.Add(10 * time.Minute)
	d := ask("")
	f.Server.codes.kept = nil
	if got := ask(""); got["no"] == d["no"] || got["code"] == nil || status(d["no"]) != "expired" {
		t.Fatal(got)
	}

	// The client gives up while the provider still works on it, or the shop closes.
	for _, end := range []func(id string){
		func(id string) {
			if f.pc.do("POST", "/agent/v1/shop/requests/"+id+"/close", nil, 200, "")["ended"] != true {
				t.Error("not ended")
			}
		},
		func(string) { f.setting(t, "clientShop", 0) },
	} {
		f.now = f.now.Add(10 * time.Minute)
		f.boss.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
		id := idem()
		f.pay.onCode = func(string) { end(id) }
		got, out := f.pc.send("POST", "/agent/v1/shop/topups", map[string]any{"amount": 7000, "way": "code", "idem": id})
		if out["payment"] != nil || got == 200 {
			t.Fatal(got, out)
		}
		f.pay.onCode = nil
		f.setting(t, "clientShop", 2)
	}
}

// A click on two computers at once shows both the same code.
func TestTwoComputersScanTheSame(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	other := &computer{t: t, h: f.h, ip: "203.0.113.6"}
	f.signIn(other)
	var both sync.WaitGroup
	both.Add(2)
	f.pay.onCode = func(string) { both.Done(); both.Wait() }
	var got [2]map[string]any
	var wg sync.WaitGroup
	for i, c := range []*computer{f.pc, other} {
		wg.Go(func() {
			_, got[i] = c.send("POST", "/agent/v1/shop/topups", map[string]any{"amount": 5000, "way": "code", "idem": idem()})
		})
	}
	wg.Wait()
	a, b := got[0]["payment"].(map[string]any), got[1]["payment"].(map[string]any)
	if a["no"] != b["no"] || a["code"] != b["code"] || a["code"] == nil {
		t.Fatal(a, b)
	}
}

// While the provider works on the next code, the user pays the one before.
func TestOldCodePaidWhileTheNextIsMade(t *testing.T) {
	for _, tc := range []struct {
		name              string
		none, told, again bool
	}{
		{"next code, notice", false, true, true},
		{"next code, nobody says so", false, false, true},
		{"next code, window closed before, nobody says so", false, false, false},
		{"no code, notice", true, true, true},
		{"no code, nobody says so", true, false, true},
		{"no code, window closed before", true, true, false},
		{"no code, window closed before, nobody says so", true, false, false},
		{"next code, window closed before", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClientShop(t)
			f.setting(t, "clientCodes", true)
			ask := func(instead string) map[string]any {
				return f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 5000, "way": "code", "idem": idem(), "instead": instead}, 200, "")["payment"].(map[string]any)
			}
			no := ask("")["no"].(string)
			f.now = f.now.Add(3 * time.Minute)
			if tc.none {
				f.pay.noCode = zpay.ErrUnclear
			}
			f.pay.onCode = func(string) {
				f.pay.mu.Lock()
				f.pay.paid[no] = zpay.Payment{No: no, TradeNo: "Z1", Amount: 5000, Paid: true}
				f.pay.mu.Unlock()
				if tc.told {
					f.notice(no, "Z1", "50.00", "ok", 200)
				}
			}
			instead := ""
			if tc.again {
				instead = no
			}
			if got := ask(instead); got["no"] != no || got["status"] != "paid" || got["path"] != nil || got["code"] != nil {
				t.Fatal("something else to pay", got)
			}
			if got := f.pc.do("GET", "/agent/v1/shop", nil, 200, ""); got["balance"] != 5000.0 {
				t.Fatal(got)
			}
		})
	}
}

// Two computers want the same, and only one of them gets a code.
func TestOneCodeForTwoComputers(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	other := &computer{t: t, h: f.h, ip: "203.0.113.6"}
	f.signIn(other)
	top := func(c *computer) map[string]any {
		return c.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 5000, "way": "code", "idem": idem()}, 200, "")["payment"].(map[string]any)
	}
	var first map[string]any
	f.pay.onCode = func(string) {
		f.pay.onCode = nil
		first = top(other)
		f.pay.noCode = zpay.ErrNoCode
	}
	if got := top(f.pc); first["code"] == nil || got["no"] != first["no"] || got["code"] != first["code"] || got["path"] != nil {
		t.Fatal(first, got)
	}
}

// The provider has made the code. If it knows nothing of it, something is wrong.
func TestCodeUnknownToTheProviderIsUnclear(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	ask := func(status int, code, way, instead string) map[string]any {
		t.Helper()
		body := map[string]any{"amount": 5000, "idem": idem()}
		if way != "" {
			body["way"], body["instead"] = way, instead
		}
		p, _ := f.pc.do("POST", "/agent/v1/shop/topups", body, status, code)["payment"].(map[string]any)
		return p
	}
	no := ask(200, "", "code", "")["no"].(string)
	f.now = f.now.Add(3 * time.Minute)
	made := f.pay.made
	f.pay.made = nil
	ask(409, "payment_unclear", "code", no)
	ask(409, "payment_unclear", "code", "")
	ask(409, "payment_unclear", "", "") // an older client gets no page either
	if len(f.pay.coded) != 1 {
		t.Fatal("another code", f.pay.coded)
	}
	f.pay.made = made
	if p := ask(200, "", "code", no); p["no"] == no || p["code"] == nil {
		t.Fatal(p)
	}
}

// The client gives up or its network is gone. The server finishes, and the client
// hears of it when it asks.
func TestCodeIsMadeForClientThatIsGone(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	id := idem()
	ctx, cancel := context.WithCancel(t.Context())
	f.pay.onCode = func(string) { cancel() }
	raw, _ := json.Marshal(map[string]any{"amount": 5000, "way": "code", "idem": id})
	r := httptest.NewRequestWithContext(ctx, "POST", "https://accts.test/agent/v1/shop/topups", bytes.NewReader(raw))
	r.Header.Set(buildHeader, "720")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+f.pc.token)
	r.RemoteAddr = f.pc.ip + ":5000"
	f.h.ServeHTTP(httptest.NewRecorder(), r)
	f.pay.onCode = nil
	p := f.pc.do("POST", "/agent/v1/shop/requests/"+id+"/close", nil, 200, "")["payment"].(map[string]any)
	if p["code"] == nil || p["path"] != nil || p["status"] != "pending" {
		t.Fatal(p)
	}
}

func TestCodesOfOneDay(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	ask := func() map[string]any {
		t.Helper()
		f.usageLimits = newUsageLimiter() // that one goes by the real clock
		return f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 5000, "way": "code", "idem": idem()}, 200, "")["payment"].(map[string]any)
	}
	start := f.now
	for i := range 50 {
		if i == 49 {
			f.pay.noCode = zpay.ErrNoCode
		}
		if p := ask(); (p["code"] == nil) != (i == 49) {
			t.Fatal(i, p)
		}
		f.now = f.now.Add(4 * time.Minute)
	}
	f.pay.noCode = nil
	page := ask()
	if page["path"] == nil || page["code"] != nil || len(f.pay.coded) != 50 {
		t.Fatal(page, len(f.pay.coded))
	}
	if again := ask(); again["no"] != page["no"] {
		t.Fatal("another page for the same", again)
	}
	f.now = start.Add(24*time.Hour + time.Second)
	if p := ask(); p["code"] == nil {
		t.Fatal("still over", p)
	}
	// The number that got no code is nothing to the user, but it is still credited.
	lost := f.pay.coded[49]
	seen := func() (found bool) {
		t.Helper()
		list, err := f.store.Topups(f.id, false, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range list {
			found = found || p.No == lost
		}
		return found
	}
	if seen() {
		t.Fatal("listed")
	}
	all, err := f.store.Topups("", false, 0, 100)
	if err != nil || len(all) != 52 {
		t.Fatal(len(all), err) // the administrator sees everything
	}
	f.pay.paid[lost] = zpay.Payment{No: lost, TradeNo: "Z1", Amount: 5000, Paid: true}
	f.notice(lost, "Z1", "50.00", "ok", 200)
	if !seen() {
		t.Fatal("paid and not listed")
	}
}

// The provider takes all the time it has for a code. There is enough left to ask
// about the payment before.
func TestSlowCodeLeavesTimeToAskAgain(t *testing.T) {
	defer func(d time.Duration) { codeAnswer = d }(codeAnswer)
	codeAnswer = 50 * time.Millisecond
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	ask := func(instead string) map[string]any {
		t.Helper()
		return f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 5000, "way": "code", "idem": idem(), "instead": instead}, 200, "")["payment"].(map[string]any)
	}
	no := ask("")["no"].(string)
	f.now = f.now.Add(3 * time.Minute)
	f.pay.hang = true
	asked := f.pay.asked
	if p := ask(no); p["no"] == no || p["path"] == nil {
		t.Fatal(p)
	}
	if f.pay.asked != asked+2 {
		t.Fatal("asked", f.pay.asked-asked)
	}
}

// Nobody can say whether the old code was paid while the next one failed. The
// next request asks about it first, also from a window that knows nothing of it.
func TestUnclearOldCodeIsAskedAboutFirst(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	send := func(instead string, status int, code string) map[string]any {
		t.Helper()
		p, _ := f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 5000, "way": "code", "idem": idem(), "instead": instead}, status, code)["payment"].(map[string]any)
		return p
	}
	no := send("", 200, "")["no"].(string)
	f.now = f.now.Add(3 * time.Minute)
	f.pay.noCode = zpay.ErrUnclear
	f.pay.onCode = func(string) {
		f.pay.paid[no] = zpay.Payment{No: no, TradeNo: "Z1", Amount: 5000, Paid: true}
		f.pay.down = true
	}
	send(no, 409, "payment_unclear")
	f.pay.noCode, f.pay.onCode, f.pay.down = nil, nil, false
	if p := send("", 200, ""); p["no"] != no || p["status"] != "paid" || len(f.pay.coded) != 2 {
		t.Fatal("another payment", p, f.pay.coded)
	}
}

// The payment that is replaced does not stand in the way of its successor.
func TestLastOpenPaymentGetsAnotherCode(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	var no any
	for _, amount := range []int{3000, 4000, 5000} {
		no = f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": amount, "way": "code", "idem": idem()}, 200, "")["payment"].(map[string]any)["no"]
	}
	f.now = f.now.Add(3 * time.Minute)
	p := f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 5000, "way": "code", "idem": idem(), "instead": no}, 200, "")["payment"].(map[string]any)
	if p["code"] == nil || p["no"] == no {
		t.Fatal(p)
	}
	if old := f.pc.do("GET", "/agent/v1/shop/topups/"+no.(string), nil, 200, ""); old["status"] != "expired" {
		t.Fatal(old)
	}
	f.pc.do("POST", "/agent/v1/shop/topups", map[string]any{"amount": 6000, "way": "code", "idem": idem()}, 409, "too_many_topups")
}

func TestClientCodesDisabledDuringGeneration(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	f.pay.onCode = func(string) { f.setting(t, "clientCodes", false) }
	body := map[string]any{"amount": 100, "way": "code", "idem": idem()}
	p := f.pc.do("POST", "/agent/v1/shop/topups", body, 200, "")["payment"].(map[string]any)
	if p["code"] != nil || p["path"] == nil || p["no"] == f.pay.coded[0] {
		t.Fatal("expected a separate browser payment", p)
	}
}

func TestIssuedCodePaidAfterSwitchOff(t *testing.T) {
	f := newClientShop(t)
	f.setting(t, "clientCodes", true)
	body := map[string]any{"amount": 100, "way": "code", "idem": idem()}
	p := f.pc.do("POST", "/agent/v1/shop/topups", body, 200, "")["payment"].(map[string]any)
	no := p["no"].(string)
	if p["code"] == nil {
		t.Fatal(p)
	}
	f.setting(t, "clientCodes", false)
	f.now = f.now.Add(5 * time.Hour)
	f.checkTopups(t.Context())
	f.pay.paid[no] = zpay.Payment{No: no, TradeNo: "Z1", Amount: 100, Paid: true}
	if err := f.store.RecheckAllTopups(); err != nil {
		t.Fatal(err)
	}
	f.checkTopups(t.Context())
	f.cash(t, 100)
	f.notice(no, "Z1", "1.00", "ok", 200)
	f.cash(t, 100)
	entries, err := f.store.WalletEntries(f.id, 0, 10)
	if err != nil || len(entries) != 1 || entries[0].Ref != no || entries[0].Cash != 100 {
		t.Fatal(entries, err)
	}
}
