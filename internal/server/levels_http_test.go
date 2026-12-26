package server

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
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
	if out := f.boss.do("PUT", path+"/products/"+id, map[string]any{"version": 1, "prices": []int{4800, 0, 4500}, "floor": 0, "levels": 1}, 409); out["code"] != "levels_changed" {
		t.Fatal(out)
	}
	f.boss.do("PUT", path+"/users/"+f.id, map[string]any{"atLeast": 2, "version": 2}, 200)
	f.boss.do("POST", "/api/admin/shop/wallets/"+f.id+"/adjust", map[string]any{"cash": 20000, "reason": "test", "idem": "a"}, 200)

	// Not a word of it while it is closed.
	shop, product = f.sees(t)
	if !slices.Equal(keys(shop), shopKeys) || !slices.Equal(keys(product), productKeys) || product["price"] != 5000.0 {
		t.Fatal(shop)
	}
	f.user.do("POST", "/api/shop/level/seen", map[string]any{"rank": 2}, 200)
	f.boss.do("PUT", path+"/open", map[string]any{"open": 5, "version": 3}, 400)
	f.boss.do("PUT", path+"/open", map[string]any{"open": 2, "version": 3}, 200)
	shop, product = f.sees(t)
	level := shop["level"].(map[string]any)
	if level["name"] != "弦月" || level["up"] == nil || product["price"] != 4800.0 || product["listPrice"] != 5000.0 || product["listName"] != "普通价" || product["priceName"] != "弦月" {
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
	f.boss.do("PUT", path, map[string]any{"levels": []map[string]any{{"rank": 1, "name": "一", "spent": 1}, {"rank": 2, "name": "二", "spent": 2}, {"rank": 3, "name": "三", "spent": 3}}, "version": 4, "keep": true}, 200)
	f.boss.do("PUT", path+"/open", map[string]any{"open": 0, "version": 5}, 200)
	if shop, product = f.sees(t); !slices.Equal(keys(shop), shopKeys) || product["price"] != 5000.0 {
		t.Fatal(shop)
	}
}

// Nothing is emptied, opened or taken away because a request did not mention it.
func TestIncompleteLevelRequestsChangeNothing(t *testing.T) {
	f := newShopServer(t)
	id := f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": "人工", "effect": "manual", "price": 5000, "listed": true, "rebateBp": -1}, 200)["id"].(string)
	const path = "/api/admin/shop/levels"
	type body = map[string]any
	f.boss.do("PUT", path+"/products/"+id, body{"version": 1, "prices": []int{4800, 4700, 4500}, "floor": 4000, "levels": 1}, 200)
	f.boss.do("PUT", path+"/users/"+f.id, body{"atLeast": 2, "version": 2}, 200)
	f.boss.do("PUT", path+"/open", body{"open": 2, "version": 3}, 200)
	levels := func() []any {
		return []any{body{"rank": 1, "name": "一", "spent": 1}, body{"rank": 2, "name": "二", "spent": 2}, body{"rank": 3, "name": "三", "spent": 3}}
	}
	before := f.boss.do("GET", path, nil, 200)
	for where, good := range map[string]func() body{
		"/open":           func() body { return body{"open": 0, "version": 4} },
		"/users/" + f.id:  func() body { return body{"atLeast": 0, "version": 4} },
		"/products/" + id: func() body { return body{"version": 1, "prices": []any{0, 0, 0}, "floor": 0, "levels": 4} },
		"":                func() body { return body{"levels": levels(), "version": 4, "keep": false} },
	} {
		try := func(why string, change func(body)) {
			t.Helper()
			b := good()
			change(b)
			f.boss.do("PUT", path+where, b, 400)
			if after := f.boss.do("GET", path, nil, 200); !reflect.DeepEqual(before, after) {
				t.Fatal(where, why, after)
			}
		}
		for key := range good() {
			try("without "+key, func(b body) { delete(b, key) })
			try("null "+key, func(b body) { b[key] = nil })
			try("text "+key, func(b body) { b[key] = "0" })
		}
		try("something else", func(b body) { b["more"] = 1 })
		if where == "/products/"+id {
			for _, prices := range [][]any{{}, {0}, {0, 0}, {0, 0, 0, 0}, {0, nil, 0}, {nil, nil, nil}, {0, 0, "0"}, {0, 0, 0.5}} {
				try("prices", func(b body) { b["prices"] = prices })
			}
		}
		if where == "" {
			try("two levels", func(b body) { b["levels"] = levels()[:2] })
			try("four levels", func(b body) { b["levels"] = append(levels(), body{"rank": 4, "name": "四", "spent": 4}) })
			try("an empty level", func(b body) { b["levels"] = append(levels()[:2], nil) })
			for _, key := range []string{"rank", "name", "spent"} {
				try("a level without "+key, func(b body) { l := levels(); delete(l[1].(body), key); b["levels"] = l })
			}
		}
	}
	// Two pages that have read the same: the second is told.
	f.boss.do("PUT", path+"/open", body{"open": 0, "version": 4}, 200)
	for where, b := range map[string]body{"/open": {"open": 2, "version": 4}, "/users/" + f.id: {"atLeast": 3, "version": 4}} {
		if out := f.boss.do("PUT", path+where, b, 409); out["code"] != "levels_changed" {
			t.Fatal(out)
		}
	}
	if after := f.boss.do("GET", path, nil, 200); after["open"] != 0.0 {
		t.Fatal("an old page has opened the levels again")
	}
	f.boss.do("PUT", path+"/products/"+id, body{"version": 1, "prices": []int{0, 0, 0}, "floor": 0, "levels": 5}, 200) // said clearly
}

// Neither the website nor the client tells a member of a group the normal price.
func TestNormalPriceIsNotGivenToGroupMembers(t *testing.T) {
	f := newClientShop(t)
	const admin = "/api/admin/shop/"
	version := f.version()
	f.boss.do("PUT", admin+"levels/products/"+f.product, map[string]any{"version": version, "prices": []int{4500, 0, 0}, "floor": 0, "levels": 1}, 200)
	f.boss.do("PUT", admin+"levels/users/"+f.id, map[string]any{"atLeast": 1, "version": 2}, 200)
	f.boss.do("PUT", admin+"levels/open", map[string]any{"open": 2, "version": 3}, 200)
	look := func(want float64, name string) {
		t.Helper()
		for from, shop := range map[string]map[string]any{"website": f.user.do("GET", "/api/shop", nil, 200), "client": f.pc.do("GET", "/agent/v1/shop", nil, 200, "")} {
			p := shop["products"].([]any)[0].(map[string]any)
			if p["price"] != 4500.0 || p["listPrice"] != want || p["listName"] != name {
				t.Fatal(from, p)
			}
			if text, _ := json.Marshal(shop); name == "原价" && (strings.Contains(string(text), "5000") || strings.Contains(string(text), "普通价")) {
				t.Fatal(from, string(text))
			}
		}
	}
	look(5000, "普通价")
	group := f.boss.do("POST", admin+"groups", map[string]any{"name": "老用户", "prices": map[string]int{f.product: 4750}}, 200)["id"].(string)
	f.boss.do("POST", admin+"groups/"+group+"/members", map[string]any{"ids": []string{f.id}}, 200)
	look(4750, "原价")
	// A group that pays more gets nothing to compare with at all.
	save := func(price int) {
		version := f.boss.do("GET", admin+"groups", nil, 200)["groups"].([]any)[0].(map[string]any)["version"]
		f.boss.do("POST", admin+"groups", map[string]any{"id": group, "version": version, "name": "老用户", "prices": map[string]int{f.product: price}}, 200)
	}
	save(5500)
	for from, shop := range map[string]map[string]any{"website": f.user.do("GET", "/api/shop", nil, 200), "client": f.pc.do("GET", "/agent/v1/shop", nil, 200, "")} {
		p := shop["products"].([]any)[0].(map[string]any)
		if text, _ := json.Marshal(shop); p["price"] != 4500.0 || p["listPrice"] != nil || p["listName"] != nil || strings.Contains(string(text), "5000") {
			t.Fatal(from, string(text))
		}
	}
	save(4750)
	f.fund(t, 4500)
	o := f.pc.do("POST", "/agent/v1/shop/orders", f.order(4500), 200, "")["order"].(map[string]any)
	for from, v := range map[string]any{"answer": o, "website": f.user.do("GET", "/api/shop/orders", nil, 200), "client": f.pc.do("GET", "/agent/v1/shop", nil, 200, "")} {
		if text, _ := json.Marshal(v); strings.Contains(string(text), "5000") {
			t.Fatal(from, string(text))
		}
	}
	price := f.boss.do("GET", admin+"orders/"+o["id"].(string), nil, 200)["price"].(map[string]any)
	if price["list"] != 5000.0 || price["base"] != 4750.0 || price["pay"] != 4500.0 {
		t.Fatal(price)
	}
}
