package server

import (
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestInviteGoalOverHTTP(t *testing.T) {
	f := newShopServer(t)
	type body = map[string]any
	const path = "/api/admin/shop/goal"
	keys := func(m body) []string { return slices.Sorted(maps.Keys(m)) }
	id := f.boss.do("POST", "/api/admin/shop/products", body{"name": "人工", "effect": "manual", "price": 6000, "listed": true, "rebateBp": -1}, 200)["id"].(string)
	shopKeys, inviteKeys := keys(f.user.do("GET", "/api/shop", nil, 200)), keys(f.user.do("GET", "/api/invite", nil, 200))

	for method, p := range map[string]string{"GET": path, "PUT": path, "POST": path + "/try"} {
		f.user.do(method, p, body{}, 403)
	}
	steps := []body{{"need": 1, "amount": 500}, {"need": 3, "amount": 1000}, {"need": 0, "amount": 0}, {"need": 0, "amount": 0}}
	change := func(open, version int, due body) body {
		b := body{"open": open, "min": 5000, "steps": steps, "version": version}
		if due != nil {
			b["due"] = due
		}
		return b
	}
	all := f.boss.do("GET", path, nil, 200)
	if all["open"] != 0.0 || all["version"] != 0.0 || all["min"] != 5000.0 || len(all["steps"].([]any)) != 4 || len(all["users"].([]any)) != 0 {
		t.Fatal(all)
	}

	// A friend of the user pays and is served.
	code := f.boss.do("POST", "/api/admin/shop/invites", body{"tenantId": f.id}, 200)["code"].(string)
	friend, _, err := f.store.Register(store.RegisterInput{Username: "friend", Password: "correct horse friend", Invite: code})
	if err != nil {
		t.Fatal(err)
	}
	f.boss.do("POST", "/api/admin/shop/wallets/"+friend+"/adjust", body{"cash": 6000, "reason": "test", "idem": "a"}, 200)
	o, err := f.store.PlaceOrder(friend, store.OrderRequest{ProductID: id, Price: 6000, Idem: "b"})
	if err != nil {
		t.Fatal(err)
	}
	f.boss.do("POST", "/api/admin/shop/orders/"+o.ID+"/complete", body{}, 200)
	now := time.Now().Add(8 * 24 * time.Hour)
	f.store.SetClock(func() time.Time { return now })
	if err = f.store.ShopPass(); err != nil {
		t.Fatal(err)
	}
	f.store.SetClock(time.Now)

	// Not a word of it while it is closed.
	f.boss.do("PUT", path, change(0, 0, body{"people": 0, "amount": 0}), 200)
	f.user.do("POST", "/api/invite/seen", body{"kind": "got", "steps": []int{1}}, 200)
	if a, b := keys(f.user.do("GET", "/api/shop", nil, 200)), keys(f.user.do("GET", "/api/invite", nil, 200)); !slices.Equal(a, shopKeys) || slices.Contains(b, "goal") || len(b) != len(inviteKeys)+3 { // its code, shareCode and status
		t.Fatal(a, b)
	}
	due := f.boss.do("POST", path+"/try", change(2, 1, nil), 200)
	if due["people"] != 1.0 || due["amount"] != 500.0 {
		t.Fatal(due)
	}
	if out := f.boss.do("PUT", path, change(2, 1, body{"people": 0, "amount": 0}), 409); out["code"] != "goal_due" {
		t.Fatal(out)
	}
	if out := f.boss.do("PUT", path, change(2, 0, due), 409); out["code"] != "goal_changed" {
		t.Fatal(out)
	}
	f.boss.do("PUT", path, change(2, 1, due), 200)

	invite := f.user.do("GET", "/api/invite", nil, 200)
	goal := invite["goal"].(body)
	who := goal["friends"].([]any)[0].(body)
	if goal["counted"] != 1.0 || goal["rewards"] != 500.0 || goal["code"] != code || len(goal["steps"].([]any)) != 2 || who["name"] != "f***" || who["state"] != "counted" || who["paid"] != 600.0 {
		t.Fatal(goal)
	}
	if !slices.Equal(keys(who), []string{"name", "paid", "pending", "state"}) {
		t.Fatal("more about a friend than there should be", who)
	}
	if news := f.user.do("GET", "/api/shop", nil, 200)["invite"].(body); news["kind"] != "got" || news["need"] != 1.0 || news["amount"] != 500.0 {
		t.Fatal(news)
	}
	f.user.do("POST", "/api/invite/seen", body{"kind": "got"}, 400)
	f.user.do("POST", "/api/invite/seen", body{"kind": "?", "steps": []int{1}}, 400)
	f.user.do("POST", "/api/invite/seen", body{"kind": "got", "steps": []int{1}}, 200)
	if f.user.do("GET", "/api/shop", nil, 200)["invite"] != nil || f.user.do("GET", "/api/invite", nil, 200)["goal"].(body)["fresh"] != nil {
		t.Fatal("said twice")
	}
	all = f.boss.do("GET", path, nil, 200)
	if u := all["users"].([]any)[0].(body); u["counted"] != 1.0 || u["rewards"] != 500.0 || u["rebates"] != 600.0 || u["spent"] != 6000.0 || u["next"].(body)["need"] != 3.0 {
		t.Fatal(u)
	}
}

// Nothing is emptied, opened or paid because a request did not mention it.
func TestIncompleteInviteGoalChangesNothing(t *testing.T) {
	f := newShopServer(t)
	type body = map[string]any
	const path = "/api/admin/shop/goal"
	steps := func() []any {
		return []any{body{"need": 1, "amount": 100}, body{"need": 2, "amount": 100}, body{"need": 3, "amount": 100}, body{"need": 0, "amount": 0}}
	}
	good := func() body {
		return body{"open": 1, "min": 0, "steps": steps(), "version": 0, "due": body{"people": 0, "amount": 0}}
	}
	before := f.boss.do("GET", path, nil, 200)
	try := func(why string, change func(body)) {
		t.Helper()
		b := good()
		change(b)
		f.boss.do("PUT", path, b, 400)
		if delete(b, "due"); why != "due" {
			f.boss.do("POST", path+"/try", b, 400)
		}
		if after := f.boss.do("GET", path, nil, 200); !reflect.DeepEqual(before, after) {
			t.Fatal(why, after)
		}
	}
	for key := range good() {
		why := "field"
		if key == "due" {
			why = key
		}
		try(why, func(b body) { delete(b, key) })
		try(why, func(b body) { b[key] = nil })
		try(why, func(b body) { b[key] = "0" })
	}
	for _, key := range []string{"people", "amount"} {
		try("due", func(b body) { delete(b["due"].(body), key) })
		try("due", func(b body) { b["due"].(body)[key] = nil })
	}
	try("something else", func(b body) { b["more"] = 1 })
	try("no steps", func(b body) { b["steps"] = []any{} })
	try("three steps", func(b body) { b["steps"] = steps()[:3] })
	try("five steps", func(b body) { b["steps"] = append(steps(), steps()[3]) })
	try("an empty step", func(b body) { b["steps"] = append(steps()[:3], nil) })
	for _, key := range []string{"need", "amount"} {
		try("a step without "+key, func(b body) { s := steps(); delete(s[3].(body), key); b["steps"] = s })
		try("a step with half of "+key, func(b body) { s := steps(); s[0].(body)[key] = 0.5; b["steps"] = s })
	}
	f.boss.do("PUT", path, good(), 200)
	if after := f.boss.do("GET", path, nil, 200); after["open"] != 1.0 || after["min"] != 0.0 {
		t.Fatal(after)
	}
}
