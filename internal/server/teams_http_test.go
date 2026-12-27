package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const teamPath = "/api/admin/shop/teams"

func (f *shopServer) teamVersion() float64 {
	return f.boss.do("GET", teamPath, nil, 200)["version"].(float64)
}

func (f *shopServer) openTeams(open int) {
	f.boss.do("PUT", teamPath+"/open", map[string]any{"open": open, "version": f.teamVersion()}, 200)
}

func (f *shopServer) teamOffer(product string, more map[string]any, status int) map[string]any {
	body := map[string]any{"active": true, "price": 6100, "need": 2, "hours": 24, "total": 0, "version": f.teamVersion()}
	maps.Copy(body, more)
	return f.boss.do("PUT", teamPath+"/offers/"+product, body, status)
}

func teamBody(product string, price int, code string) map[string]any {
	return map[string]any{"productId": product, "price": price, "code": code, "offer": 1, "idem": store.NewID("t"), "seen": map[string]any{"after": "", "version": 1}}
}

func TestTeamsOverHTTP(t *testing.T) {
	f := newShopServer(t)
	id := f.plus(6800)
	f.fund(100000)
	shop, _ := f.sees(t)
	closed := slices.Sorted(maps.Keys(shop))
	for method, paths := range map[string][]string{"GET": {"", "/list"}, "PUT": {"/open", "/offers/x"}, "POST": {"/x/end"}} {
		for _, p := range paths {
			f.user.do(method, teamPath+p, map[string]any{}, 403)
		}
	}
	guest := f.at(t, "198.51.100.20")
	guest.do("GET", "/api/shop/teams", nil, 401)
	// Before there is any team, a wrong code is no guess at anything.
	for range inviteGuesses + 2 {
		if out := guest.do("POST", "/api/team/look", map[string]any{"code": "AAAAAAAAAAAA"}, 400); out["code"] != "team_invalid" {
			t.Fatal(out)
		}
	}
	guest.do("POST", "/api/auth/register", map[string]any{"username": "early", "password": "correct horse", "team": "AAAAAAAAAAAA"}, 400)
	if out := f.user.do("POST", "/api/shop/teams", teamBody(id, 6100, ""), 409); out["code"] != "teams_closed" {
		t.Fatal(out)
	}
	for _, missing := range []string{"active", "price", "need", "hours", "total", "version"} {
		f.teamOffer(id, map[string]any{missing: nil}, 400)
	}
	f.teamOffer(id, map[string]any{"price": 6800}, 400)
	f.teamOffer(id, nil, 200)
	if shop, _ = f.sees(t); !reflect.DeepEqual(slices.Sorted(maps.Keys(shop)), closed) || shop["products"].([]any)[0].(map[string]any)["team"] != nil {
		t.Fatal(shop)
	}
	f.openTeams(2)
	shop, _ = f.sees(t)
	if deal := shop["products"].([]any)[0].(map[string]any)["team"].(map[string]any); deal["price"] != 6100.0 || deal["need"] != 2.0 || deal["hours"] != 24.0 || deal["offer"] != 1.0 || deal["base"] != 6800.0 || deal["baseName"] != "普通价" {
		t.Fatal(deal)
	}

	body := teamBody(id, 6100, "")
	v, again := f.user.do("POST", "/api/shop/teams", body, 200), f.user.do("POST", "/api/shop/teams", body, 200)
	if !reflect.DeepEqual(v, again) || v["status"] != "waiting" || v["in"] != true || v["started"] != true {
		t.Fatal(v, again)
	}
	f.cash(t, 93900)
	code := v["code"].(string)
	shop, _ = f.sees(t)
	if shop["hasTeams"] != true || len(shop["teams"].([]any)) != 1 {
		t.Fatal(shop)
	}
	// What a stranger with the link gets to know: no names, no numbers.
	cover := guest.do("POST", "/api/team/look", map[string]any{"code": strings.ToLower(code)}, 200)
	if got := slices.Sorted(maps.Keys(cover)); !reflect.DeepEqual(got, []string{"code", "days", "endsAt", "list", "name", "need", "now", "people", "plan", "price", "status"}) || cover["list"] != 6800.0 {
		t.Fatal(got, cover)
	}
	if p := cover["people"].([]any)[0].(map[string]any); len(p) != 1 || len([]rune(p["name"].(string))) != 1 {
		t.Fatal(p)
	}
	guest.do("POST", "/api/auth/register", map[string]any{"username": "bob", "password": "correct horse", "team": code, "invite": "X"}, 400)
	guest.do("POST", "/api/auth/register", map[string]any{"username": "bob", "password": "correct horse", "team": code}, 200)
	if list := guest.do("GET", "/api/shop/teams", nil, 200)["teams"].([]any); len(list) != 0 {
		t.Fatal(list)
	}
	look := guest.do("POST", "/api/shop/teams/look", map[string]any{"code": code}, 200)
	if look["own"] != 6800.0 || look["deal"].(map[string]any)["price"] != 6100.0 || look["in"] != nil || look["list"] != nil {
		t.Fatal(look)
	}
	bob := guest.do("GET", "/api/state", nil, 200)["tenantId"].(string)
	if out := guest.do("POST", "/api/shop/teams", teamBody(id, 6100, code), 409); out["code"] != "insufficient_balance" {
		t.Fatal(out)
	}
	f.boss.do("POST", "/api/admin/shop/wallets/"+bob+"/adjust", map[string]any{"cash": 7000, "reason": "test", "idem": "bob"}, 200)
	if out := guest.do("POST", "/api/shop/teams", teamBody(id, 6100, code), 200); out["status"] != "done" || out["order"] == nil {
		t.Fatal(out)
	}
	orders := guest.do("GET", "/api/shop/orders", nil, 200)["orders"].([]any)
	if len(orders) != 1 || orders[0].(map[string]any)["cash"] != 6100.0 {
		t.Fatal(orders)
	}
	if shop, _ = f.sees(t); shop["teams"] != nil || shop["hasTeams"] != true {
		t.Fatal(shop)
	}

	rows := f.boss.do("GET", teamPath+"/list?status=done", nil, 200)["teams"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["signups"] != 1.0 || rows[0].(map[string]any)["paid"] != 12200.0 {
		t.Fatal(rows)
	}
	next := f.user.do("POST", "/api/shop/teams", map[string]any{"productId": id, "price": 6100, "code": "", "offer": 1, "idem": "next", "seen": nil}, 200)
	f.boss.do("POST", teamPath+"/"+next["id"].(string)+"/end", map[string]any{}, 200)
	f.cash(t, 93900)
	last := f.user.do("POST", "/api/shop/teams", map[string]any{"productId": id, "price": 6100, "code": "", "offer": 1, "idem": "last", "seen": nil}, 200)
	f.user.do("POST", "/api/shop/teams/"+last["id"].(string)+"/leave", map[string]any{"seat": last["seat"]}, 200)
	f.cash(t, 93900)
	guest.do("POST", "/api/shop/teams/"+last["id"].(string)+"/leave", map[string]any{"seat": last["seat"]}, 404)
	// After the product is gone a stranger still learns nothing more.
	f.boss.do("DELETE", "/api/admin/shop/products/"+id, map[string]any{"version": 1}, 200)
	bare := f.at(t, "198.51.100.30").do("POST", "/api/team/look", map[string]any{"code": code}, 200)
	if got := slices.Sorted(maps.Keys(bare)); !reflect.DeepEqual(got, []string{"code", "days", "endsAt", "name", "need", "now", "people", "plan", "price", "status"}) {
		t.Fatal(got)
	}
}

// A code that is wrong counts, one that is right does not, and both sides share the
// limit with invitations and gift codes.
func TestGuessingTeams(t *testing.T) {
	f := newShopServer(t)
	id := f.plus(6800)
	f.fund(100000)
	f.openTeams(2)
	f.teamOffer(id, nil, 200)
	code := f.user.do("POST", "/api/shop/teams", teamBody(id, 6100, ""), 200)["code"]
	guest := f.at(t, "198.51.100.21")
	for range inviteGuesses * 2 {
		guest.do("POST", "/api/team/look", map[string]any{"code": code}, 200)
	}
	for range inviteGuesses {
		guest.do("POST", "/api/team/look", map[string]any{"code": "AAAAAAAAAAAA"}, 400)
	}
	guest.do("POST", "/api/team/look", map[string]any{"code": code}, 429)
	guest.do("POST", "/api/auth/register", map[string]any{"username": "bob", "password": "correct horse", "team": code}, 429)
	f.at(t, "198.51.100.22").do("POST", "/api/team/look", map[string]any{"code": code}, 200)
}

func TestPayingForATeamOverHTTP(t *testing.T) {
	f := newShopServer(t)
	id := f.plus(6800)
	f.openTeams(2)
	f.teamOffer(id, nil, 200)
	buy := map[string]any{"productId": id, "parentId": "", "price": 6100, "seen": nil, "team": map[string]any{"code": "", "offer": 1}}
	stale := map[string]any{"productId": id, "parentId": "", "price": 6100, "seen": nil, "team": map[string]any{"code": ""}}
	if out := f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": 6100, "idem": "stale", "buy": stale}, 409); out["code"] != "team_changed" {
		t.Fatal(out)
	}
	out := f.user.do("POST", "/api/wallet/topups", map[string]any{"amount": 6100, "idem": "pay", "buy": buy}, 200)
	top := out["topup"].(map[string]any)
	if p := top["purchase"].(map[string]any); p["team"] != "new" || p["price"] != 6100.0 {
		t.Fatal(top)
	}
	no := top["no"].(string)
	if _, err := f.store.CreditTopup(store.Payment{No: no, Provider: "zpay", ProviderNo: "Z1", Amount: 6100}); err != nil {
		t.Fatal(err)
	}
	p := f.user.do("GET", "/api/wallet/topups/"+no, nil, 200)["purchase"].(map[string]any)
	list := f.user.do("GET", "/api/shop/teams", nil, 200)["teams"].([]any)
	if len(list) != 1 || p["status"] != "placed" || p["team"] != list[0].(map[string]any)["code"] {
		t.Fatal(p, list)
	}
	// Clients of computers cannot buy like this.
	if out := fmt.Sprint(f.user.do("POST", "/api/shop/orders", map[string]any{"productId": id, "price": 6100, "idem": "x", "team": map[string]any{}}, 400)); out == "" {
		t.Fatal(out)
	}
}

// Many people behind one address open a link at the same moment.
func TestRightCodesAtOnce(t *testing.T) {
	f := newShopServer(t)
	id := f.plus(6800)
	f.fund(100000)
	f.openTeams(2)
	f.openGifts(2)
	f.teamOffer(id, nil, 200)
	team := f.user.do("POST", "/api/shop/teams", teamBody(id, 6100, ""), 200)["code"]
	gift := f.user.do("POST", "/api/shop/gifts", f.gift(id, 6800), 200)["code"]
	guest := f.at(t, "198.51.100.40")
	ask := func(path string, code any, n int) map[int]int {
		var mu sync.Mutex
		var wg sync.WaitGroup
		got := map[int]int{}
		for range n {
			wg.Go(func() {
				status := guest.answer(path, map[string]any{"code": code})
				mu.Lock()
				got[status]++
				mu.Unlock()
			})
		}
		wg.Wait()
		return got
	}
	for path, code := range map[string]any{"/api/team/look": team, "/api/gift/look": gift, "/api/gift/cover": gift} {
		if got := ask(path, code, 40); got[200] != 40 {
			t.Fatal(path, got)
		}
	}
	// Nor does a right one hide wrong ones, or make room for more of them.
	for path, code := range map[string]any{"/api/team/look": "AAAAAAAAAAAA"} {
		if got := ask(path, code, 60); got[400] != inviteGuesses || got[429] != 60-inviteGuesses {
			t.Fatal(path, got)
		}
	}
	for path, code := range map[string]any{"/api/team/look": team, "/api/gift/look": gift} {
		if got := ask(path, code, 5); got[429] != 5 {
			t.Fatal(path, got)
		}
	}
	guest = f.at(t, "198.51.100.41")
	if got := ask("/api/gift/look", "AAAA-BBBB-CCCC-DDDD", 60); got[400] != inviteGuesses || got[429] != 60-inviteGuesses {
		t.Fatal(got)
	}
}

// answer may be used by several goroutines, other than do.
func (b *browser) answer(path string, body any) int {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", "https://accts.test"+path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = b.ip + ":5000"
	w := httptest.NewRecorder()
	b.h.ServeHTTP(w, r)
	return w.Code
}
