package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
