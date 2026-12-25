package server

import (
	"slices"
	"testing"
	"time"
)

// productIDs lists the products of an answer.
func productIDs(v map[string]any) (out []string) {
	for _, p := range v["products"].([]any) {
		out = append(out, p.(map[string]any)["id"].(string))
	}
	return out
}

func TestProductDelete(t *testing.T) {
	f := newClientShop(t)
	never := f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": "测试", "effect": "manual", "price": 100, "rebateBp": -1}, 200)["id"].(string)
	f.fund(t, 20000)
	bought := f.pc.do("POST", "/agent/v1/shop/orders", f.order(5000), 200, "")["order"].(map[string]any)
	path, version := "/api/admin/shop/products/", map[string]any{"version": 1}
	everywhere := func() [][]string {
		return [][]string{productIDs(f.boss.do("GET", "/api/admin/shop", nil, 200)), productIDs(f.user.do("GET", "/api/shop", nil, 200)), productIDs(f.pc.do("GET", "/agent/v1/shop", nil, 200, ""))}
	}
	if got := everywhere(); len(got[0]) != 2 || !slices.Equal(got[1], []string{f.product}) || !slices.Equal(got[2], []string{f.product}) {
		t.Fatal(got)
	}

	f.user.do("DELETE", path+never, version, 403)
	f.boss.do("DELETE", path+never, map[string]any{}, 409)
	f.boss.do("DELETE", path+never, map[string]any{"version": 2}, 409)
	for _, id := range []string{never, f.product} {
		f.boss.do("DELETE", path+id, version, 200)
		if out := f.boss.do("DELETE", path+id, version, 404); out["code"] != "product_deleted" || out["error"] != "商品已删除" {
			t.Fatal(out)
		}
		if out := f.boss.do("POST", "/api/admin/shop/products", map[string]any{"id": id, "version": 1, "name": "旧页面", "effect": "manual", "price": 100, "listed": true, "rebateBp": -1}, 404); out["code"] != "product_deleted" {
			t.Fatal(out)
		}
		f.boss.do("POST", "/api/admin/shop/groups", map[string]any{"name": "旧页面", "prices": map[string]int{id: 100}}, 400)
	}
	for _, list := range everywhere() {
		if len(list) != 0 {
			t.Fatal("still there", list)
		}
	}

	// Pages and clients that still show it, and the order that was made before.
	f.pc.do("POST", "/agent/v1/shop/orders", f.order(5000), 404, "")
	f.user.do("POST", "/api/shop/orders", map[string]any{"productId": f.product, "price": 5000, "idem": "late"}, 404)
	f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": 5000, "idem": "late", "buy": map[string]any{"productId": never, "price": 5000}}, 409) // the balance would do
	f.cash(t, 15000)
	order := func(c *browser, path string) map[string]any {
		t.Helper()
		list := c.do("GET", path, nil, 200)["orders"].([]any)
		if len(list) != 1 {
			t.Fatal(list)
		}
		return list[0].(map[string]any)
	}
	for _, o := range []map[string]any{order(f.user, "/api/shop/orders"), order(f.boss, "/api/admin/shop/orders")} {
		if o["id"] != bought["id"] || o["name"] != "人工" || o["cash"] != 5000.0 || o["status"] != "queued" {
			t.Fatal(o)
		}
	}
	f.boss.do("POST", "/api/admin/shop/orders/"+bought["id"].(string)+"/cancel", map[string]any{"note": ""}, 200)
	f.cash(t, 20000)
}

func TestProductDeleteNeedsAFreshAdministrator(t *testing.T) {
	f := newAuthFixture(t)
	f.user(t, "boss", true)
	b := f.at(t, "198.51.100.7")
	b.login("boss", "right-password", 200)
	secret := b.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	b.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, secret, f.now)}, 200)
	id := b.do("POST", "/api/admin/shop/products", map[string]any{"name": "测试", "effect": "manual", "price": 100, "rebateBp": -1}, 200)["id"].(string)
	f.now = f.now.Add(11 * time.Minute)
	if out := b.do("DELETE", "/api/admin/shop/products/"+id, map[string]any{"version": 1}, 403); out["code"] != "verify_required" {
		t.Fatal(out)
	}
	b.do("POST", "/api/auth/verify", map[string]string{"code": testTOTP(t, secret, f.now)}, 200)
	b.do("DELETE", "/api/admin/shop/products/"+id, map[string]any{"version": 1}, 200)
}
