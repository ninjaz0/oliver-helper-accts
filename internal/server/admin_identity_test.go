package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/web"
)

func noRedirectClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func TestWebRoutesPortalAtRootAdminUnderAdmin(t *testing.T) {
	f := newGatewayFixture(t, nil)
	ts := httptest.NewServer(f.Handler())
	defer ts.Close()
	client := noRedirectClient()

	get := func(p string) (*http.Response, string) {
		t.Helper()
		res, err := client.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}

	if res, _ := get("/admin"); res.StatusCode != http.StatusFound || res.Header.Get("Location") != "/admin/" {
		t.Fatal("missing admin redirect", res.StatusCode, res.Header.Get("Location"))
	}

	_, styles := get("/styles.css")
	if !strings.HasPrefix(styles, "@import url('./tokens.css');") {
		t.Fatal("shared stylesheet must import the desktop tokens first")
	}
	res, tokens := get("/tokens.css")
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/css") || tokens != string(web.TokensCSS) || !strings.Contains(tokens, ":root {") {
		t.Fatalf("GET /tokens.css: status=%d type=%q, expected shared desktop CSS", res.StatusCode, res.Header.Get("Content-Type"))
	}

	pages := map[string]string{"/": "portal.js", "/admin/": "app.js"}
	assetRe := regexp.MustCompile(`(?:href|src)="([^"#:]+)"`)
	for page, marker := range pages {
		res, body := get(page)
		if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") || !strings.Contains(body, marker) {
			t.Fatalf("GET %s: status=%d type=%q", page, res.StatusCode, res.Header.Get("Content-Type"))
		}
		if !strings.Contains(res.Header.Get("Content-Security-Policy"), "script-src 'self'") {
			t.Fatalf("GET %s: missing strict CSP", page)
		}
		if strings.Contains(body, "http://") || strings.Contains(body, "https://") || regexp.MustCompile(`\son[a-z]+=`).MatchString(body) || strings.Contains(body, "<script>") {
			t.Fatalf("GET %s: external URL, inline handler or inline script in HTML", page)
		}
		// Every referenced stylesheet, script and icon must resolve with the right MIME type.
		base, _ := url.Parse(page)
		refs := assetRe.FindAllStringSubmatch(body, -1)
		if len(refs) < 3 {
			t.Fatalf("GET %s: expected asset references, got %v", page, refs)
		}
		for _, m := range refs {
			ref, _ := url.Parse(m[1])
			target := base.ResolveReference(ref).Path
			if target == "/" || target == "/admin/" {
				continue // navigation links
			}
			ares, abody := get(target)
			if ares.StatusCode != 200 {
				t.Fatalf("%s references %s -> %d", page, target, ares.StatusCode)
			}
			ct := ares.Header.Get("Content-Type")
			wantCT := map[string]string{".css": "text/css", ".js": "text/javascript", ".svg": "image/svg+xml"}[path.Ext(target)]
			if wantCT == "" || !strings.HasPrefix(ct, wantCT) {
				t.Fatalf("%s: unexpected Content-Type %q", target, ct)
			}
			// Follow ES module imports and CSS @import one level deep.
			for _, im := range regexp.MustCompile(`(?:from '|@import url\(")([^'"]+)`).FindAllStringSubmatch(abody, -1) {
				iref, _ := url.Parse(im[1])
				ip := base.ResolveReference(&url.URL{Path: target}).ResolveReference(iref).Path
				if ires, _ := get(ip); ires.StatusCode != 200 {
					t.Fatalf("%s imports %s -> %d", target, ip, ires.StatusCode)
				}
			}
		}
	}
}

func TestAdminUserDualIdentityAndDesktopBoundary(t *testing.T) {
	f := newGatewayFixture(t, nil)
	yes := true
	opsID, err := f.store.CreateTenant(store.TenantInput{Name: "Ops", Username: "ops", Password: "ops-password-1", MaxDevices: 3, IsAdmin: &yes}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	plainID, err := f.store.CreateTenant(store.TenantInput{Name: "Plain", Username: "plain", Password: "plain-password-1", MaxDevices: 3}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(f.Handler())
	defer ts.Close()

	newClient := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar}
	}
	send := func(c *http.Client, method, p string, body any) (int, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, ts.URL+p, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(p, "/agent/") {
			req.Header.Set(buildHeader, "700")
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}

	// 1. An is_admin user gets a platform session that remembers who they are.
	ops := newClient()
	code, resp := send(ops, http.MethodPost, "/api/auth/login", map[string]string{"username": "ops", "password": "ops-password-1"})
	if code != 200 || resp["role"] != "platform" || resp["tenantId"] != opsID || resp["tenantName"] != "Ops" || resp["ok"] != true {
		t.Fatalf("admin user login: %d %+v", code, resp)
	}
	// Without two-step codes the session can only set them up.
	if code, resp := send(ops, http.MethodGet, "/api/state", nil); code != 403 || resp["code"] != "totp_setup_required" {
		t.Fatalf("restricted session: %d %+v", code, resp)
	}
	_, setup := send(ops, http.MethodPost, "/api/auth/totp/start", map[string]any{})
	if code, resp := send(ops, http.MethodPost, "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, setup["secret"].(string), time.Now())}); code != 200 {
		t.Fatalf("totp setup: %d %+v", code, resp)
	}
	if code, me := send(ops, http.MethodGet, "/api/auth/me", nil); code != 200 || me["role"] != "platform" || me["tenantId"] != opsID || me["actor"] != "admin:"+opsID || me["selfTenantId"] != opsID || me["restricted"] != "" {
		t.Fatalf("me: %d %+v", code, me)
	}
	var snap store.DashboardSnapshot
	stateOf := func(c *http.Client) int {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		snap = store.DashboardSnapshot{}
		_ = json.NewDecoder(res.Body).Decode(&snap)
		return res.StatusCode
	}
	if stateOf(ops) != 200 || snap.Role != "platform" || snap.TenantID != opsID || snap.TenantName != "Ops" {
		t.Fatalf("admin snapshot must name own tenant: role=%s tid=%s", snap.Role, snap.TenantID)
	}
	seesPlain := false
	for _, tn := range snap.Tenants {
		seesPlain = seesPlain || tn.ID == plainID
	}
	if !seesPlain {
		t.Fatal("admin snapshot must stay unscoped (all tenants visible)")
	}
	for _, tn := range snap.Tenants {
		if (tn.ID == opsID) != tn.IsAdmin {
			t.Fatalf("isAdmin flag wrong for %s: %v", tn.Name, tn.IsAdmin)
		}
	}
	if code, _ := send(ops, http.MethodPost, "/api/tenants", map[string]any{"name": "ByOps", "username": "byops", "password": "byops-pass-1"}); code != 200 {
		t.Fatalf("admin user must reach platform-only endpoints, got %d", code)
	}

	for _, change := range []map[string]any{{"isAdmin": false}, {"status": "suspended"}} {
		if code, res := send(ops, "PATCH", "/api/tenants/"+opsID, change); code != 409 || res["code"] != "self_lockout" {
			t.Fatalf("self change: %d %v", code, res)
		}
	}
	if code, res := send(ops, "GET", "/api/audit-logs?q=admin:"+opsID, nil); code != 200 || num(res["total"]) < 1 {
		t.Fatalf("audit actor: %d %v", code, res)
	}
	// 2. Regular users stay tenant-scoped.
	plain := newClient()
	if code, resp := send(plain, http.MethodPost, "/api/auth/login", map[string]string{"username": "plain", "password": "plain-password-1"}); code != 200 || resp["role"] != "tenant" || resp["tenantId"] != plainID {
		t.Fatalf("plain login: %d %+v", code, resp)
	}
	if code, _ := send(plain, http.MethodPost, "/api/tenants", map[string]any{"name": "Nope", "username": "nope", "password": "nope-pass-1"}); code != http.StatusForbidden {
		t.Fatalf("tenant must not create tenants, got %d", code)
	}

	// 3. Desktop device login with admin credentials is strictly tenant-scoped.
	code, dev := send(http.DefaultClient, http.MethodPost, "/agent/v1/login", map[string]string{"username": "ops", "password": "ops-password-1", "name": "Ops-Mac"})
	if code != 200 || dev["tenantName"] != "Ops" || dev["token"] == "" {
		t.Fatalf("desktop login: %d %+v", code, dev)
	}
	device, err := f.store.LookupActiveDeviceByTokenHash(store.HashSHA256(dev["token"].(string)))
	if err != nil || device.TenantID != opsID {
		t.Fatalf("desktop device must belong to the user's own tenant: %+v err=%v", device, err)
	}
	tokenAsCookie := &http.Client{}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: dev["token"].(string)})
	if res, err := tokenAsCookie.Do(req); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("device token must never act as a console session: %v %v", res, err)
	} else {
		res.Body.Close()
	}

	// 4. Updates that omit isAdmin keep it; revoking it kills the admin session at once.
	admin := newClient()
	if code, _ := send(admin, http.MethodPost, "/api/auth/login", map[string]string{"key": "test-admin"}); code != 200 {
		t.Fatal("admin key login failed")
	}
	patch := func(body map[string]any) {
		t.Helper()
		body["name"], body["username"], body["maxDevices"] = "Ops", "ops", 3
		if code, resp := send(admin, http.MethodPatch, "/api/tenants/"+opsID, body); code != 200 {
			t.Fatalf("patch tenant: %d %+v", code, resp)
		}
	}
	patch(map[string]any{"planName": "Pro"})
	if stateOf(ops) != 200 {
		t.Fatal("unrelated tenant edit must keep the admin session")
	}
	if code, _ := send(admin, "PATCH", "/api/tenants/"+opsID, map[string]any{"name": "Ops", "username": "ops", "maxDevices": 3, "isAdmin": false}); code != 409 {
		t.Fatal("removed last administrator")
	}
	if _, err := f.store.CreateTenant(store.TenantInput{Name: "Backup", Username: "backup", Password: "backup-password", IsAdmin: &yes}, "platform"); err != nil {
		t.Fatal(err)
	}
	backup := newClient()
	send(backup, "POST", "/api/auth/login", map[string]string{"username": "backup", "password": "backup-password"})
	_, second := send(backup, "POST", "/api/auth/totp/start", nil)
	if code, _ := send(backup, "POST", "/api/auth/totp/confirm", map[string]string{"code": testTOTP(t, second["secret"].(string), time.Now())}); code != 200 {
		t.Fatal("backup setup")
	}
	patch(map[string]any{"isAdmin": false})
	if stateOf(ops) != http.StatusUnauthorized {
		t.Fatal("revoking is_admin must invalidate the admin session immediately")
	}
	if code, resp := send(ops, http.MethodPost, "/api/auth/login", map[string]string{"username": "ops", "password": "ops-password-1"}); code != 200 || resp["role"] != "tenant" {
		t.Fatalf("demoted user must sign in as a tenant: %d %+v", code, resp)
	}

	// 5. Re-promoted then suspended: the platform session dies as well.
	patch(map[string]any{"isAdmin": true})
	if code, resp := send(ops, http.MethodPost, "/api/auth/login", map[string]string{"code": testTOTP(t, setup["secret"].(string), time.Now().Add(30*time.Second)), "username": "ops", "password": "ops-password-1"}); code != 200 || resp["role"] != "platform" {
		t.Fatalf("re-promoted login: %d %+v", code, resp)
	}
	patch(map[string]any{"status": "suspended"})
	if stateOf(ops) != http.StatusUnauthorized {
		t.Fatal("suspending the tenant must invalidate its admin session")
	}

	// 6. The admin key remains a working recovery path with no linked tenant.
	if stateOf(admin) != 200 || snap.Role != "platform" || snap.TenantID != "" {
		t.Fatalf("admin key snapshot: role=%s tid=%q", snap.Role, snap.TenantID)
	}
}
