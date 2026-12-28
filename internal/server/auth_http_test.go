package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/bits"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// testTOTP is an independent RFC 6238 calculation.
func testTOTP(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	var c [8]byte
	binary.BigEndian.PutUint64(c[:], uint64(at.Unix()/30))
	m := hmac.New(sha1.New, key)
	m.Write(c[:])
	sum := m.Sum(nil)
	o := sum[19] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[o:])&0x7fffffff)%1000000)
}

// browser is one person at one address with a cookie jar of one cookie.
type browser struct {
	t      *testing.T
	h      http.Handler
	ip     string
	cookie string
}

func (b *browser) do(method, path string, body any, status int) map[string]any {
	b.t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(method, "https://accts.test"+path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "/agent/") {
		r.Header.Set(buildHeader, "700")
	}
	r.RemoteAddr = b.ip + ":5000"
	if b.cookie != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: b.cookie})
	}
	w := httptest.NewRecorder()
	b.h.ServeHTTP(w, r)
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookieName {
			b.cookie = c.Value
		}
	}
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != status {
		b.t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	return out
}

func (b *browser) login(user, pass string, status int) map[string]any {
	b.t.Helper()
	return b.do("POST", "/api/auth/login", map[string]string{"username": user, "password": pass}, status)
}

type authFixture struct {
	*gatewayFixture
	now time.Time
	h   http.Handler
}

func newAuthFixture(t *testing.T) *authFixture {
	f := &authFixture{gatewayFixture: newGatewayFixture(t, nil), now: time.Now().Truncate(time.Second)}
	f.store.SetClock(func() time.Time { return f.now })
	f.h = f.Handler()
	return f
}

func (f *authFixture) at(t *testing.T, ip string) *browser {
	return &browser{t: t, h: f.h, ip: ip}
}

func (f *authFixture) user(t *testing.T, name string, admin bool) string {
	t.Helper()
	id, err := f.store.CreateTenant(store.TenantInput{Name: name, Username: name, Password: "right-password", IsAdmin: &admin}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestLoginLimitPerPlaceDoesNotLockTheOwner(t *testing.T) {
	f := newAuthFixture(t)
	f.user(t, "alice", false)
	bad, home := f.at(t, "203.0.113.9"), f.at(t, "198.51.100.7")
	for range 5 {
		bad.login("alice", "wrong-password", 401)
	}
	if out := bad.login("alice", "right-password", 429); out["code"] != "too_many_attempts" {
		t.Fatal(out)
	}
	// The desktop shares the count.
	bad.do("POST", "/agent/v1/login", map[string]string{"username": "Alice ", "password": "right-password", "name": "Mac"}, 429)
	home.login("alice", "right-password", 200)
	for _, wait := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		f.now = f.now.Add(wait - time.Second)
		bad.login("alice", "wrong-password", 429)
		f.now = f.now.Add(time.Second)
		bad.login("alice", "wrong-password", 401)
	}
	f.now = f.now.Add(30 * time.Minute)
	bad.login("alice", "right-password", 200)
	for range 4 {
		bad.login("alice", "wrong-password", 401)
	}
	bad.login("alice", "right-password", 200)
}

func TestLoginLimitPerSource(t *testing.T) {
	f := newAuthFixture(t)
	f.user(t, "alice", false)
	b := f.at(t, "203.0.113.9")
	for i := range 30 {
		b.login(fmt.Sprint("nobody", i), "wrong-password", 401)
		if i == 10 {
			b.login("alice", "right-password", 200) // an own account does not reset it
		}
	}
	b.login("alice", "right-password", 429)
	f.at(t, "203.0.113.10").login("alice", "right-password", 200)
	f.now = f.now.Add(10 * time.Minute)
	b.login("alice", "right-password", 200)
}

func solve(t *testing.T, puzzle string) string {
	t.Helper()
	for i := range 1 << 24 {
		sum := sha256.Sum256([]byte(puzzle + ":" + strconv.Itoa(i)))
		if bits.LeadingZeros32(binary.BigEndian.Uint32(sum[:])) >= puzzleBits {
			return strconv.Itoa(i)
		}
	}
	t.Fatal("no answer")
	return ""
}

func TestLoginGuessedFromManyPlacesAsksForMore(t *testing.T) {
	f := newAuthFixture(t)
	f.user(t, "alice", false)
	home := f.at(t, "198.51.100.7")
	home.login("alice", "right-password", 200)
	for i := range 20 {
		f.at(t, fmt.Sprint("203.0.113.", i)).login("alice", "wrong-password", 401)
	}
	home.login("alice", "right-password", 200) // recently signed in here
	other := f.at(t, "192.0.2.50")
	desktop := map[string]string{"username": "alice", "password": "right-password", "name": "Mac"}
	other.do("POST", "/agent/v1/login", desktop, 403)
	out := other.login("alice", "right-password", 403)
	if out["code"] != "challenge_required" {
		t.Fatal(out)
	}
	puzzle := out["challenge"].(string)
	body := map[string]string{"username": "alice", "password": "right-password", "challenge": puzzle, "answer": "x"}
	other.do("POST", "/api/auth/login", body, 403)
	body["answer"] = solve(t, puzzle)
	other.do("POST", "/api/auth/login", body, 200)
	other.do("POST", "/agent/v1/login", desktop, 200)
	f.at(t, "192.0.2.51").do("POST", "/api/auth/login", body, 403) // once only
	alerts, err := f.store.Alerts(10)
	if err != nil || len(alerts) != 1 || alerts[0].Kind != "account_guessing" || alerts[0].Subject != "alice" {
		t.Fatalf("%+v %v", alerts, err)
	}
}

func TestLoginSourceIgnoresForgedAddresses(t *testing.T) {
	f := newAuthFixture(t)
	f.trustProxy = true
	src := func(peer, forwarded string) string {
		r := httptest.NewRequest("POST", "/", nil)
		r.RemoteAddr = peer
		r.Header.Set("X-Forwarded-For", forwarded)
		return f.loginSource(r)
	}
	for _, tc := range [][3]string{
		{"127.0.0.1:1", "9.9.9.9, 203.0.113.5", "203.0.113.5"},
		{"203.0.113.5:1", "9.9.9.9", "203.0.113.5"}, // straight to the agent listener
		{"[2001:db8:1:2:3::4]:1", "9.9.9.9", "2001:db8:1:2::/64"},
		{"[::ffff:203.0.113.5]:1", "", "203.0.113.5"},
	} {
		if got := src(tc[0], tc[1]); got != tc[2] {
			t.Error(tc, got)
		}
	}
}

func TestAdminKeyLimitAndAlert(t *testing.T) {
	f := newAuthFixture(t)
	b := f.at(t, "203.0.113.9")
	for range 3 {
		b.do("POST", "/api/auth/login", map[string]string{"key": "guess"}, 401)
	}
	b.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 429)
	f.now = f.now.Add(15 * time.Minute)
	b.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	out := b.do("GET", "/api/admin/alerts", nil, 200)
	if n := len(out["alerts"].([]any)); n != 1 {
		t.Fatal(out)
	}
}

func TestAdminSecondFactorAndFreshness(t *testing.T) {
	f := newAuthFixture(t)
	boss, plain := f.user(t, "boss", true), f.user(t, "plain", false)
	b := f.at(t, "198.51.100.7")
	if out := b.login("boss", "right-password", 200); out["restricted"] != "totp" {
		t.Fatal(out)
	}
	b.do("GET", "/api/admin/shop", nil, 403)
	secret := b.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	b.do("POST", "/api/auth/totp/confirm", map[string]string{"code": "000000"}, 403)
	b.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, secret, f.now)}, 200)
	b.do("GET", "/api/admin/shop", nil, 200)
	b.do("POST", "/api/auth/totp/start", nil, 409)

	c := f.at(t, "198.51.100.8")
	if out := c.login("boss", "right-password", 401); out["code"] != "totp_required" {
		t.Fatal(out)
	}
	code := map[string]string{"username": "boss", "password": "right-password", "code": testTOTP(t, secret, f.now)}
	c.do("POST", "/api/auth/login", code, 403) // already used to set it up
	f.now = f.now.Add(30 * time.Second)
	code["code"] = testTOTP(t, secret, f.now)
	c.do("POST", "/api/auth/login", code, 200)

	adjust := map[string]any{"cash": 100, "reason": "x", "idem": "1"}
	path := "/api/admin/shop/wallets/" + plain + "/adjust"
	c.do("POST", path, adjust, 200)
	f.now = f.now.Add(11 * time.Minute)
	if out := c.do("POST", path, adjust, 403); out["code"] != "verify_required" {
		t.Fatal(out)
	}
	update := map[string]any{"name": "plain", "username": "plain", "maxDevices": 3, "isAdmin": false}
	c.do("PATCH", "/api/tenants/"+plain, update, 200)
	update["password"] = "another-password"
	c.do("PATCH", "/api/tenants/"+plain, update, 403)
	update["password"], update["isAdmin"] = "", true
	c.do("PATCH", "/api/tenants/"+plain, update, 403)
	c.do("POST", "/api/tenants", map[string]any{"name": "n", "username": "n2", "password": "some-password", "isAdmin": true}, 403)
	c.do("POST", "/api/auth/verify", map[string]string{"code": testTOTP(t, secret, f.now)}, 200)
	c.do("POST", path, adjust, 200)

	// Two hours without anybody at the desk, whatever the page polls.
	for range 13 {
		f.now = f.now.Add(10 * time.Minute)
		r := httptest.NewRequest("GET", "https://accts.test/api/auth/me", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: c.cookie})
		f.h.ServeHTTP(httptest.NewRecorder(), r)
	}
	c.do("GET", "/api/auth/me", nil, 401)
	k := f.at(t, "198.51.100.9")
	k.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	k.do("POST", "/api/tenants/"+boss+"/reset-totp", nil, 200)
	f.user(t, "otherboss", true)
	other := f.at(t, "198.51.100.11")
	other.login("otherboss", "right-password", 200)
	seed := other.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	other.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, seed, f.now)}, 200)
	k.do("POST", "/api/tenants/"+boss+"/reset-totp", nil, 200)
	if out := f.at(t, "198.51.100.7").login("boss", "right-password", 200); out["restricted"] != "totp" {
		t.Fatal(out)
	}
}

func TestPasswordResetAndChange(t *testing.T) {
	f := newAuthFixture(t)
	id := f.user(t, "alice", false)
	desk := f.at(t, "198.51.100.20")
	login := map[string]string{"username": "alice", "password": "right-password", "name": "Mac"}
	desk.do("POST", "/agent/v1/login", login, 200)
	old := f.at(t, "198.51.100.21")
	old.login("alice", "right-password", 200)
	k := f.at(t, "198.51.100.9")
	k.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	out := k.do("POST", "/api/tenants/"+id+"/reset-password", map[string]bool{"logoutDevices": true}, 200)
	temp := out["password"].(string)
	if out["devicesLeft"] != 0.0 {
		t.Fatal(out)
	}
	if ids, _ := f.store.ListTenantActiveDevices(id); len(ids) != 0 {
		t.Fatal("computer still signed in")
	}
	old.do("GET", "/api/auth/me", nil, 401)
	login["password"] = temp
	desk.do("POST", "/agent/v1/login", login, 403)
	b := f.at(t, "198.51.100.21")
	if out := b.login("alice", temp, 200); out["restricted"] != "password" {
		t.Fatal(out)
	}
	if out := b.do("GET", "/api/shop", nil, 403); out["code"] != "password_change_required" {
		t.Fatal(out)
	}
	change := func(old, next string, status int) {
		t.Helper()
		b.do("POST", "/api/auth/password", map[string]any{"old": old, "new": next}, status)
	}
	change("wrong", "a brand new secret", 403)
	change(temp, "short", 400)
	change(temp, temp, 400)
	change(temp, "a brand new secret", 200)
	b.do("GET", "/api/shop", nil, 200)
	login["password"] = "a brand new secret"
	desk.do("POST", "/agent/v1/login", login, 200)
	hist := b.do("GET", "/api/auth/sessions", nil, 200)
	if len(hist["sessions"].([]any)) != 1 || len(hist["events"].([]any)) < 4 {
		t.Fatal(hist)
	}

	temp = k.do("POST", "/api/tenants/"+id+"/reset-password", map[string]bool{}, 200)["password"].(string)
	f.now = f.now.Add(24 * time.Hour)
	f.at(t, "198.51.100.22").login("alice", temp, 403)
}

func TestRegisterLimits(t *testing.T) {
	f := newAuthFixture(t)
	code, err := f.store.CreateInvite(store.InviteInput{}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	reg := func(b *browser, name, code string, status int) map[string]any {
		b.t.Helper()
		return b.do("POST", "/api/auth/register", map[string]string{"username": name, "password": "a fine long secret", "invite": code}, status)
	}
	b := f.at(t, "203.0.113.9")
	reg(b, "gateway-user", code, 200)
	b.do("GET", "/api/shop", nil, 200)
	reg(b, "gateway-user", code, 409)
	reg(b, "two", code, 200)
	reg(b, "three", code, 200)
	reg(b, "four", code, 429)
	c := f.at(t, "203.0.113.10")
	for range 10 {
		if out := reg(c, "guess", "AAAAAAAAAA", 400); out["code"] != "invite_invalid" {
			t.Fatal(out)
		}
	}
	reg(c, "guess", code, 429)
	f.now = f.now.Add(time.Hour)
	reg(c, "guess", code, 200)
}
