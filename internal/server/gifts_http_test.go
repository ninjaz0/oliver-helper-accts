package server

import (
	"bytes"
	"database/sql"
	"fmt"
	"log"
	"maps"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const giftPath = "/api/admin/shop/gifts"

func (f *shopServer) giftVersion() float64 {
	return f.boss.do("GET", giftPath, nil, 200)["version"].(float64)
}

func (f *shopServer) openGifts(open int) {
	f.boss.do("PUT", giftPath+"/open", map[string]any{"open": open, "version": f.giftVersion()}, 200)
}

func (f *shopServer) plus(price int) string {
	return f.boss.do("POST", "/api/admin/shop/products", map[string]any{"name": "Plus 独享账号", "effect": "exclusive", "plan": "plus", "days": 28, "price": price, "listed": true, "allowQueue": true, "rebateBp": -1}, 200)["id"].(string)
}

func (f *shopServer) fund(cash int) {
	f.boss.do("POST", "/api/admin/shop/wallets/"+f.id+"/adjust", map[string]any{"cash": cash, "reason": "test", "idem": store.NewID("a")}, 200)
}

func (f *shopServer) gift(product string, price int, more ...map[string]any) map[string]any {
	body := map[string]any{"productId": product, "price": price, "idem": store.NewID("g"), "seen": map[string]any{"version": 1}}
	for _, m := range more {
		maps.Copy(body, m)
	}
	return body
}

func TestGiftsOverHTTP(t *testing.T) {
	f := newShopServer(t)
	id := f.plus(6800)
	f.fund(100000)
	shop, _ := f.sees(t)
	closed := slices.Sorted(maps.Keys(shop))
	for method, paths := range map[string][]string{"GET": {"", "/sold", "/batches/x"}, "PUT": {"/open", "/batches/x/disabled", "/codes/x/disabled"}, "POST": {"/sold/x/return", "/batches", "/batches/x/export"}} {
		for _, p := range paths {
			f.user.do(method, giftPath+p, map[string]any{}, 403)
		}
	}
	guest := f.at(t, "198.51.100.20")
	if out := guest.do("GET", "/api/gift", nil, 200); out["open"] != false {
		t.Fatal(out)
	}
	if out := f.user.do("POST", "/api/shop/gifts", f.gift(id, 6800), 409); out["code"] != "gifts_closed" {
		t.Fatal(out)
	}
	f.openGifts(2)
	if shop, _ = f.sees(t); shop["gifts"] != true || shop["redeem"] != true || shop["giftCodes"] != nil {
		t.Fatal(shop)
	}
	if out := guest.do("GET", "/api/gift", nil, 200); out["open"] != true {
		t.Fatal(out)
	}
	// Invalid input is refused before the charge.
	if out := f.user.do("POST", "/api/shop/gifts", f.gift(id, 6800, map[string]any{"card": map[string]any{"cover": "unknown"}}), 400); out["code"] != "card_cover" {
		t.Fatal(out)
	}
	f.cash(t, 100000)
	body := f.gift(id, 6800, map[string]any{"card": nil})
	g, again := f.user.do("POST", "/api/shop/gifts", body, 200), f.user.do("POST", "/api/shop/gifts", body, 200)
	if !reflect.DeepEqual(g, again) || g["price"] != 6800.0 || g["status"] != "open" {
		t.Fatal(g, again)
	}
	f.cash(t, 93200)
	if out := f.user.do("POST", "/api/shop/gifts/"+g["id"].(string)+"/card", map[string]any{"card": map[string]any{"text": "https://example.invalid"}}, 400); out["code"] != "card_link" {
		t.Fatal(out)
	}
	code := g["code"].(string)
	look := guest.do("POST", "/api/gift/look", map[string]any{"code": strings.ToLower(code)}, 200)
	if want := map[string]any{"name": "Plus 独享账号", "plan": "plus", "days": 28.0, "waits": true}; !reflect.DeepEqual(look, want) {
		t.Fatal(look)
	}
	if out := guest.do("POST", "/api/gift/cover", map[string]any{"code": code}, 200); out["status"] != "waits" || out["cover"] != "" {
		t.Fatal(out)
	}

	// Somebody new comes with it.
	guest.do("POST", "/api/auth/register", map[string]any{"username": "carol", "password": "a long password", "gift": code, "invite": "X"}, 400)
	me := guest.do("POST", "/api/auth/register", map[string]any{"username": "carol", "password": "a long password", "gift": code}, 200)
	if me["role"] != "tenant" {
		t.Fatal(me)
	}
	o := guest.do("GET", "/api/shop/orders", nil, 200)["orders"].([]any)[0].(map[string]any)
	if o["gift"] != true || o["cash"] != 0.0 || o["status"] != "queued" {
		t.Fatal(o)
	}
	if out := guest.do("POST", "/api/shop/orders/"+o["id"].(string)+"/cancel", map[string]any{}, 409); out["code"] != "gift_order" {
		t.Fatal(out)
	}
	f.user.do("POST", "/api/shop/gifts/"+g["id"].(string)+"/return", map[string]any{}, 409)
	list := f.user.do("GET", "/api/shop/gifts", nil, 200)["gifts"].([]any)
	if v := list[0].(map[string]any); v["status"] != "redeemed" || v["code"] != nil || v["tail"] != code[15:] {
		t.Fatal(v)
	}
	// The administrator sees who has it, and who gets the money back.
	detail := f.boss.do("GET", "/api/admin/shop/orders/"+o["id"].(string), nil, 200)
	if v := detail["gift"].(map[string]any); v["buyer"] != "alice" || v["cash"] != 6800.0 || v["tail"] != code[15:] {
		t.Fatal(detail)
	}
	sold := f.boss.do("GET", giftPath+"/sold", nil, 200)["gifts"].([]any)[0].(map[string]any)
	if sold["buyer"] != "alice" || sold["user"] != "carol" || sold["code"] != nil {
		t.Fatal(sold)
	}
	f.boss.do("POST", "/api/admin/shop/orders/"+o["id"].(string)+"/cancel", map[string]any{"note": ""}, 200)
	f.cash(t, 100000)

	// The same window as for coupons, for somebody who has an account.
	g = f.user.do("POST", "/api/shop/gifts", f.gift(id, 6800), 200)
	look = guest.do("POST", "/api/shop/redeem/look", map[string]any{"code": g["code"]}, 200)
	if look["kind"] != "gift" || look["coupon"] != nil || look["gift"].(map[string]any)["waits"] != true {
		t.Fatal(look)
	}
	for range 2 {
		got := guest.do("POST", "/api/shop/redeem", map[string]any{"code": g["code"], "idem": "a"}, 200)
		if got["kind"] != "gift" || got["order"].(map[string]any)["status"] != "queued" || got["order"].(map[string]any)["tenantId"] != nil {
			t.Fatal(got)
		}
	}
	g = f.user.do("POST", "/api/shop/gifts", f.gift(id, 6800), 200)
	guest.do("POST", "/api/shop/gifts/"+g["id"].(string)+"/return", map[string]any{}, 404)
	f.user.do("POST", "/api/shop/gifts/"+g["id"].(string)+"/return", map[string]any{}, 200)
	f.cash(t, 93200)

	// The words of coupons still work beside it.
	f.boss.do("PUT", couponPath+"/open", map[string]any{"open": 2, "version": 0}, 200)
	f.boss.do("POST", couponPath+"/kinds", map[string]any{"way": "code", "code": "ABCDEFGHJKMNPQRS", "name": "长口令", "amount": 500, "min": 0, "days": 14, "all": true, "total": 100, "perUser": 1, "version": 1}, 200)
	if look = guest.do("POST", "/api/shop/redeem/look", map[string]any{"code": "abcdefghjkmnpqrs"}, 200); look["kind"] != "coupon" || look["gift"] != nil {
		t.Fatal(look)
	}
	f.boss.do("PUT", couponPath+"/open", map[string]any{"open": 0, "version": f.couponVersion()}, 200)

	// Closed again. What was sold can be redeemed, and once that is over nothing is left to see.
	last := f.user.do("POST", "/api/shop/gifts", f.gift(id, 6800), 200)
	f.openGifts(0)
	if shop, _ = f.sees(t); shop["gifts"] != nil || shop["redeem"] != true || shop["giftCodes"] != true {
		t.Fatal(shop)
	}
	guest.do("POST", "/api/shop/redeem", map[string]any{"code": last["code"], "idem": "b"}, 200)
	bob := f.at(t, "198.51.100.30")
	f.authFixture.user(t, "bob", false)
	bob.login("bob", "right-password", 200)
	if got := slices.Sorted(maps.Keys(bob.do("GET", "/api/shop", nil, 200))); !slices.Equal(got, closed) {
		t.Fatal(got, closed)
	}
}

func TestGiftBatchesOverHTTP(t *testing.T) {
	f := newShopServer(t)
	id := f.plus(6800)
	f.openGifts(1)
	type body = map[string]any
	f.boss.do("POST", giftPath+"/batches", body{"productId": id, "count": 3, "note": "论坛", "idem": "a", "version": f.giftVersion()}, 200)
	all := f.boss.do("GET", giftPath, nil, 200)
	batch := all["batches"].([]any)[0].(map[string]any)
	if batch["count"] != 3.0 || batch["readable"] != 3.0 || batch["note"] != "论坛" {
		t.Fatal(batch)
	}
	where := giftPath + "/batches/" + batch["id"].(string)
	codes := f.boss.do("GET", where, nil, 200)["gifts"].([]any)
	one := codes[0].(map[string]any)["id"].(string)
	// Nothing changes because a request left something out.
	for _, c := range []struct {
		method, path string
		good         body
	}{
		{"PUT", giftPath + "/open", body{"open": 0, "version": 0}},
		{"POST", giftPath + "/batches", body{"productId": id, "count": 1, "note": "", "version": 0}},
		{"PUT", where + "/disabled", body{"disabled": true, "version": 0}},
		{"PUT", giftPath + "/codes/" + one + "/disabled", body{"disabled": true, "version": 0}},
	} {
		for key := range c.good {
			bad := maps.Clone(c.good)
			delete(bad, key)
			f.boss.do(c.method, c.path, bad, 400)
		}
		if c.path == giftPath+"/batches" {
			c.good["idem"] = "b"
		}
		if out := f.boss.do(c.method, c.path, c.good, 409); out["code"] != "gifts_changed" {
			t.Fatal(out)
		}
	}
	if now := f.boss.do("GET", giftPath, nil, 200); !reflect.DeepEqual(now, all) {
		t.Fatal(now)
	}
	out := f.boss.do("POST", where+"/export", body{}, 200)
	if list := out["codes"].([]any); len(list) != 3 || out["note"] != "论坛" {
		t.Fatal(out)
	}
	f.boss.do("PUT", where+"/disabled", body{"disabled": true, "version": f.giftVersion()}, 200)
	if got := f.user.do("POST", "/api/shop/redeem", body{"code": out["codes"].([]any)[0], "idem": "x"}, 409); got["code"] != "gift_disabled" {
		t.Fatal(got)
	}
	f.boss.do("GET", giftPath+"/batches/nothing", nil, 404)
}

func TestGuessingGiftsIsLimited(t *testing.T) {
	f := newShopServer(t)
	id := f.plus(6800)
	f.fund(100000)
	guest := f.at(t, "198.51.100.7") // the same place as the user
	wrong := map[string]any{"code": "AAAA-BBBB-CCCC-DDDD"}
	tries := []func(status int){
		func(status int) { guest.do("POST", "/api/gift/look", wrong, status) },
		func(status int) { guest.do("POST", "/api/gift/cover", wrong, status) },
		func(status int) {
			guest.do("POST", "/api/auth/register", map[string]any{"username": "carol", "password": "a long password", "gift": "AAAABBBBCCCCDDDD"}, status)
		},
		func(status int) { f.user.do("POST", "/api/shop/redeem/look", wrong, status) },
		func(status int) {
			f.user.do("POST", "/api/shop/redeem", map[string]any{"code": "AAAABBBBCCCCDDDD", "idem": "a"}, status)
		},
	}
	// Before there is a code nobody loses a try, whether or not the switch is on.
	for _, open := range []int{0, 2} {
		f.openGifts(open)
		for range 15 {
			for _, try := range tries {
				try(400)
			}
		}
	}
	g := f.user.do("POST", "/api/shop/gifts", f.gift(id, 6800), 200)
	for range 15 { // a right one is no guess
		guest.do("POST", "/api/gift/look", map[string]any{"code": g["code"]}, 200)
	}
	for i := range inviteGuesses {
		tries[i%len(tries)](400)
	}
	for _, try := range tries {
		try(429)
	}
	guest.do("POST", "/api/gift/look", map[string]any{"code": g["code"]}, 429)
	f.at(t, "198.51.100.77").do("POST", "/api/gift/look", map[string]any{"code": g["code"]}, 200)
	alerts := fmt.Sprint(f.boss.do("GET", "/api/admin/alerts", nil, 200))
	if !strings.Contains(alerts, "gift_guessing") {
		t.Fatal(alerts)
	}
}

// Whoever registers with a gift counts like any other newcomer from that place.
func TestGiftSignupsAreLimited(t *testing.T) {
	f := newShopServer(t)
	id := f.plus(6800)
	f.fund(100000)
	f.openGifts(2)
	code := func() any { return f.user.do("POST", "/api/shop/gifts", f.gift(id, 6800), 200)["code"] }
	register := func(name, password string, code any, status int) map[string]any {
		t.Helper()
		return f.at(t, "198.51.100.40").do("POST", "/api/auth/register", map[string]any{"username": name, "password": password, "gift": code}, status)
	}
	db, err := sql.Open("sqlite", f.dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	used := func(key string) (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COALESCE((SELECT n FROM auth_limits WHERE key LIKE ?),0)`, key+":%").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// The answers get lost: asking again is no other signup, also after the last one.
	var last any
	for i := range dailySignups {
		last = code()
		first := register(fmt.Sprint("guest", i), "a long password", last, 200)
		for range 3 {
			if again := register(fmt.Sprint("guest", i), "a long password", last, 200); again["tenantId"] != first["tenantId"] || first["tenantId"] == nil {
				t.Fatal(again, first)
			}
		}
		if used("signup") != i+1 || used("invite") != 0 {
			t.Fatal(i, used("signup"), used("invite"))
		}
	}
	register("guest9", "a long password", last, 429)
	fresh := code()
	register("guest9", "a long password", fresh, 429)
	f.at(t, "198.51.100.41").do("POST", "/api/gift/look", map[string]any{"code": fresh}, 200)
	if used("signup") != dailySignups || used("invite") != 0 {
		t.Fatal(used("signup"), used("invite"))
	}
	// Guessing at the password of that user is limited as before.
	for range inviteGuesses {
		if out := register("guest2", "a wrong password", last, 409); out["code"] != "gift_redeemed" {
			t.Fatal(out)
		}
	}
	register("guest2", "a long password", last, 429)

	// Asked again while the first try is still running: one user, one signup.
	for i := range 5 {
		if _, err = db.Exec(`DELETE FROM auth_limits`); err != nil {
			t.Fatal(err)
		}
		name, c, ids := fmt.Sprint("twice", i), code(), [2]any{}
		var wg sync.WaitGroup
		for j := range ids {
			wg.Go(func() { ids[j] = register(name, "a long password", c, 200)["tenantId"] })
		}
		wg.Wait()
		if ids[0] == nil || ids[0] != ids[1] || used("signup") != 1 || used("invite") != 0 {
			t.Fatal(ids, used("signup"), used("invite"))
		}
	}
}

func TestGiftPageSaysNothingAboutTheGift(t *testing.T) {
	f := newShopServer(t)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	plain := get("/gift/").Body.String()
	if strings.Contains(plain, "og:image") || !strings.Contains(plain, `<meta property="og:title" content="你收到一份礼物">`) || !strings.Contains(plain, "noindex") {
		t.Fatal(plain)
	}
	f.Server.publicURL = "https://accts.example.com/"
	w := get("/gift/")
	if !strings.Contains(w.Body.String(), `content="https://accts.example.com/gift.png"`) || w.Header().Get("X-Robots-Tag") != "noindex" || w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w = get("/gift"); w.Code != 302 || w.Header().Get("Location") != "/gift/" {
		t.Fatal(w.Code)
	}
	if w = get("/gift.png"); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatal(w.Code, w.Header())
	}
	for _, cover := range []string{"moon", "birthday", "thanks", "climb", "simple", "newyear"} {
		if w = get("/card-" + cover + ".jpg"); w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" {
			t.Fatal(cover, w.Code, w.Header())
		}
	}
	if w = get("/gift/x"); w.Code != 404 {
		t.Fatal(w.Code)
	}
}

func TestGiftCodesStayOutOfTheLog(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	f := newShopServer(t)
	id := f.plus(6800)
	f.fund(100000)
	f.openGifts(2)
	guest := f.at(t, "198.51.100.20")
	code := f.user.do("POST", "/api/shop/gifts", f.gift(id, 6800), 200)["code"].(string)
	answers := fmt.Sprint(
		guest.do("POST", "/api/gift/look", map[string]any{"code": code + "x"}, 400),
		guest.do("POST", "/api/auth/register", map[string]any{"username": "alice", "password": "a long password", "gift": code}, 409),
		guest.do("POST", "/api/auth/register", map[string]any{"username": "carol", "password": "a long password", "gift": code}, 200),
		f.user.do("POST", "/api/shop/redeem", map[string]any{"code": code, "idem": "a"}, 409),
		f.boss.do("GET", "/api/admin/alerts", nil, 200), f.boss.do("GET", "/api/admin/shop/entries", nil, 200), f.boss.do("GET", "/api/state", nil, 200))
	for _, form := range []string{code, strings.ReplaceAll(code, "-", "")} {
		if strings.Contains(out.String(), form) || strings.Contains(answers, form) {
			t.Fatal("a code got out")
		}
	}
}

func TestGiftCardPrivacy(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	f := newShopServer(t)
	p := f.plus(1000)
	f.fund(3000)
	guest := f.at(t, "198.51.100.72")
	card := map[string]any{"cover": "birthday", "to": "小满", "text": "私人祝福"}
	body := f.gift(p, 1000, map[string]any{"card": card})
	f.user.do("POST", "/api/shop/gifts", body, 409)
	f.openGifts(2)
	g := f.user.do("POST", "/api/shop/gifts", body, 200)
	id := g["id"].(string)
	code := map[string]any{"code": g["code"]}
	path := giftPath + "/sold/" + id + "/card"
	sold := func() map[string]any {
		return f.boss.do("GET", giftPath+"/sold", nil, 200)["gifts"].([]any)[0].(map[string]any)
	}
	f.boss.do("POST", path, map[string]any{"action": "view"}, 409)
	if v := guest.do("POST", "/api/gift/cover", code, 200); len(v) != 2 || v["cover"] != "birthday" {
		t.Fatal(v)
	}
	if v := guest.do("POST", "/api/gift/look", code, 200); !reflect.DeepEqual(v["card"], card) {
		t.Fatal(v)
	}
	if v := sold(); v["report"] != nil || v["card"] != nil {
		t.Fatal(v)
	}
	guest.do("POST", "/api/gift/report", map[string]any{"code": g["code"], "card": card}, 200)
	v := sold()
	if v["report"] == nil || strings.Contains(fmt.Sprint(v), "私人祝福") {
		t.Fatal(v)
	}
	pending := f.boss.do("GET", giftPath, nil, 200)["reports"].([]any)
	if len(pending) != 1 || pending[0].(map[string]any)["report"] != v["report"] || strings.Contains(fmt.Sprint(pending), "私人祝福") {
		t.Fatal(pending)
	}
	in := map[string]any{"report": v["report"], "action": "view"}
	f.user.do("POST", path, in, 403)
	if got := f.boss.do("POST", path, in, 200); !reflect.DeepEqual(got, card) {
		t.Fatal(got)
	}
	in["action"] = "keep"
	f.boss.do("POST", path, in, 200)
	if v := f.boss.do("GET", giftPath, nil, 200); v["reports"] != nil {
		t.Fatal("reviewed card still pending")
	}
	edit := "/api/shop/gifts/" + id + "/card"
	f.user.do("POST", edit, map[string]any{"card": map[string]any{"text": "新祝福"}}, 200)
	f.openGifts(0)
	f.user.do("POST", edit, map[string]any{"card": card}, 409)
	if v := guest.do("POST", "/api/gift/look", code, 200); v["card"].(map[string]any)["text"] != "新祝福" {
		t.Fatal(v)
	}
	guest.do("POST", "/api/auth/register", map[string]any{"username": "carol", "password": "a long password", "gift": g["code"]}, 200)
	if v := guest.do("POST", "/api/gift/cover", code, 200); v["status"] != "taken" || v["cover"] != "" {
		t.Fatal(v)
	}
	guest.do("POST", "/api/gift/look", code, 409)
	if strings.Contains(logs.String(), "私人祝福") || strings.Contains(logs.String(), "新祝福") {
		t.Fatal("logged greeting")
	}
	f.cash(t, 2000)
}
