package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/zpay"
)

const couponPath = "/api/admin/shop/coupons"

func (f *shopServer) couponVersion() float64 {
	return f.boss.do("GET", couponPath, nil, 200)["version"].(float64)
}

func (f *shopServer) manual(price int) string {
	return f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": fmt.Sprint("人工", price), "effect": "manual", "price": price, "listed": true, "rebateBp": -1}, 200)["id"].(string)
}

func (f *shopServer) give(amount int) string {
	f.boss.do("POST", couponPath+"/give", map[string]any{"users": []string{f.id}, "message": "抱歉", "amount": amount, "min": 0, "days": 30, "all": true, "idem": fmt.Sprint("give", time.Now().UnixNano()), "version": f.couponVersion()}, 200)
	for _, v := range f.boss.do("GET", couponPath, nil, 200)["given"].([]any) {
		if c := v.(map[string]any); c["state"] == "open" {
			return c["id"].(string)
		}
	}
	return ""
}

func TestCouponsOverHTTP(t *testing.T) {
	f := newShopServer(t)
	id := f.manual(5000)
	shop, product := f.sees(t)
	keys := func(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }
	shopKeys, productKeys := keys(shop), keys(product)
	for method, paths := range map[string][]string{"GET": {"", "/kinds/x"}, "PUT": {"/open", "/kinds/x"}, "POST": {"/limits", "/give", "/take", "/kinds", "/kinds/x/stop"}} {
		for _, p := range paths {
			f.user.do(method, couponPath+p, map[string]any{}, 403)
		}
	}
	same := func() {
		t.Helper()
		if shop, product := f.sees(t); !slices.Equal(keys(shop), shopKeys) || !slices.Equal(keys(product), productKeys) || product["price"] != 5000.0 {
			t.Fatal(shop)
		}
	}
	f.boss.do("POST", couponPath+"/kinds", map[string]any{"way": "code", "code": "New Year", "name": "新年券", "amount": 500, "min": 5000, "days": 14, "all": true, "total": 100, "perUser": 1, "version": 0}, 200)
	same()
	if out := f.user.do("POST", "/api/shop/redeem/look", map[string]any{"code": "newyear"}, 400); out["code"] != "code_unknown" {
		t.Fatal(out)
	}
	f.boss.do("PUT", couponPath+"/open", map[string]any{"open": 2, "version": 1}, 200)
	if shop, _ = f.sees(t); shop["redeem"] != true || len(shop["coupons"].([]any)) != 0 {
		t.Fatal(shop)
	}
	look := f.user.do("POST", "/api/shop/redeem/look", map[string]any{"code": "newyear"}, 200)
	if c := look["coupon"].(map[string]any); look["kind"] != "coupon" || c["name"] != "新年券" || c["amount"] != 500.0 || c["min"] != 5000.0 {
		t.Fatal(look)
	}
	got := f.user.do("POST", "/api/shop/redeem", map[string]any{"code": "newyear", "idem": "a"}, 200)
	again := f.user.do("POST", "/api/shop/redeem", map[string]any{"code": "newyear", "idem": "a"}, 200)
	if got["kind"] != "coupon" || !reflect.DeepEqual(got, again) {
		t.Fatal(got, again)
	}
	coupon := got["coupon"].(map[string]any)["id"].(string)
	shop, product = f.sees(t)
	fit := product["coupons"].([]any)[0].(map[string]any)
	if product["price"] != 5000.0 || product["ownName"] != "普通价" || fit["id"] != coupon || fit["off"] != 500.0 || fit["price"] != 4500.0 {
		t.Fatal(product)
	}
	quote := f.user.do("POST", "/api/shop/quote", map[string]any{"productId": id, "coupon": coupon}, 200)
	if quote["price"] != 5000.0 || quote["off"] != 500.0 || quote["pay"] != 4500.0 || len(quote) != 3 {
		t.Fatal(quote)
	}
	f.boss.do("POST", "/api/admin/shop/wallets/"+f.id+"/adjust", map[string]any{"cash": 20000, "reason": "test", "idem": "a"}, 200)
	if out := f.user.do("POST", "/api/shop/orders", map[string]any{"productId": id, "price": 5000, "coupon": coupon, "idem": "b"}, 409); out["code"] != "price_changed" {
		t.Fatal(out)
	}
	o := f.user.do("POST", "/api/shop/orders", map[string]any{"productId": id, "price": 4500, "coupon": coupon, "idem": "c"}, 200)
	if o["cash"] != 4500.0 {
		t.Fatal(o)
	}
	if out := f.user.do("POST", "/api/shop/orders", map[string]any{"productId": id, "price": 4500, "coupon": coupon, "idem": "d"}, 409); out["code"] != "coupon_used" {
		t.Fatal(out)
	}
	if list := f.user.do("GET", "/api/shop/orders", nil, 200)["orders"].([]any); list[0].(map[string]any)["couponOff"] != 500.0 {
		t.Fatal(list)
	}
	price := f.boss.do("GET", "/api/admin/shop/orders/"+o["id"].(string), nil, 200)["price"].(map[string]any)
	if price["couponName"] != "新年券" || price["couponOff"] != 500.0 || price["pay"] != 4500.0 {
		t.Fatal(price)
	}
	all := f.boss.do("GET", couponPath, nil, 200)
	kind := all["kinds"].([]any)[0].(map[string]any)
	if kind["issued"] != 1.0 || kind["used"] != 1.0 || kind["off"] != 500.0 || kind["paid"] != 4500.0 {
		t.Fatal(kind)
	}
	if list := f.boss.do("GET", couponPath+"/kinds/"+kind["id"].(string), nil, 200)["coupons"].([]any); list[0].(map[string]any)["state"] != "used" || list[0].(map[string]any)["order"] != "人工5000" {
		t.Fatal(list)
	}
	f.user.do("POST", "/api/shop/orders/"+o["id"].(string)+"/cancel", map[string]any{}, 200)
	if shop, _ = f.sees(t); shop["coupons"].([]any)[0].(map[string]any)["state"] != "open" {
		t.Fatal(shop)
	}
	given := f.give(700)
	if shop, _ = f.sees(t); shop["coupons"].([]any)[0].(map[string]any)["tell"] != "new" {
		t.Fatal(shop)
	}
	f.user.do("POST", "/api/shop/coupons/seen", map[string]any{"ids": []string{given}}, 200)
	if shop, _ = f.sees(t); shop["coupons"].([]any)[0].(map[string]any)["tell"] != nil {
		t.Fatal(shop)
	}
	f.boss.do("PUT", couponPath+"/open", map[string]any{"open": 0, "version": f.couponVersion()}, 200)
	same()
	if out := f.user.do("POST", "/api/shop/orders", map[string]any{"productId": id, "price": 4500, "coupon": coupon, "idem": "e"}, 409); out["code"] != "coupon_gone" {
		t.Fatal(out)
	}
}

// Nothing is opened, changed or given because a request did not mention it.
func TestIncompleteCouponRequestsChangeNothing(t *testing.T) {
	f := newShopServer(t)
	id := f.manual(5000)
	type body = map[string]any
	f.boss.do("PUT", couponPath+"/open", body{"open": 2, "version": 0}, 200)
	f.boss.do("POST", couponPath+"/kinds", body{"way": "code", "code": "NEWYEAR", "name": "新年券", "amount": 500, "min": 5000, "days": 14, "all": true, "total": 100, "perUser": 1, "version": 1}, 200)
	kind := f.boss.do("GET", couponPath, nil, 200)["kinds"].([]any)[0].(map[string]any)["id"].(string)
	given := f.give(700)
	before := f.boss.do("GET", couponPath, nil, 200)
	v := before["version"]
	optional := map[string]bool{"products": true}
	for _, c := range []struct {
		method, where string
		good          func() body
	}{
		{"PUT", "/open", func() body { return body{"open": 0, "version": v} }},
		{"POST", "/take", func() body { return body{"id": given, "version": v} }},
		{"POST", "/kinds/" + kind + "/stop", func() body { return body{"take": false, "version": v} }},
		{"PUT", "/kinds/" + kind, func() body {
			return body{"name": "改", "amount": 1, "min": 0, "days": 1, "all": true, "total": 1, "perUser": 1, "version": v}
		}},
		{"POST", "/kinds", func() body {
			return body{"way": "code", "code": "OTHER", "name": "另一个", "amount": 1, "min": 0, "days": 1, "all": true, "total": 1, "perUser": 1, "version": v}
		}},
		{"POST", "/kinds", func() body {
			return body{"way": "lapsed", "name": "老客券", "amount": 1, "min": 0, "days": 1, "all": true, "after": 3, "again": 90, "version": v}
		}},
		{"POST", "/kinds", func() body {
			return body{"way": "days", "name": "满百天", "amount": 1, "min": 0, "days": 1, "all": true, "every": 100, "version": v}
		}},
		{"POST", "/give", func() body {
			return body{"users": []string{f.id}, "message": "", "amount": 1, "min": 0, "days": 1, "all": true, "idem": "x", "version": v}
		}},
	} {
		try := func(why string, change func(body)) {
			t.Helper()
			b := c.good()
			change(b)
			f.boss.do(c.method, couponPath+c.where, b, 400)
			if after := f.boss.do("GET", couponPath, nil, 200); !reflect.DeepEqual(before, after) {
				t.Fatal(c.where, why, after)
			}
		}
		for key := range c.good() {
			if !optional[key] {
				try("without "+key, func(b body) { delete(b, key) })
				try("null "+key, func(b body) { b[key] = nil })
			}
			try("a list as "+key, func(b body) { b[key] = []any{[]any{}} })
		}
		try("something else", func(b body) { b["more"] = 1 })
		if _, scoped := c.good()["all"]; scoped {
			// Every product has to be said.
			try("some, but none", func(b body) { b["all"] = false })
			try("some, but an empty list", func(b body) { b["all"], b["products"] = false, []any{} })
			try("all and some", func(b body) { b["products"] = []any{id} })
			try("an empty product", func(b body) { b["all"], b["products"] = false, []any{""} })
			try("null as a product", func(b body) { b["all"], b["products"] = false, []any{nil} })
		}
		if c.method == "PUT" && c.where != "/open" {
			try("another way", func(b body) { b["way"] = "signup" })
			try("another code", func(b body) { b["code"] = "OTHER" })
		}
	}
	// Two pages that have read the same: the second is told.
	f.boss.do("PUT", couponPath+"/open", body{"open": 0, "version": v}, 200)
	if out := f.boss.do("PUT", couponPath+"/open", body{"open": 2, "version": v}, 409); out["code"] != "coupons_changed" {
		t.Fatal(out)
	}
	if f.boss.do("GET", couponPath, nil, 200)["open"] != 0.0 {
		t.Fatal("an old page has opened the coupons again")
	}
}

func TestGuessingCodesIsLimited(t *testing.T) {
	f := newShopServer(t)
	f.manual(5000)
	f.boss.do("PUT", couponPath+"/open", map[string]any{"open": 2, "version": 0}, 200)
	f.boss.do("POST", couponPath+"/kinds", map[string]any{"way": "code", "code": "NEWYEAR", "name": "新年券", "amount": 500, "min": 0, "days": 14, "all": true, "total": 100, "perUser": 1, "version": 1}, 200)
	for range 30 { // a right one is no guess
		f.user.do("POST", "/api/shop/redeem/look", map[string]any{"code": "newyear"}, 200)
	}
	f.user.do("POST", "/api/shop/redeem", map[string]any{"code": "newyear", "idem": "a"}, 200)
	for range 12 { // nor is one that was right
		f.user.do("POST", "/api/shop/redeem/look", map[string]any{"code": "newyear"}, 409)
	}
	for i := range inviteGuesses {
		path := []string{"/api/shop/redeem/look", "/api/shop/redeem"}[i%2]
		body := map[string]any{"code": fmt.Sprint("wrong", i)}
		if i%2 == 1 {
			body["idem"] = fmt.Sprint(i)
		}
		if out := f.user.do("POST", path, body, 400); out["code"] != "code_unknown" {
			t.Fatal(out)
		}
	}
	f.user.do("POST", "/api/shop/redeem/look", map[string]any{"code": "newyear"}, 429)
}

// While there is nothing to redeem every code is wrong, but trying one takes
// nothing from the sign-ups that come from the same place.
func TestClosedCodesAreNoGuesses(t *testing.T) {
	f := newShopServer(t)
	tries := func() {
		t.Helper()
		for i := range 3 * inviteGuesses {
			body := map[string]any{"code": "newyear"}
			path := "/api/shop/redeem/look"
			if i%2 == 1 {
				path, body["idem"] = "/api/shop/redeem", fmt.Sprint(i)
			}
			if out := f.user.do("POST", path, body, 400); out["code"] != "code_unknown" {
				t.Fatal(out)
			}
		}
	}
	tries()
	f.boss.do("PUT", couponPath+"/open", map[string]any{"open": 1, "version": 0}, 200) // for others
	tries()
	invite := f.boss.do("POST", "/api/admin/shop/invites", map[string]any{"note": "x"}, 200)["code"]
	f.at(t, "198.51.100.7").do("POST", "/api/auth/register", map[string]any{"username": "newcomer", "password": "a long password", "invite": invite}, 200)
	f.boss.do("PUT", couponPath+"/open", map[string]any{"open": 2, "version": 1}, 200)
	for range inviteGuesses - 1 { // the sign-up was one
		f.user.do("POST", "/api/shop/redeem/look", map[string]any{"code": "newyear"}, 400)
	}
}

// From the balance after all, for the same product: the provider is asked before
// the payment with the coupon ends.
func TestBalanceAsksAboutThePaymentWithTheCoupon(t *testing.T) {
	f := newShopServer(t)
	p := f.manual(5000)
	f.boss.do("PUT", couponPath+"/open", map[string]any{"open": 2, "version": 0}, 200)
	coupon := f.give(1000)
	top := f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": 4000, "idem": "one", "buy": map[string]any{"productId": p, "parentId": "", "price": 4000, "coupon": coupon}}, 200)["topup"].(map[string]any)
	no := top["no"].(string)
	f.boss.do("POST", "/api/admin/shop/wallets/"+f.id+"/adjust", map[string]any{"cash": 9000, "reason": "test", "idem": "a"}, 200)
	order := map[string]any{"productId": p, "price": 4000, "coupon": coupon, "idem": "two"}
	f.pay.down = true
	if out := f.user.do("POST", "/api/shop/orders", order, 409); out["code"] != "payment_unclear" {
		t.Fatal(out)
	}
	if v := f.user.do("GET", "/api/wallet/topups/"+no, nil, 200); v["status"] != "pending" || v["purchase"].(map[string]any)["status"] != "waiting" {
		t.Fatal(v)
	}
	f.cash(t, 9000)
	f.pay.down = false
	f.pay.paid[no] = zpay.Payment{No: no, TradeNo: "Z", Amount: 4000, Paid: true}
	if out := f.user.do("POST", "/api/shop/orders", order, 409); out["code"] != "payment_arrived" {
		t.Fatal(out)
	}
	f.cash(t, 9000)
	if list := f.user.do("GET", "/api/shop/orders", nil, 200)["orders"].([]any); len(list) != 1 || list[0].(map[string]any)["couponOff"] != 1000.0 {
		t.Fatal(list)
	}
	// The answer to an order says what the list says, also the second time.
	order = map[string]any{"productId": p, "price": 4000, "coupon": f.give(1000), "idem": "three"}
	for range 2 {
		if out := f.user.do("POST", "/api/shop/orders", order, 200); out["couponOff"] != 1000.0 {
			t.Fatal(out)
		}
	}
	f.cash(t, 5000)
}

// A payment that has the coupon is asked about before the coupon goes elsewhere.
func TestCouponLeavesAnOpenPayment(t *testing.T) {
	f := newShopServer(t)
	a, b := f.manual(5000), f.manual(3000)
	f.boss.do("PUT", couponPath+"/open", map[string]any{"open": 2, "version": 0}, 200)
	coupon := f.give(1000)
	pay := func(product string, price, amount int, idem string) map[string]any {
		return f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": amount, "idem": idem, "buy": map[string]any{"productId": product, "parentId": "", "price": price, "coupon": coupon}}, 200)["topup"].(map[string]any)
	}
	first := pay(a, 4000, 4000, "one")
	if first["purchase"].(map[string]any)["coupon"] != coupon {
		t.Fatal(first)
	}
	second := pay(b, 2000, 2000, "two")
	if second["no"] == first["no"] || second["status"] != "pending" {
		t.Fatal(second)
	}
	status := func(no any) string {
		return f.user.do("GET", "/api/wallet/topups/"+no.(string), nil, 200)["purchase"].(map[string]any)["status"].(string)
	}
	if status(first["no"]) != "failed" || status(second["no"]) != "waiting" {
		t.Fatal(status(first["no"]), status(second["no"]))
	}
	// This one was paid a moment ago. Then the coupon is gone, and nothing is charged.
	f.pay.paid[second["no"].(string)] = zpay.Payment{No: second["no"].(string), TradeNo: "Z", Amount: 2000, Paid: true}
	f.boss.do("POST", "/api/admin/shop/wallets/"+f.id+"/adjust", map[string]any{"cash": 4000, "reason": "test", "idem": "a"}, 200)
	order := map[string]any{"productId": a, "price": 4000, "coupon": coupon, "idem": "three"}
	for range 2 {
		if out := f.user.do("POST", "/api/shop/orders", order, 409); out["code"] != "payment_arrived" {
			t.Fatal(out)
		}
	}
	if status(second["no"]) != "placed" {
		t.Fatal(status(second["no"]))
	}
	f.cash(t, 4000)
	if raw, _ := json.Marshal(f.user.do("GET", "/api/shop/orders", nil, 200)); strings.Count(string(raw), "couponOff") != 1 {
		t.Fatal(string(raw))
	}
}
