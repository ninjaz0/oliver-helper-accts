package oauth

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func makeFakeJWT(claims map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	b, _ := json.Marshal(claims)
	pld := base64.RawURLEncoding.EncodeToString(b)
	return hdr + "." + pld + ".sig"
}

func TestDeviceAuthPKCERefreshAndUsage(t *testing.T) {
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	fakeID := makeFakeJWT(map[string]any{
		"email": "tester@example.com",
		"exp":   now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-uuid-99",
			"chatgpt_user_id":    "user-99",
			"chatgpt_plan_type":  "plus",
			"organizations": []map[string]any{
				{"id": "org-1", "is_default": true},
			},
		},
	})
	fakeAT := makeFakeJWT(map[string]any{
		"exp": now.Add(6 * time.Hour).Unix(),
	})

	var pollCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			json.NewEncoder(w).Encode(map[string]any{
				"device_auth_id": "da-1",
				"user_code":      "ABCD-1234",
				"interval":       "2",
			})
		case "/api/accounts/deviceauth/token":
			if pollCount.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"authorization_code": "code-xyz",
				"code_verifier":      "ver-xyz",
			})
		case "/oauth/token":
			r.ParseForm()
			if r.FormValue("refresh_token") == "rt-spent" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{
					"error":             "invalid_grant",
					"error_description": "refresh_token_reused",
				})
				return
			}
			if r.FormValue("refresh_token") == "rt-flaky" {
				w.WriteHeader(http.StatusServiceUnavailable)
				w.Write([]byte("upstream overloaded"))
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"access_token":  fakeAT,
				"refresh_token": "rt-fresh",
				"id_token":      fakeID,
				"expires_in":    3600,
			})
		case "/oauth/revoke":
			w.WriteHeader(http.StatusOK)
		case "/backend-api/wham/usage":
			if r.Header.Get("chatgpt-account-id") != "acct-uuid-99" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			bal := "12.50"
			json.NewEncoder(w).Encode(map[string]any{
				"rate_limit": map[string]any{
					"allowed":       true,
					"limit_reached": false,
					"primary_window": map[string]any{
						"used_percent":         35.5,
						"limit_window_seconds": 18000,
						"reset_at":             now.Add(3 * time.Hour).Unix(),
					},
					"secondary_window": map[string]any{
						"used_percent":         14.0,
						"limit_window_seconds": 604800,
						"reset_at":             now.Add(72 * time.Hour).Unix(),
					},
				},
				"credits": map[string]any{
					"has_credits": true,
					"unlimited":   false,
					"balance":     bal,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cl := NewClient()
	defer cl.CloseIdleConnections()
	cl.AuthBaseURL = srv.URL
	cl.ChatGPTBaseURL = srv.URL
	cl.Now = func() time.Time { return now }

	// 1. Device code flow
	ch, err := cl.StartDeviceAuth(context.Background(), "")
	if err != nil || ch.UserCode != "ABCD-1234" {
		t.Fatalf("StartDeviceAuth failed: %+v err=%v", ch, err)
	}
	p1, err := cl.PollDeviceAuthOnce(context.Background(), ch.DeviceAuthID, ch.UserCode, "")
	if err != nil || !p1.Pending {
		t.Fatalf("expected pending on poll 1, got %+v err=%v", p1, err)
	}
	p2, err := cl.PollDeviceAuthOnce(context.Background(), ch.DeviceAuthID, ch.UserCode, "")
	if err != nil || p2.Pending || p2.AuthorizationCode != "code-xyz" {
		t.Fatalf("expected auth code on poll 2, got %+v err=%v", p2, err)
	}
	res, err := cl.ExchangeDeviceCode(context.Background(), p2.AuthorizationCode, p2.CodeVerifier, "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.RotatedRT {
		t.Fatal("the initial exchange supplied a fresh refresh token")
	}
	if res.UserInfo.Email != "tester@example.com" || res.UserInfo.ChatGPTAccountID != "acct-uuid-99" || res.UserInfo.PlanType != "plus" {
		t.Fatalf("unexpected userinfo: %+v", res.UserInfo)
	}
	if res.ATExpiresAt != now.Add(6*time.Hour).Unix() {
		t.Fatalf("expected JWT exp %d, got %d", now.Add(6*time.Hour).Unix(), res.ATExpiresAt)
	}

	// 2. PKCE 1455 flow + callback parsing
	pkce, err := cl.StartPKCE()
	if err != nil || !strings.Contains(pkce.AuthorizeURL, "codex_cli_simplified_flow=true") {
		t.Fatalf("StartPKCE failed: %+v err=%v", pkce, err)
	}
	code, state, err := ParseCallbackInput("http://localhost:1455/auth/callback?code=abc123&state=" + pkce.State)
	if err != nil || code != "abc123" || state != pkce.State {
		t.Fatalf("ParseCallbackInput failed: code=%s state=%s err=%v", code, state, err)
	}

	// 3. Refresh terminal vs transient error classification
	if _, err := cl.Refresh(context.Background(), "rt-spent", ""); !errors.Is(err, ErrTerminalAuth) {
		t.Fatalf("expected ErrTerminalAuth for refresh_token_reused, got %v", err)
	}
	if _, err := cl.Refresh(context.Background(), "rt-flaky", ""); err == nil || errors.Is(err, ErrTerminalAuth) {
		t.Fatalf("expected transient error for 503, got %v", err)
	}

	// 4. Usage probe
	q, err := cl.FetchUsage(context.Background(), fakeAT, "acct-uuid-99", "")
	if err != nil {
		t.Fatal(err)
	}
	if !q.Allowed || q.PrimaryUsedPercent != 35.5 || q.Balance != "12.50" {
		t.Fatalf("unexpected quota snapshot: %+v", q)
	}

	// 5. Import parser (both Codex auth.json and sub2api array)
	codexAuth := `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"id_token":"` + fakeID + `","access_token":"` + fakeAT + `","refresh_token":"rt-1","account_id":"acct-uuid-99"}}`
	imp, err := ParseImportedPayloads(codexAuth, now)
	if err != nil || len(imp) != 1 || imp[0].UserInfo.Email != "tester@example.com" || imp[0].Bundle.RefreshToken != "rt-1" {
		t.Fatalf("import auth.json failed: %+v err=%v", imp, err)
	}
	sub2 := `[{"label":"A","accessToken":"` + fakeAT + `","refreshToken":"rt-a","idToken":"` + fakeID + `"}]`
	imp2, err := ParseImportedPayloads(sub2, now)
	if err != nil || len(imp2) != 1 || imp2[0].Label != "A" {
		t.Fatalf("import sub2api failed: %+v err=%v", imp2, err)
	}
}

func TestRefreshRotationAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name, response, wantRT string
		rotated                bool
	}{
		{"omitted", `{"access_token":"at"}`, "prev", false},
		{"empty", `{"access_token":"at","refresh_token":""}`, "prev", false},
		{"blank", `{"access_token":"at","refresh_token":" "}`, "prev", false},
		{"same", `{"access_token":"at","refresh_token":"prev"}`, "prev", false},
		{"padded same", `{"access_token":"at","refresh_token":" prev "}`, "prev", false},
		{"fresh", `{"access_token":"at","refresh_token":"next"}`, "next", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.response)
			}))
			defer srv.Close()
			c := NewClient()
			defer c.CloseIdleConnections()
			c.AuthBaseURL = srv.URL
			got, err := c.Refresh(t.Context(), "prev", "")
			if err != nil || got.RotatedRT != tc.rotated || got.Bundle.RefreshToken != tc.wantRT {
				t.Fatalf("unexpected rotation result: %+v, %v", got, err)
			}
		})
	}
}

func TestTransportReuseByProxy(t *testing.T) {
	c := NewClient()
	defer c.CloseIdleConnections()
	const proxy = "socks5h://user:pass@proxy.test:1080"
	get := func(raw string) http.RoundTripper {
		hc, err := c.httpClient(raw, time.Second)
		if err != nil {
			t.Error(err)
			return nil
		}
		return hc.Transport
	}
	direct := get("")
	proxied := get(proxy)
	if direct == proxied || proxied == get("socks5h://user:other@proxy.test:1080") {
		t.Fatal("distinct proxy credentials and direct requests must not share a transport")
	}
	for _, rt := range []http.RoundTripper{direct, proxied} {
		tr, ok := rt.(*http.Transport)
		if !ok || tr.IdleConnTimeout != 90*time.Second || tr.MaxIdleConns != 64 || tr.MaxIdleConnsPerHost != 10 ||
			tr.TLSHandshakeTimeout != 10*time.Second || tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Fatal("unexpected transport configuration")
		}
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if get("") != direct || get(" "+proxy+" ") != proxied {
				t.Error("transport was not reused")
			}
		})
	}
	wg.Wait()
	for range 16 {
		wg.Go(c.CloseIdleConnections)
		wg.Go(func() { get(proxy) })
	}
	wg.Wait()
}

func TestCloseIdleConnections(t *testing.T) {
	var opened atomic.Int32
	closed := make(chan struct{})
	signalClosed := sync.OnceFunc(func() { close(closed) })
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			opened.Add(1)
		case http.StateClosed:
			signalClosed()
		}
	}
	srv.Start()
	defer srv.Close()
	c := NewClient()
	c.AuthBaseURL = srv.URL
	for range 2 {
		if err := c.Revoke(t.Context(), "rt", ""); err != nil {
			t.Fatal(err)
		}
	}
	if opened.Load() != 1 {
		t.Fatal("sequential requests did not reuse the same connection")
	}
	c.CloseIdleConnections()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("idle connection still open")
	}
	c.CloseIdleConnections()
}

func TestValidateAndRedactProxyURL(t *testing.T) {
	for raw, want := range map[string]string{
		"":                   "",
		"http://proxy.local": "http://proxy.local",
		"https://alice:secret@proxy.test:443/path?password=secret#secret": "https://proxy.test:443",
		"socks5://alice:se%40cret@127.0.0.1:1080":                         "socks5://127.0.0.1:1080",
		"socks5h://alice:secret@[::1]:1080":                               "socks5h://[::1]:1080",
	} {
		if err := ValidateProxyURL(raw); err != nil || RedactProxyURL(raw) != want {
			t.Errorf("expected redacted proxy %q, got %q, %v", want, RedactProxyURL(raw), err)
		}
	}
	c := NewClient()
	defer c.CloseIdleConnections()
	for _, raw := range []string{
		"proxy:1080", "ftp://alice:secret@proxy.test", "http:///path", "http://alice:secret@:80",
		"http://alice:secret@bad host", "http://alice:secret@host:abc", "https://alice:secret%zz@host",
		"https://host:65536", "http://[bad-ip]:80", "http://bad..host", "http://proxy:",
	} {
		_, err := c.httpClient(raw, time.Second)
		for _, got := range []error{err, ValidateProxyURL(raw)} {
			if got == nil || strings.Contains(got.Error(), raw) || strings.Contains(got.Error(), "alice") || strings.Contains(got.Error(), "secret") {
				t.Errorf("expected safe invalid proxy error, got %v", got)
			}
		}
		if RedactProxyURL(raw) != "[invalid-proxy]" {
			t.Error("invalid proxy URL was exposed")
		}
	}
}

func TestSanitizeCredentialsAndRuneLimit(t *testing.T) {
	for _, raw := range []string{
		"dial http://private-user:private-pass@proxy.test:80 and socks5h://private-user:p%40ss@proxy.test",
		"Authorization: bEaReR private-token_-.+=/",
		"invalid eyJhbGc.privatepayload.privatesignature",
		"unsigned eyJhbGc.privatepayload.",
		`{"refresh_token":"private-rt","access_token": "private value","id_token":"private-id"}`,
		`response "{\"refresh_token\":\"private-rt\",\"access_token\":\"private-at\"}"`,
		"refresh_token=private-rt&access_token=private-at",
		"access_token: Bearer private-at, refreshToken='private-rt'",
		"socks5://private-user:" + strings.Repeat("x", 250) + "@proxy.test:1080",
	} {
		got := SanitizeText(raw)
		if got == "" || strings.Contains(got, "private") || SanitizeError(errors.New(raw)) != got {
			t.Errorf("credential not redacted: %q", got)
		}
	}
	if SanitizeError(nil) != "" || SanitizeText("普通错误") != "普通错误" {
		t.Error("unexpected nil or plain-text sanitization")
	}
	want := strings.Repeat("界", 239) + "🌐"
	if got := SanitizeText(want + "更多"); !utf8.ValidString(got) || got != want {
		t.Errorf("expected first 240 complete runes, got %q", got)
	}
}

func TestParseCallbackInputStrict(t *testing.T) {
	code, state, err := ParseCallbackInput("http://127.0.0.1:1455/auth/callback?state=s&code=a%2Bb&scope=openid")
	if err != nil || code != "a+b" || state != "s" {
		t.Fatalf("valid callback rejected: %v", err)
	}
	for _, raw := range []string{
		"", "bare-code", "code=c&state=s", "/auth/callback?code=c&state=s",
		"https://localhost:1455/auth/callback?code=c&state=s",
		"http://localhost.example:1455/auth/callback?code=c&state=s",
		"http://private@localhost:1455/auth/callback?code=c&state=s",
		"http://localhost:1456/auth/callback?code=c&state=s",
		"http://localhost:1455/other?code=c&state=s",
		"http://localhost:1455/auth%2Fcallback?code=c&state=s",
		DefaultRedirectURI + "?code=c", DefaultRedirectURI + "?state=s",
		DefaultRedirectURI + "?code=c&state=", DefaultRedirectURI + "?code=+&state=s",
		DefaultRedirectURI + "?code=c&state=s&state=s", DefaultRedirectURI + "?code=c&state=s&%63ode=other",
		DefaultRedirectURI + "?code=c&state=s&error_description=private",
		DefaultRedirectURI + "?code=c&state=s&extra=%zz", DefaultRedirectURI + "?code=c&state=s#fragment",
	} {
		if code, state, err := ParseCallbackInput(raw); err == nil || code != "" || state != "" || strings.Contains(err.Error(), "private") {
			t.Errorf("unsafe callback handling for %q: %v", raw, err)
		}
	}
}

func TestTerminalOAuthErrors(t *testing.T) {
	for _, code := range []string{
		"invalid_grant", "refresh_token_reused", "token_revoked", "invalid_token",
		"account_suspended", "account_deactivated", "invalid_client",
	} {
		for _, format := range []string{`{"error":%q}`, `{"error":{"code":%q}}`} {
			if !isTerminalOAuthError(400, []byte(fmt.Sprintf(format, code))) {
				t.Errorf("missed terminal error %s", code)
			}
		}
	}
	for _, raw := range []string{
		`{"error_description":"refresh_token_reused"}`, `{"error":{"message":"reason: token_revoked"}}`,
		`{"message":"Auth failure (invalid_grant)"}`,
	} {
		if !isTerminalOAuthError(401, []byte(raw)) {
			t.Errorf("missed terminal description %s", raw)
		}
	}
	for _, raw := range []string{
		"", "<html>401 Unauthorized</html>", "invalid_grant", `{"message":"certificate revoked"}`,
		`{"error":"invalid_client_secret"}`, `{"detail":"not_invalid_grant"}`,
		`{"error":"proxy_auth_required","message":"invalid_token"}`,
	} {
		if isTerminalOAuthError(401, []byte(raw)) {
			t.Errorf("misclassified as terminal: %s", raw)
		}
	}
}

func TestTokenAndUsageErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		status   int
		body     string
		terminal bool
	}{
		{401, "", false},
		{401, "<html>private-token</html>", false},
		{401, `{"error":"proxy_auth_required","message":"private-token"}`, false},
		{403, `{"message":"Bearer private-token"}`, false},
		{407, `{"error":"invalid_token"}`, false},
		{401, `{"error":{"code":"invalid_token","message":"private-token"}}`, true},
		{400, `{"error":"invalid_grant","error_description":"private-token"}`, true},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			c := NewClient()
			defer c.CloseIdleConnections()
			c.AuthBaseURL, c.ChatGPTBaseURL = srv.URL, srv.URL
			_, tokenErr := c.Refresh(t.Context(), "private-token", "")
			_, usageErr := c.FetchUsage(t.Context(), "private-token", "", "")
			for _, err := range []error{tokenErr, usageErr} {
				if err == nil || errors.Is(err, ErrTerminalAuth) != tc.terminal || strings.Contains(err.Error(), "private") {
					t.Errorf("unexpected error for status %d: %v", tc.status, err)
				}
			}
		})
	}
}

func TestRevokeStatus(t *testing.T) {
	for _, status := range []int{200, 204, 299, 300, 302, 400, 401, 500} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/oauth/revoke" || r.FormValue("token") != "private-token" {
					t.Error("unexpected revoke request or followed redirect")
				}
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(status)
				fmt.Fprint(w, "private-token")
			}))
			defer srv.Close()
			c := NewClient()
			defer c.CloseIdleConnections()
			c.AuthBaseURL = srv.URL
			err := c.Revoke(t.Context(), "private-token", "")
			if status >= 200 && status < 300 {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), strconv.Itoa(status)) || strings.Contains(err.Error(), "private") {
				t.Fatalf("unexpected revoke error: %v", err)
			}
		})
	}
}

type failingTransport struct{ err error }

func (tr failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, tr.err
}

func TestClientErrorsDoNotEchoSecrets(t *testing.T) {
	c := NewClient()
	c.HTTPTransport = failingTransport{errors.New("socks5://private-user:private-pass@proxy.test upstream echoed private-token")}
	check := func() {
		t.Helper()
		_, start := c.StartDeviceAuth(t.Context(), "")
		_, poll := c.PollDeviceAuthOnce(t.Context(), "private-id", "private-code", "")
		_, refresh := c.Refresh(t.Context(), "private-token", "")
		_, exchange := c.ExchangeDeviceCode(t.Context(), "private-code", "private-verifier", "")
		_, usage := c.FetchUsage(t.Context(), "private-token", "", "")
		revoke := c.Revoke(t.Context(), "private-token", "")
		for _, err := range []error{start, poll, refresh, exchange, usage, revoke} {
			if err == nil || strings.Contains(err.Error(), "private") {
				t.Errorf("expected redacted error, got %v", err)
			}
		}
	}
	check()
	c.HTTPTransport = failingTransport{context.Canceled}
	if err := c.Revoke(t.Context(), "private-token", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("lost cancellation: %v", err)
	}
	c.AuthBaseURL = "https://private-user:private-pass@bad host"
	c.ChatGPTBaseURL = c.AuthBaseURL
	check()
}

func TestParseImportedPayloadsProxyAndDuplicateRT(t *testing.T) {
	now := time.Now()
	good := `{"accounts":[{"credentials":{"refresh_token":"one"},"proxy_url":"socks5://proxy.test:9000"},{"access_token":"a"},{"accessToken":"b"}]}`
	items, err := ParseImportedPayloads(good, now)
	if err != nil || len(items) != 3 || items[0].ProxyURL != "socks5://proxy.test:9000" {
		t.Fatalf("valid import rejected: %v", err)
	}
	for _, raw := range []string{
		`[{"access_token":"ok"},{"refresh_token":"r","proxy_url":"ftp://private:private@host"}]`,
		`[{"tokens":{"refresh_token":"private-rt"}},{"refreshToken":" private-rt "}]`,
	} {
		items, err := ParseImportedPayloads(raw, now)
		if err == nil || items != nil || !strings.Contains(err.Error(), "第 2 条") || strings.Contains(err.Error(), "private") {
			t.Errorf("expected safe indexed import error, got %v", err)
		}
	}
}

type fakeTimeoutErr struct{}

func (fakeTimeoutErr) Error() string   { return "dial tcp private-proxy:1080: i/o timeout" }
func (fakeTimeoutErr) Timeout() bool   { return true }
func (fakeTimeoutErr) Temporary() bool { return true }

func TestRequestErrorAndDecodeJWTEdgeCases(t *testing.T) {
	if err := requestError("op", context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if err := requestError("op", &net.DNSError{Err: "no such host", Name: "private.internal"}); err == nil || !strings.Contains(err.Error(), "DNS") || strings.Contains(err.Error(), "private") {
		t.Fatalf("expected redacted DNS error, got %v", err)
	}
	if err := requestError("op", fakeTimeoutErr{}); err == nil || !strings.Contains(err.Error(), "超时") || strings.Contains(err.Error(), "private") {
		t.Fatalf("expected redacted timeout error, got %v", err)
	}
	for _, bad := range []string{"", "a.b", "a.!!!.c", "a.e30=.c.d", "a.bm90LWpzb24.c"} {
		if _, err := DecodeJWTClaims(bad); err == nil {
			t.Fatalf("expected DecodeJWTClaims to reject %q", bad)
		}
	}
}

func TestParseUsageWindowPresence(t *testing.T) {
	c := NewClient()
	defer c.CloseIdleConnections()
	for _, tc := range []struct {
		name                     string
		body                     string
		hasPrimary, hasSecondary bool
		primary, secondary       float64
	}{
		{"no rate limit", `{}`, false, false, 0, 0},
		{"null windows", `{"rate_limit":{"allowed":true,"primary_window":null,"secondary_window":null}}`, false, false, 0, 0},
		{"missing windows", `{"rate_limit":{"allowed":true}}`, false, false, 0, 0},
		{"explicit zero primary only", `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":0,"limit_window_seconds":18000}}}`, true, false, 0, 0},
		{"explicit zero secondary only", `{"rate_limit":{"allowed":true,"secondary_window":{"used_percent":0}}}`, false, true, 0, 0},
		{"both windows", `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":12.5},"secondary_window":{"used_percent":0}}}`, true, true, 12.5, 0},
		{"null primary percent", `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":null}}}`, false, false, 0, 0},
		{"explicit zero primary percent", `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":0}}}`, true, false, 0, 0},
		{"missing percents", `{"rate_limit":{"allowed":true,"primary_window":{"limit_window_seconds":18000},"secondary_window":{"used_percent":null}}}`, false, false, 0, 0},
		{"null secondary percent with primary", `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":7},"secondary_window":{"used_percent":null}}}`, true, false, 7, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := c.parseUsage([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if snap.HasPrimaryWindow != tc.hasPrimary || snap.HasSecondaryWindow != tc.hasSecondary {
				t.Fatalf("presence = (%v,%v), want (%v,%v)", snap.HasPrimaryWindow, snap.HasSecondaryWindow, tc.hasPrimary, tc.hasSecondary)
			}
			if snap.PrimaryUsedPercent != tc.primary || snap.SecondaryUsedPercent != tc.secondary {
				t.Fatalf("percent = (%v,%v), want (%v,%v)", snap.PrimaryUsedPercent, snap.SecondaryUsedPercent, tc.primary, tc.secondary)
			}
			if !snap.Allowed {
				t.Fatal("allowed must be preserved")
			}
		})
	}
}

func TestDevicePollRespectsRetryAfter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	var after string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", after)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer up.Close()
	c := NewClient()
	c.AuthBaseURL = up.URL
	c.Now = func() time.Time { return now }
	defer c.CloseIdleConnections()
	for _, tc := range []struct {
		header string
		delay  time.Duration
	}{{"7", 7 * time.Second}, {now.Add(time.Minute).Format(http.TimeFormat), time.Minute}, {"86400", 15 * time.Minute}, {"invalid", 0}} {
		after = tc.header
		v, err := c.PollDeviceAuthOnce(t.Context(), "id", "user", "")
		if tc.delay == 0 {
			if err == nil {
				t.Fatal("invalid rate limit accepted")
			}
		} else if err != nil || !v.Pending || v.RetryAfter != tc.delay {
			t.Fatalf("expected %v, got %v %v", tc.delay, v, err)
		}
	}
}

func TestMalformedPayloadDoesNotEchoInput(t *testing.T) {
	for _, raw := range []string{`[private]`, `{"accounts":"private","access_token":"private"}`, `{"accounts":null,"access_token":"private"}`, `{"tokens":{"access_token":100000000000000000000000000000000000000}}`} {
		if _, err := ParseImportedPayloads(raw, time.Now()); err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "10000") {
			t.Fatal(err)
		}
	}
}

func TestTransportClassificationDoesNotWrapRawError(t *testing.T) {
	raw := errors.New("private upstream diagnostic")
	err := requestError("请求失败", raw)
	var typed *RequestError
	if !errors.As(err, &typed) || typed.Code != "transport" || errors.Is(err, raw) || strings.Contains(err.Error(), "private") {
		t.Fatal(err)
	}
}
