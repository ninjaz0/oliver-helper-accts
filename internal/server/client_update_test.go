package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

type updateServer struct {
	*testing.T
	*gatewayFixture
	http  *httptest.Server
	dir   string
	key   ed25519.PrivateKey
	ahead atomic.Int64      // of the real clock
	users map[string]string // name to tenant
}

func newUpdateServer(t *testing.T) *updateServer {
	t.Helper()
	u := &updateServer{T: t, gatewayFixture: newGatewayFixture(t, nil), dir: t.TempDir(), users: map[string]string{}}
	pub, priv, _ := ed25519.GenerateKey(nil)
	u.key = priv
	u.releasesDir, u.releaseKeys = u.dir, []update.ReleaseKey{{Name: "main", Public: pub}}
	u.store.SetClock(func() time.Time { return time.Now().Add(time.Duration(u.ahead.Load())) })
	for _, name := range []string{"tester", "other"} {
		id, err := u.store.CreateTenant(store.TenantInput{Name: name, Username: name, Password: "password-123456", MaxDevices: 9}, "platform")
		if err != nil {
			t.Fatal(err)
		}
		u.users[name] = id
	}
	u.http = httptest.NewServer(u.Handler())
	t.Cleanup(u.http.Close)
	return u
}

// insider sets or clears the mark of a user, like the form of the console does.
func (u *updateServer) insider(name string, on bool) {
	u.Helper()
	u.must(u.store.UpdateTenant(u.users[name], store.TenantInput{Name: name, Username: name, MaxDevices: 9, Insider: &on}, "platform"))
}

// publish puts a signed release with one file into the folder.
func (u *updateServer) publish(build int, version string) update.Release {
	u.Helper()
	blob := []byte(fmt.Sprintf("program %d", build))
	sum := fmt.Sprintf("%x", sha256.Sum256(blob))
	r := update.Release{Product: update.Product, Version: version, Build: build, PublishedAt: "2026-12-24T00:00:00Z", Notes: "修复",
		Windows: map[string]*update.BundleRelease{"amd64": {Files: []update.FileArtifact{{Path: update.WindowsProgram, SHA256: strings.Repeat("a", 64), Size: 9, Mode: 0o755,
			GzURL: "/downloads/files/" + sum + ".gz", GzSHA256: sum, GzSize: int64(len(blob))}}}}}
	payload, _ := json.Marshal(r)
	signed, err := update.SignRelease(payload, u.key)
	if err != nil {
		u.Fatal(err)
	}
	for p, data := range map[string][]byte{"files/" + sum + ".gz": blob, fmt.Sprintf("signed/%d.json", build): signed} {
		p = filepath.Join(u.dir, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			u.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			u.Fatal(err)
		}
	}
	return r
}

type updateComputer struct {
	u         *updateServer
	id, token string
	build     int
	platform  string // "windows-amd64" unless it says so
}

func (u *updateServer) computer(user string, build int) *updateComputer {
	u.Helper()
	c := &updateComputer{u: u, build: build}
	res, body := c.do("POST", "/agent/v1/login", `{"username":"`+user+`","password":"password-123456","name":"PC","os":"windows","arch":"amd64"}`)
	if res.StatusCode != 200 {
		u.Fatalf("login %d %s", res.StatusCode, body)
	}
	var out struct{ DeviceID, Token string }
	_ = json.Unmarshal(body, &out)
	c.id, c.token = out.DeviceID, out.Token
	return c
}

func (c *updateComputer) header() http.Header {
	h := http.Header{"Content-Type": {"application/json"}}
	if c.token != "" {
		h.Set("Authorization", "Bearer "+c.token)
	}
	if c.build > 0 {
		h.Set(buildHeader, fmt.Sprint(c.build))
		h.Set(platformHeader, cmp.Or(c.platform, "windows-amd64"))
		h.Set(featuresHeader, "client-login")
	}
	return h
}

func (c *updateComputer) do(method, path, body string) (*http.Response, []byte) {
	c.u.Helper()
	req, _ := http.NewRequest(method, c.u.http.URL+path, strings.NewReader(body))
	req.Header = c.header()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.u.Fatal(err)
	}
	defer res.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(res.Body)
	return res, b.Bytes()
}

func (c *updateComputer) wants() clientPolicy {
	c.u.Helper()
	res, body := c.do("GET", "/agent/v1/state", "")
	var out struct{ ClientUpdate *clientPolicy }
	if err := json.Unmarshal(body, &out); err != nil || res.StatusCode != 200 || out.ClientUpdate == nil {
		c.u.Fatalf("%d %s", res.StatusCode, body)
	}
	return *out.ClientUpdate
}

// connects returns the status with which the stream is refused, 101 if not.
func (c *updateComputer) connects(path string) int {
	c.u.Helper()
	ctx, cancel := context.WithTimeout(c.u.Context(), 5*time.Second)
	defer cancel()
	conn, res, err := websocket.Dial(ctx, c.u.http.URL+path, &websocket.DialOptions{HTTPHeader: c.header()})
	if err == nil {
		conn.CloseNow()
		return 101
	}
	if res == nil {
		c.u.Fatal(err)
	}
	return res.StatusCode
}

func (u *updateServer) must(err error) {
	u.Helper()
	if err != nil {
		u.Fatal(err)
	}
}

func TestClientUpdatesAreOffByDefault(t *testing.T) {
	u := newUpdateServer(t)
	u.publish(710, "0.7.1")
	for _, build := range []int{700, 710} {
		c := u.computer("other", build)
		if p := c.wants(); p != (clientPolicy{}) {
			t.Fatalf("%+v", p)
		}
		if got := c.connects("/agent/v2/stream"); got != 101 {
			t.Fatal(got)
		}
	}
	res, err := http.Get(u.http.URL + "/api/releases/policy")
	u.must(err)
	defer res.Body.Close()
	var p clientPolicy
	if json.NewDecoder(res.Body).Decode(&p) != nil || p != (clientPolicy{}) {
		t.Fatalf("%+v", p)
	}
	u.EndOutdatedClients()
}

func TestClientUpdateReachesTestersFirst(t *testing.T) {
	u := newUpdateServer(t)
	u.publish(710, "0.7.1")
	tester, other := u.computer("tester", 700), u.computer("other", 700)
	u.insider("tester", true)
	u.must(u.store.PushClientTest(710, "0.7.1", "x"))
	if p := tester.wants(); p != (clientPolicy{710, true, 600, false}) {
		t.Fatalf("%+v", p)
	}
	if p := other.wants(); p.Build != 0 {
		t.Fatalf("%+v", p)
	}
	res, body := tester.do("GET", "/api/releases/signed/710", "")
	if r, err := update.OpenRelease(body, u.releaseKeys); res.StatusCode != 200 || err != nil || r.Build != 710 {
		t.Fatal(res.StatusCode, err)
	}
	if res, _ := tester.do("GET", "/api/releases/signed/711", ""); res.StatusCode != 404 {
		t.Fatal(res.StatusCode)
	}

	// A lost connection may come back for a while, then the old version is out.
	if got := tester.connects("/agent/v2/stream"); got != 101 {
		t.Fatal(got)
	}
	u.ahead.Add(int64(updateConnect + time.Second))
	if got := tester.connects("/agent/v2/stream"); got != http.StatusUpgradeRequired {
		t.Fatal(got)
	}
	// Everything that gives an account back still works, and so does the state.
	for _, p := range []string{"/agent/v1/stop", "/agent/v1/logout"} {
		c := u.computer("tester", 700)
		if res, body := c.do("POST", p, "{}"); res.StatusCode != 200 {
			t.Fatal(p, res.StatusCode, string(body))
		}
	}
	tester.wants()
	if got := other.connects("/agent/v2/stream"); got != 101 {
		t.Fatal(got)
	}
	// Where the release did not work, the last version may stay.
	if res, body := tester.do("POST", "/agent/v1/update-result", `{"result":"undone","from":700,"build":710,"reason":"新版本启动后意外退出"}`); res.StatusCode != 200 {
		t.Fatal(string(body))
	}
	if got := tester.connects("/agent/v2/stream"); got != 101 {
		t.Fatal(got)
	}
	tester.build = 710
	if res, body := tester.do("POST", "/agent/v1/update-result", `{"result":"updated","from":700,"build":710}`); res.StatusCode != 200 {
		t.Fatal(string(body))
	}
	if got := tester.connects("/agent/v2/stream"); got != 101 {
		t.Fatal(got)
	}
	u.must(u.store.PromoteClient(710, "0.7.1", []string{"windows"}, false, "x"))
	if p := other.wants(); p.Build != 710 {
		t.Fatalf("%+v", p)
	}
}

// Silence may last longer than two minutes, but only where nobody else waits for
// the account, and never beyond the time of an outdated client.
func TestHowLongAComputerMayBeSilent(t *testing.T) {
	u := newUpdateServer(t)
	u.contactGrace = 30 * time.Minute
	u.publish(710, "0.7.1")
	c := u.computer("tester", 700)
	u.insider("tester", true)
	if c.connects("/agent/v2/stream") != 101 { // it says which build it runs
		t.Fatal("not connected")
	}
	dev, err := u.store.LookupActiveDeviceByTokenHash(store.HashSHA256(c.token))
	u.must(err)
	share := store.Verdict{Decision: "active", Mode: store.GrantShare}
	for name, tc := range map[string]struct {
		change func(*store.Verdict)
		want   int64
	}{
		"share":                {func(*store.Verdict) {}, 1800},
		"rental":               {func(v *store.Verdict) { v.Rental = true }, 0},
		"lease of old servers": {func(v *store.Verdict) { v.Mode = store.GrantLease }, 0},
		"own login":            {func(v *store.Verdict) { v.OwnLogin = true }, 86400},
		"paused address":       {func(v *store.Verdict) { v.IPPaused = true }, 0},
		"paused own login":     {func(v *store.Verdict) { v.IPPaused, v.OwnLogin = true, true }, 0},
	} {
		v := share
		tc.change(&v)
		if got := u.graceFor(dev, v); got != tc.want {
			t.Errorf("%s: %d instead of %d", name, got, tc.want)
		}
	}

	u.must(u.store.PushClientTest(710, "0.7.1", "x"))
	since := u.ahead.Load()
	for left, want := range map[time.Duration]int64{updateDeadline: 1800, 40 * time.Minute: 1800, 10 * time.Minute: 600, 0: 0, -time.Hour: 0} {
		u.ahead.Store(since + int64(updateDeadline-left))
		if got := u.graceFor(dev, share); got < want-3 || got > want {
			t.Errorf("%v before the end of the old version: %d instead of %d", left, got, want)
		}
	}
	// Where the release did not work, the old version stays.
	if res, body := c.do("POST", "/agent/v1/update-result", `{"result":"undone","from":700,"build":710,"reason":"x"}`); res.StatusCode != 200 {
		t.Fatal(string(body))
	}
	if got := u.graceFor(dev, share); got != 1800 {
		t.Error("after going back:", got)
	}
	u.contactGrace = 0
	if got := u.graceFor(dev, share); got != 0 {
		t.Error("switched off:", got)
	}
}

func TestMissingBuildRequiresUpgrade(t *testing.T) {
	u := newUpdateServer(t)
	old := &updateComputer{u: u}
	if got := old.connects("/agent/v2/stream"); got != http.StatusUpgradeRequired {
		t.Fatal(got)
	}
	for _, path := range []string{"/agent/v1/login"} {
		for _, build := range []string{"", "0", "-1", "65536", "unknown"} {
			r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
			r.Header.Set(buildHeader, build)
			w := httptest.NewRecorder()
			u.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusUpgradeRequired || !strings.Contains(w.Body.String(), "下载新版") {
				t.Fatal(path, build, w.Code, w.Body.String())
			}
		}
	}
	for _, path := range []string{"/agent/v1/stop", "/agent/v1/logout"} {
		c := u.computer("other", 700)
		c.build = 0
		if res, _ := c.do("POST", path, "{}"); res.StatusCode != 200 {
			t.Fatal(path, res.StatusCode)
		}
	}
}

func TestClientUpdateConsole(t *testing.T) {
	u := newUpdateServer(t)
	u.publish(710, "0.7.1")
	u.publish(720, "0.7.2")
	u.must(os.WriteFile(filepath.Join(u.dir, "signed", "730.json"), []byte("{}"), 0o644))
	call := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		return exclusiveRequest(t, u.gatewayFixture, method, "/api/admin/client-updates"+path, "admin-session", body, want)
	}
	get := func(m map[string]any, keys ...string) any {
		var v any = m
		for _, k := range keys {
			v = v.(map[string]any)[k]
		}
		return v
	}
	c := u.computer("tester", 700)
	old := u.computer("other", 700)
	u.must(u.store.SawClient(old.id, 0, ""))
	c.wants()
	out := call("GET", "", nil, 200)
	releases := out["releases"].([]any)
	if len(releases) != 3 || get(releases[0].(map[string]any), "problem") == nil || get(releases[1].(map[string]any), "version") != "0.7.2" {
		t.Fatalf("%v", releases)
	}
	if get(out, "counts", "current") != 1.0 || get(out, "counts", "legacy") != 1.0 {
		t.Fatalf("%v", out["counts"])
	}
	exclusiveRequest(t, u.gatewayFixture, "GET", "/api/admin/client-updates", "", nil, 401)
	call("POST", "/push", map[string]any{"build": 710, "to": "test"}, 400) // no testers yet
	u.insider("tester", true)
	call("POST", "/push", map[string]any{"build": 730, "to": "test"}, 409)
	call("POST", "/push", map[string]any{"build": 710, "to": "everybody"}, 400)
	out = call("POST", "/push", map[string]any{"build": 710, "to": "test"}, 200)
	if get(out, "policy", "test") != 710.0 || get(out, "counts", "pending") != 1.0 {
		t.Fatalf("%v", out)
	}
	call("POST", "/push", map[string]any{"build": 710, "to": "all"}, 400)
	c.build = 710
	c.wants()
	if res, _ := c.do("POST", "/agent/v1/update-result", `{"result":"updated","from":700,"build":710}`); res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	call("POST", "/push", map[string]any{"build": 710, "to": "all"}, 200)
	out = call("POST", "/hold", map[string]any{}, 200)
	if get(out, "policy", "all") != 0.0 || get(out, "policy", "held") != 710.0 {
		t.Fatalf("%v", out["policy"])
	}

}

// The mark of a user decides, for all of their computers. Without it a computer
// keeps the release that it has and waits for the others.
func TestInsidersGetReleasesFirst(t *testing.T) {
	u := newUpdateServer(t)
	u.publish(710, "0.7.1")
	u.publish(720, "0.7.2")
	u.insider("tester", true)
	a, b := u.computer("tester", 700), u.computer("tester", 700)
	u.must(u.store.PushClientTest(710, "0.7.1", "x"))
	if a.wants().Build != 710 || b.wants().Build != 710 {
		t.Fatal("not all computers")
	}
	a.build = 710
	if p := a.wants(); !p.Beta {
		t.Fatalf("%+v", p)
	}
	u.insider("tester", false)
	u.ahead.Add(int64(24 * time.Hour))
	if p := a.wants(); p != (clientPolicy{Beta: true}) {
		t.Fatalf("%+v", p)
	}
	if p := b.wants(); p != (clientPolicy{}) {
		t.Fatalf("%+v", p)
	}
	for _, c := range []*updateComputer{a, b} {
		if got := c.connects("/agent/v2/stream"); got != 101 {
			t.Fatal("locked out", got)
		}
	}
	// An older release for everybody takes nothing back either.
	u.insider("tester", true)
	b.build = 710
	b.do("POST", "/agent/v1/update-result", `{"result":"updated","from":700,"build":710}`)
	u.must(u.store.PromoteClient(710, "0.7.1", []string{"windows"}, false, "x"))
	if p := a.wants(); p.Beta || p.Build != 710 {
		t.Fatalf("still a test release: %+v", p)
	}
	u.must(u.store.PushClientTest(720, "0.7.2", "x"))
	a.build = 720
	u.insider("tester", false)
	u.ahead.Add(int64(24 * time.Hour))
	if p := a.wants(); p != (clientPolicy{710, true, 600, true}) {
		t.Fatalf("%+v", p)
	}
	if got := a.connects("/agent/v2/stream"); got != 101 {
		t.Fatal("locked out for being ahead", got)
	}
	// A release that is held back was never for everybody.
	u.must(u.store.HoldClientUpdate("x", "x"))
	if p := a.wants(); !p.Beta {
		t.Fatalf("%+v", p)
	}
}

func TestReleaseIsPromotedOnceItWorkedEverywhere(t *testing.T) {
	u := newUpdateServer(t)
	u.publish(710, "0.7.1")
	u.insider("tester", true)
	win := u.computer("tester", 700)
	win.wants()
	both := []string{"darwin", "windows"}
	u.must(u.store.PushClientTest(710, "0.7.1", "x"))
	refused := func(untested bool, why string) {
		t.Helper()
		if err := u.store.PromoteClient(710, "0.7.1", both, untested, "x"); err == nil || !strings.Contains(err.Error(), why) {
			t.Fatal(err)
		}
	}
	refused(true, "还没有 Windows 电脑") // no way around a computer that has not said anything
	win.do("POST", "/agent/v1/update-result", `{"result":"updated","from":700,"build":710}`)
	refused(false, "没有能自动更新的 Mac 电脑")
	mac := &updateComputer{u: u, build: 700}
	res, body := mac.do("POST", "/agent/v1/login", `{"username":"tester","password":"password-123456","name":"Mac","os":"darwin","arch":"arm64"}`)
	if res.StatusCode != 200 {
		t.Fatal(string(body))
	}
	var out struct{ DeviceID, Token string }
	u.must(json.Unmarshal(body, &out))
	mac.id, mac.token = out.DeviceID, out.Token
	mac.wants()
	refused(true, "还没有 Mac 电脑")
	u.insider("tester", false) // then no insider has a Mac
	u.must(u.store.PromoteClient(710, "0.7.1", both, true, "x"))
}

func TestInsiderMarkNeedsAFreshLogin(t *testing.T) {
	u := newUpdateServer(t)
	marked := func() bool {
		yes, err := u.store.IsInsider(u.users["other"])
		u.must(err)
		return yes
	}
	if marked() {
		t.Fatal("marked from the start")
	}
	path := "/api/tenants/" + u.users["other"]
	body := map[string]any{"name": "other", "username": "other", "maxDevices": 9, "insider": true}
	exclusiveRequest(t, u.gatewayFixture, "PATCH", path, "admin-session", body, 200)
	if !marked() {
		t.Fatal("not marked")
	}
	u.ahead.Add(int64(20 * time.Minute))
	body["insider"] = false
	exclusiveRequest(t, u.gatewayFixture, "PATCH", path, "admin-session", body, 403)
	body["insider"] = true // no change needs none
	exclusiveRequest(t, u.gatewayFixture, "PATCH", path, "admin-session", body, 200)
	delete(body, "insider")
	exclusiveRequest(t, u.gatewayFixture, "PATCH", path, "admin-session", body, 200)
	exclusiveRequest(t, u.gatewayFixture, "POST", "/api/tenants", "admin-session", map[string]any{"name": "new", "username": "new", "password": "password-123456", "maxDevices": 1, "insider": true}, 403)
	if !marked() {
		t.Fatal("the mark is gone")
	}
	audits, _, err := u.store.AuditLogsPage(store.HistoryFilter{})
	u.must(err)
	n := 0
	for _, a := range audits {
		if a.Action == "tenant.insider" {
			n++
		}
	}
	if n != 1 {
		t.Fatal(n, "entries in the audit log")
	}
}

func TestBrokenReleaseIsNeverAskedFor(t *testing.T) {
	for name, breakIt := range map[string]func(*updateServer){
		"no description": func(u *updateServer) { u.must(os.Remove(filepath.Join(u.dir, "signed", "710.json"))) },
		"a missing file": func(u *updateServer) { u.must(os.RemoveAll(filepath.Join(u.dir, "files"))) },
		"another key": func(u *updateServer) {
			_, u.key, _ = ed25519.GenerateKey(nil)
			u.publish(710, "0.7.1")
		},
		"a changed file": func(u *updateServer) {
			found, _ := filepath.Glob(filepath.Join(u.dir, "files", "*.gz"))
			u.must(os.WriteFile(found[0], []byte("program 71x"), 0o644))
		},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdateServer(t)
			u.publish(710, "0.7.1")
			u.insider("tester", true)
			u.must(u.store.PushClientTest(710, "0.7.1", "x"))
			c := u.computer("tester", 700)
			if p := c.wants(); p.Build != 710 { // it was fine, and is remembered
				t.Fatalf("%+v", p)
			}
			breakIt(u)
			if p := c.wants(); p.Build != 0 {
				t.Fatalf("%+v", p)
			}
			u.ahead.Add(int64(24 * time.Hour))
			if got := c.connects("/agent/v2/stream"); got != 101 {
				t.Fatal("locked out by a fault of the server", got)
			}
		})
	}
}

// Two releases did not work on a computer. It installs neither of them again, so
// it may stay wherever one of them is asked for.
func TestEveryRefusedReleaseIsRemembered(t *testing.T) {
	u := newUpdateServer(t)
	u.publish(710, "0.7.1")
	u.publish(720, "0.7.2")
	u.insider("tester", true)
	c, good := u.computer("tester", 700), u.computer("tester", 700)
	report := func(c *updateComputer, body string) {
		t.Helper()
		if res, raw := c.do("POST", "/agent/v1/update-result", body); res.StatusCode != 200 {
			t.Fatal(string(raw))
		}
	}
	u.must(u.store.PushClientTest(710, "0.7.1", "x"))
	report(good, `{"result":"updated","from":700,"build":710}`)
	report(c, `{"result":"undone","from":700,"build":710}`)
	u.must(u.store.PromoteClient(710, "0.7.1", []string{"windows"}, false, "x"))
	u.must(u.store.PushClientTest(720, "0.7.2", "x"))
	report(c, `{"result":"undone","from":700,"build":720}`)
	u.must(u.store.HoldClientUpdate("x", "x"))
	if p := c.wants(); p.Build != 710 {
		t.Fatalf("%+v", p)
	}
	u.ahead.Add(int64(24 * time.Hour))
	if got := c.connects("/agent/v2/stream"); got != 101 {
		t.Fatal("locked out for ever", got)
	}
	// Whoever signs in again brings the list along.
	again := u.computer("tester", 700)
	report(again, `{"result":"undone","from":700,"build":720,"refused":[710,720]}`)
	if got := again.connects("/agent/v2/stream"); got != 101 {
		t.Fatal(got)
	}
	if got := u.computer("tester", 700).connects("/agent/v2/stream"); got != http.StatusUpgradeRequired {
		t.Fatal(got)
	}
	for _, bad := range []string{`[0]`, `[70000]`, `[` + strings.Repeat("1,", 500) + `1]`} {
		if res, _ := c.do("POST", "/agent/v1/update-result", `{"result":"undone","from":700,"build":720,"refused":`+bad+`}`); res.StatusCode != http.StatusBadRequest {
			t.Fatal(bad, res.StatusCode)
		}
	}
}

// The list of the computer is the list of the server, however long it gets.
func TestRefusedReleasesAreTheSameOnBothSides(t *testing.T) {
	u := newUpdateServer(t)
	c := u.computer("tester", 700)
	report := func(builds []int) {
		t.Helper()
		dir := t.TempDir()
		u.must(agent.UpdateNotes{Refused: builds}.Save(dir))
		list, _ := json.Marshal(append([]int{}, agent.ReadUpdateNotes(dir).Refused...))
		if res, raw := c.do("POST", "/agent/v1/update-result", `{"result":"updated","from":1,"build":2,"refused":`+string(list)+`}`); res.StatusCode != 200 {
			t.Fatal(string(raw))
		}
		for _, b := range append([]int{701, 702, 5000, 65535}, builds...) {
			yes, err := u.store.ClientRefuses(c.id, b)
			u.must(err)
			if yes != agent.ReadUpdateNotes(dir).Refuses(b) {
				t.Fatal(len(builds), b, yes)
			}
		}
	}
	var many []int
	for b := 65535; len(many) < 700; b-- { // the latest are the lowest
		many = append(many, b)
	}
	report([]int{702, 701})
	report(many[:60])
	report(many)
	report([]int{702})
	report(nil)
}

// A release for one system says nothing to the computers with another one.
func TestReleaseForOneSystem(t *testing.T) {
	u := newUpdateServer(t)
	u.publish(710, "0.7.1") // Windows only
	u.insider("tester", true)
	win, mac := u.computer("tester", 700), u.computer("tester", 700)
	mac.platform = "darwin-arm64"
	u.must(u.store.PushClientTest(710, "0.7.1", "x"))
	win.do("POST", "/agent/v1/update-result", `{"result":"updated","from":700,"build":710}`)
	u.must(u.store.PromoteClient(710, "0.7.1", []string{"windows"}, false, "x"))
	policy := func(c *updateComputer) (p clientPolicy) {
		res, body := c.do("GET", "/agent/v1/update-policy", "")
		if res.StatusCode != 200 || json.Unmarshal(body, &p) != nil {
			t.Fatal(res.StatusCode, string(body))
		}
		return p
	}
	if p := win.wants(); p.Build != 710 || policy(win) != p {
		t.Fatalf("%+v", p)
	}
	if p := mac.wants(); p.Build != 0 || p.Required || policy(mac) != p {
		t.Fatalf("%+v", p)
	}
	u.ahead.Add(int64(24 * time.Hour))
	if got := win.connects("/agent/v2/stream"); got != http.StatusUpgradeRequired {
		t.Fatal(got)
	}
	if got := mac.connects("/agent/v2/stream"); got != 101 {
		t.Fatal("locked out without a way to update", got)
	}
	nobody := &updateComputer{u: u, build: 700}
	if res, _ := nobody.do("GET", "/agent/v1/update-policy", ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatal(res.StatusCode)
	}
}
