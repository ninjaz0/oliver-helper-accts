package server

import (
	"maps"
	"slices"
	"testing"
)

func (f *shopServer) sees(t *testing.T) (shop, product map[string]any) {
	t.Helper()
	shop = f.user.do("GET", "/api/shop", nil, 200)
	return shop, shop["products"].([]any)[0].(map[string]any)
}

func TestLevelsOverHTTP(t *testing.T) {
	f := newShopServer(t)
	id := f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": "人工", "effect": "manual", "price": 5000, "listed": true, "rebateBp": -1}, 200)["id"].(string)
	shop, product := f.sees(t)
	keys := func(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }
	shopKeys, productKeys := keys(shop), keys(product)

	const path = "/api/admin/shop/levels"
	for method, p := range map[string]string{"GET": path, "PUT": path} {
		f.user.do(method, p, map[string]any{}, 403)
	}
	for _, p := range []string{"/open", "/products/" + id, "/users/" + f.id} {
		f.user.do("PUT", path+p, map[string]any{}, 403)
	}
	all := f.boss.do("GET", path, nil, 200)
	if all["open"] != 0.0 || all["version"] != 1.0 || len(all["levels"].([]any)) != 3 {
		t.Fatal(all)
	}
	f.boss.do("PUT", path+"/products/"+id, map[string]any{"version": 1, "prices": []int{4800, 0, 4500}, "floor": 4000, "levels": 1}, 200)
	if out := f.boss.do("PUT", path+"/products/"+id, map[string]any{"version": 1, "prices": []int{4800, 0, 4500}, "levels": 1}, 409); out["code"] != "levels_changed" {
		t.Fatal(out)
	}
	f.boss.do("PUT", path+"/users/"+f.id, map[string]any{"atLeast": 2}, 200)
	f.boss.do("POST", "/api/admin/shop/wallets/"+f.id+"/adjust", map[string]any{"cash": 20000, "reason": "test", "idem": "a"}, 200)

	// Not a word of it while it is closed.
	shop, product = f.sees(t)
	if !slices.Equal(keys(shop), shopKeys) || !slices.Equal(keys(product), productKeys) || product["price"] != 5000.0 {
		t.Fatal(shop)
	}
	f.user.do("POST", "/api/shop/level/seen", map[string]any{"rank": 2}, 200)
	f.boss.do("PUT", path+"/open", map[string]any{"open": 5}, 400)
	f.boss.do("PUT", path+"/open", map[string]any{"open": 2}, 200)
	shop, product = f.sees(t)
	level := shop["level"].(map[string]any)
	if level["name"] != "弦月" || level["up"] == nil || product["price"] != 4800.0 || product["listPrice"] != 5000.0 || product["priceName"] != "弦月" {
		t.Fatal(level, product)
	}
	f.user.do("POST", "/api/shop/level/seen", map[string]any{"rank": 2}, 200)
	if shop, _ = f.sees(t); shop["level"].(map[string]any)["up"] != nil {
		t.Fatal("said twice")
	}
	if out := f.user.do("POST", "/api/shop/orders", map[string]any{"productId": id, "price": 5000, "idem": "b"}, 409); out["code"] != "price_changed" {
		t.Fatal(out)
	}
	o := f.user.do("POST", "/api/shop/orders", map[string]any{"productId": id, "price": 4800, "idem": "c"}, 200)
	if o["cash"] != 4800.0 {
		t.Fatal(o)
	}
	price := f.boss.do("GET", "/api/admin/shop/orders/"+o["id"].(string), nil, 200)["price"].(map[string]any)
	if price["list"] != 5000.0 || price["pay"] != 4800.0 || price["kind"] != "level" || price["kindName"] != "弦月" {
		t.Fatal(price)
	}
	f.boss.do("PUT", path, map[string]any{"levels": []map[string]any{{"rank": 1, "name": "一", "spent": 1}, {"rank": 2, "name": "二", "spent": 2}, {"rank": 3, "name": "三", "spent": 3}}, "version": 2, "keep": true}, 200)
	f.boss.do("PUT", path+"/open", map[string]any{"open": 0}, 200)
	if shop, product = f.sees(t); !slices.Equal(keys(shop), shopKeys) || product["price"] != 5000.0 {
		t.Fatal(shop)
	}
}
