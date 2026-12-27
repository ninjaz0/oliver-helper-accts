package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func adminWithCodes(t *testing.T) (f *authFixture, code func() string) {
	f = newAuthFixture(t)
	f.user(t, "boss", true)
	b := f.at(t, "198.51.100.1")
	b.login("boss", "right-password", 200)
	seed := b.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	b.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, seed, f.now)}, 200)
	return f, func() string {
		f.now = f.now.Add(10 * time.Minute)
		return testTOTP(t, seed, f.now)
	}
}

func TestWrongCodesOfAnAdministrator(t *testing.T) {
	f, code := adminWithCodes(t)
	// Like the page, it solves a puzzle when it is asked to.
	try := func(b *browser, code string, status int) (out map[string]any) {
		t.Helper()
		in := map[string]string{"username": "boss", "password": "right-password", "code": code}
		raw, _ := json.Marshal(in)
		r := httptest.NewRequest("POST", "https://accts.test/api/auth/login", bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = b.ip + ":5000"
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if out["code"] == "challenge_required" {
			in["challenge"] = out["challenge"].(string)
			in["answer"] = solve(t, in["challenge"])
			out = b.do("POST", "/api/auth/login", in, status)
		} else if w.Code != status {
			t.Fatalf("%d, want %d: %s", w.Code, status, w.Body)
		}
		if status == 403 && out["code"] != "totp_invalid" {
			t.Fatal(out)
		}
		return out
	}
	desktop := func(b *browser) {
		t.Helper()
		b.do("POST", "/agent/v1/login", map[string]string{"username": "boss", "password": "right-password", "name": "Mac"}, 200)
	}
	alerts := func() (n int) {
		list, err := f.store.Alerts(50)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range list {
			if a.Kind == "totp_guessing" {
				n++
			}
		}
		return n
	}
	// Somebody who mistypes now and then is never stopped, for days.
	home := f.at(t, "198.51.100.1")
	for range 8 {
		for range 3 {
			try(home, "000000", 403)
		}
		try(home, code(), 200)
	}
	// Nor is somebody who signs in on many computers.
	for range 8 {
		desktop(home)
	}
	try(home, code(), 200)
	if alerts() != 0 {
		t.Fatal("alert for nothing")
	}

	// A sign-in of the desktop client leaves the count of the website.
	away := f.at(t, "203.0.113.1")
	for range 4 {
		try(away, "000000", 403)
	}
	desktop(away)
	try(away, "000000", 403)
	if out := try(away, "000000", 429); out["code"] != "too_many_attempts" {
		t.Fatal(out)
	}
	for i := range totpTries - 5 {
		try(f.at(t, fmt.Sprint("203.0.113.", 10+i)), "000000", 403)
	}
	if alerts() != 1 {
		t.Fatal(alerts())
	}
	try(f.at(t, "203.0.113.90"), code(), 429)
	// The key still opens the console.
	key := f.at(t, "198.51.100.9")
	key.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	f.now = f.now.Add(24 * time.Hour)
	try(f.at(t, "203.0.113.91"), code(), 200)
}

// totpTries is the number of wrong codes that an administrator has a day.
const totpTries = 20

func TestTemporaryPasswordOfAnAdministrator(t *testing.T) {
	f := newAuthFixture(t)
	boss, alice := f.user(t, "boss", true), f.user(t, "alice", false)
	key := f.at(t, "198.51.100.1")
	key.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	replace := func(id, name string) *browser {
		t.Helper()
		temp := key.do("POST", "/api/tenants/"+id+"/reset-password", map[string]bool{"logoutDevices": false}, 200)["password"].(string)
		b := f.at(t, "198.51.100.2")
		if out := b.login(name, temp, 200); out["restricted"] != store.RestrictPassword {
			t.Fatal(out)
		}
		b.do("POST", "/api/auth/password", map[string]any{"old": temp, "new": "another-good-one-" + name, "logoutDevices": false}, 200)
		return b
	}
	b := replace(boss, "boss")
	if out := b.do("GET", "/api/auth/me", nil, 200); out["restricted"] != store.RestrictTOTP {
		t.Fatal(out)
	}
	if out := b.do("GET", "/api/state", nil, 403); out["code"] != "totp_setup_required" {
		t.Fatal(out)
	}
	seed := b.do("POST", "/api/auth/totp/start", nil, 200)["secret"].(string)
	b.do("POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, seed, f.now)}, 200)
	b.do("GET", "/api/state", nil, 200)
	// With codes, and for a user, the new password is all it takes.
	f.now = f.now.Add(time.Minute)
	temp := key.do("POST", "/api/tenants/"+boss+"/reset-password", map[string]bool{"logoutDevices": false}, 200)["password"].(string)
	b.do("POST", "/api/auth/login", map[string]string{"username": "boss", "password": temp, "code": testTOTP(t, seed, f.now)}, 200)
	b.do("POST", "/api/auth/password", map[string]any{"old": temp, "new": "one-more-good-one", "logoutDevices": false}, 200)
	b.do("GET", "/api/state", nil, 200)
	replace(alice, "alice").do("GET", "/api/state", nil, 200)
}

func TestSignupTriesPerPlace(t *testing.T) {
	f := newAuthFixture(t)
	f.user(t, "taken", false)
	key := f.at(t, "198.51.100.1")
	key.do("POST", "/api/auth/login", map[string]string{"key": "test-admin"}, 200)
	code := key.do("POST", "/api/admin/shop/invites", map[string]any{"note": "x", "maxUses": 2}, 200)["code"].(string)
	in := func(name string) map[string]string {
		return map[string]string{"username": name, "password": "a decent secret", "invite": code}
	}
	// A name that is taken costs neither the invitation nor one of the day's users.
	b := f.at(t, "203.0.113.50")
	for range 5 {
		if out := b.do("POST", "/api/auth/register", in("taken"), 409); out["code"] != "username_taken" {
			t.Fatal(out)
		}
	}
	b.do("POST", "/api/auth/register", in("newbie"), 200)
	for range signupTries - 6 {
		b.do("POST", "/api/auth/register", in("taken"), 409)
	}
	b.do("POST", "/api/auth/register", in("late"), 429)
	f.at(t, "203.0.113.51").do("POST", "/api/auth/register", in("late"), 200)
	f.now = f.now.Add(time.Hour)
	b.do("POST", "/api/auth/register", in("taken"), 400)
}

// A user's refresh reads what is older than half a minute, a few times a minute.
// An administrator can always have it read now.
func TestRefreshByAUser(t *testing.T) {
	reads := 0
	f := newGatewayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		reads++
		io.WriteString(w, `{"plan_type":"plus","rate_limit":{"allowed":true,"primary_window":{"limit_window_seconds":18000,"used_percent":1}}}`)
	})
	id, _, _, err := f.store.UpsertAccount(store.AccountUpsertInput{Email: "pool@example.test", ChatGPTAccountID: "p", ChatGPTUserID: "u", PlanType: "plus", DispatchMode: store.GrantShare, SetDispatchMode: true,
		ATExpiresAt: time.Now().Add(time.Hour).Unix(), Bundle: vault.TokenBundle{AccessToken: makeTestJWT("pool@example.test", time.Now().Add(time.Hour).Unix()), RefreshToken: "pool-rt", ChatGPTAccountID: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := f.store.CreatePool("p", "", []string{id}, "platform")
	if err == nil {
		err = f.store.UpdateTenant(f.device.TenantID, store.TenantInput{Name: "Gateway", MaxDevices: 3, MaxSharedGrants: 2, Pools: []store.TenantPoolInput{{PoolID: pool}}}, "platform")
	}
	if err == nil {
		err = f.store.CreateSession(f.sessionHash("user"), "tenant", f.device.TenantID, time.Hour)
	}
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f.store.SetClock(func() time.Time { return now })
	refresh := func(session, query string, want int) {
		t.Helper()
		out := exclusiveRequest(t, f, "POST", "/api/portal/check-usage"+query, session, map[string]any{"force": true}, 200)
		if out["ok"] != true || out["failed"] != 0.0 || reads != want {
			t.Fatal(reads, want, out)
		}
	}
	refresh("user", "", 1)
	refresh("user", "", 1) // half a minute has not passed
	for want := 2; want <= 3; want++ {
		now = now.Add(31 * time.Second)
		refresh("user", "", want)
	}
	now = now.Add(31 * time.Second)
	refresh("user", "", 3) // the fifth time within a minute of the limiter
	for want := 4; want <= 6; want++ {
		refresh("admin-session", "?tenantId="+f.device.TenantID, want)
	}
}

func TestReleaseFilesAreHashedOnce(t *testing.T) {
	dir := t.TempDir()
	h := &releaseHost{Server: &Server{releasesDir: dir}, verified: map[string]*verifiedObject{}}
	path := filepath.Join(dir, "a")
	old := time.Now().Add(-time.Hour)
	write := func(data string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	digest := func() (string, bool) {
		f, err := os.Open(path)
		if err != nil {
			t.Error(err)
			return "", false
		}
		defer f.Close()
		fi, _ := f.Stat()
		var before time.Time
		if v := h.verified[path]; v != nil {
			// The clock on Windows may not move between two reads.
			v.checked = v.checked.Add(-time.Nanosecond)
			before = v.checked
		}
		sum, err := h.digest(f, fi)
		if err != nil {
			t.Error(err)
		}
		return sum, !h.verified[path].checked.Equal(before)
	}
	want := func(data string, reads bool) {
		t.Helper()
		if sum, read := digest(); sum != hexSum([]byte(data)) || read != reads {
			t.Fatal(data, sum, read)
		}
	}
	settle := func() { time.Sleep(1100 * time.Millisecond) } // see changedAt
	write("first", old)
	want("first", true)
	if runtime.GOOS == "linux" {
		want("first", true) // it was written just now
		settle()
		want("first", true)
	}
	want("first", false)
	h.verified[path].checked = time.Now().Add(-releaseTrust)
	want("first", true) // once in a while
	want("first", false)
	write("other", old.Add(time.Second)) // of the same size
	want("other", true)
	if runtime.GOOS == "linux" {
		settle()
		want("other", true)
		want("other", false)
		write("third", old.Add(time.Second)) // and of the same time
		want("third", true)
	}
	var wg sync.WaitGroup
	write("many!", old.Add(time.Minute))
	for range 50 {
		wg.Go(func() {
			f, err := os.Open(path)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			fi, _ := f.Stat()
			if sum, err := h.digest(f, fi); err != nil || sum != hexSum([]byte("many!")) {
				t.Error(sum, err)
			}
		})
	}
	wg.Wait()
}
