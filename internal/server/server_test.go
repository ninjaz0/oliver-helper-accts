package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/scheduler"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

func makeTestJWT(email string, exp int64) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	b, _ := json.Marshal(map[string]any{
		"email": email,
		"exp":   exp,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "cg-acct-1",
			"chatgpt_plan_type":  "plus",
		},
	})
	return h + "." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func makeClientCert(t *testing.T) tls.Certificate {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
}

func TestControlPlaneAndMTLSAgentFullLifecycle(t *testing.T) {
	now := time.Now().UTC()
	var rtSeq atomic.Int32
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			n := rtSeq.Add(1)
			json.NewEncoder(w).Encode(map[string]any{
				"access_token":  makeTestJWT("alice@example.com", now.Add(6*time.Hour).Unix()),
				"refresh_token": "rt-rotated-" + string(rune('0'+n)),
				"id_token":      makeTestJWT("alice@example.com", now.Add(6*time.Hour).Unix()),
				"expires_in":    21600,
			})
		case "/backend-api/wham/usage":
			json.NewEncoder(w).Encode(map[string]any{
				"rate_limit": map[string]any{
					"allowed":       true,
					"limit_reached": false,
					"primary_window": map[string]any{
						"used_percent":         18.0,
						"limit_window_seconds": 18000,
						"reset_at":             now.Add(4 * time.Hour).Unix(),
					},
				},
			})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer fakeOAuth.Close()

	key := make([]byte, 32)
	rand.Read(key)
	v, _ := vault.New(key)
	st, err := store.Open(filepath.Join(t.TempDir(), "srv.db"), v)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	oa := oauth.NewClient()
	oa.AuthBaseURL = fakeOAuth.URL
	oa.ChatGPTBaseURL = fakeOAuth.URL
	h := hub.New()
	coord := scheduler.New(st, oa, h, scheduler.DefaultConfig())

	adminKey := "super-secret-admin-key-1234567890"
	srv := New(st, oa, coord, h, Config{AdminKey: adminKey})

	// Start Control Plane HTTP server
	webTS := httptest.NewServer(srv.Handler())
	defer webTS.Close()

	// Start mTLS Agent Gateway TLS 1.3 server
	agentTS := httptest.NewUnstartedServer(srv.AgentHandler())
	agentTS.TLS = AgentTLSConfig()
	agentTS.StartTLS()
	defer agentTS.Close()

	// Admin client with CookieJar
	jar, _ := cookiejar.New(nil)
	adminHTTP := &http.Client{Jar: jar}
	postJSON := func(client *http.Client, baseURL, path string, payload any) (int, map[string]any) {
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, baseURL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}

	// 1. Admin login
	code, resp := postJSON(adminHTTP, webTS.URL, "/api/auth/login", map[string]string{"key": adminKey})
	if code != 200 || resp["role"] != "platform" {
		t.Fatalf("admin login failed: code=%d resp=%+v", code, resp)
	}

	// 2. Import account via auth.json with forceRefresh=true
	authJSON := `{"auth_mode":"chatgpt","tokens":{"access_token":"` + makeTestJWT("alice@example.com", now.Add(2*time.Hour).Unix()) + `","refresh_token":"rt-initial","id_token":"` + makeTestJWT("alice@example.com", now.Add(2*time.Hour).Unix()) + `","account_id":"cg-acct-1"}}`
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/accounts/import", map[string]any{
		"label":        "主力账号",
		"forceRefresh": true,
		"payload":      authJSON,
	})
	if code != 200 {
		t.Fatalf("import failed: code=%d resp=%+v", code, resp)
	}
	imported := resp["imported"].([]any)
	accID := imported[0].(map[string]any)["accountId"].(string)

	// Check usage endpoint
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/accounts/"+accID+"/check-usage", map[string]any{})
	if code != 200 {
		t.Fatalf("check-usage failed: code=%d resp=%+v", code, resp)
	}

	// 3. Create tenant + enrollment code
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/tenants", map[string]any{
		"name": "客户A", "planName": "Team", "maxDevices": 5, "maxSharedGrants": 5, "maxLeases": 2,
	})
	if code != 200 {
		t.Fatalf("create tenant failed: code=%d resp=%+v", code, resp)
	}
	tenantID := resp["id"].(string)

	code, resp = postJSON(adminHTTP, webTS.URL, "/api/codes", map[string]any{"tenantId": tenantID})
	if code != 200 {
		t.Fatalf("create code failed: code=%d resp=%+v", code, resp)
	}
	enrollCode := resp["code"].(string)

	// 4. Enroll device over mTLS with Ed25519 client certificate
	clientCert := makeClientCert(t)
	tlsCfg := agentTS.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsCfg.Certificates = []tls.Certificate{clientCert}
	tlsCfg.MinVersion = tls.VersionTLS13
	agentHTTP := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg}}

	code, resp = postJSON(agentHTTP, agentTS.URL, "/agent/v1/register", map[string]any{
		"code": enrollCode, "name": "Mac-Dev", "os": "darwin", "arch": "arm64", "hostname": "mbp.local",
		"appInfo": map[string]any{"codexCliVersion": "0.166.0", "desktopAppName": "ChatGPT", "desktopAppVersion": "26.1212.42035"},
	})
	if code != 200 {
		t.Fatalf("agent register failed: code=%d resp=%+v", code, resp)
	}
	devID := resp["deviceId"].(string)

	// 5. Connect mTLS WebSocket stream
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wsURL := "wss" + strings.TrimPrefix(agentTS.URL, "https") + "/agent/v1/stream"
	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: agentHTTP})
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer wsConn.CloseNow()

	var welcome hub.ServerMessage
	if err := wsjson.Read(ctx, wsConn, &welcome); err != nil || welcome.Type != "welcome" {
		t.Fatalf("expected welcome, got %+v err=%v", welcome, err)
	}

	// 6. Grant Mode A share -> verify real-time token_push carries placeholder RT!
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/grants", map[string]any{
		"accountId": accID, "deviceId": devID, "kind": "share", "minutes": 60,
	})
	if code != 200 || resp["pushed"] != true {
		t.Fatalf("grant share failed: code=%d resp=%+v", code, resp)
	}
	shareGrantID := resp["id"].(string)

	var pushA hub.ServerMessage
	if err := wsjson.Read(ctx, wsConn, &pushA); err != nil {
		t.Fatal(err)
	}
	if pushA.Type != "token_push" || pushA.Mode != "share" || pushA.RefreshToken != vault.PlaceholderRefreshToken {
		t.Fatalf("Mode A push invalid: %+v", pushA)
	}

	// Send ack
	_ = wsjson.Write(ctx, wsConn, hub.AgentMessage{Type: "ack", GrantID: shareGrantID, AccountID: accID, Generation: pushA.Generation, OK: true})

	// Release Mode A -> verify real-time wipe!
	code, _ = postJSON(adminHTTP, webTS.URL, "/api/grants/"+shareGrantID+"/release", map[string]any{})
	if code != 200 {
		t.Fatalf("release share failed: code=%d", code)
	}
	var wipeMsg hub.ServerMessage
	if err := wsjson.Read(ctx, wsConn, &wipeMsg); err != nil || wipeMsg.Type != "wipe" {
		t.Fatalf("expected wipe after release, got %+v err=%v", wipeMsg, err)
	}

	// 7. Grant Mode B lease -> verify server pre-rotates RT & sends REAL RT, then device uploads RT rotation & returns lease!
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/grants", map[string]any{
		"accountId": accID, "deviceId": devID, "kind": "lease", "minutes": 60,
	})
	if code != 200 {
		t.Fatalf("grant lease failed: code=%d resp=%+v", code, resp)
	}
	leaseGrantID := resp["id"].(string)

	var pushB hub.ServerMessage
	if err := wsjson.Read(ctx, wsConn, &pushB); err != nil {
		t.Fatal(err)
	}
	if pushB.Type != "token_push" || pushB.Mode != "lease" || pushB.RefreshToken == vault.PlaceholderRefreshToken || pushB.RefreshToken == "" {
		t.Fatalf("Mode B push invalid: %+v", pushB)
	}

	// Simulate Codex rotating RT on leased machine -> Agent uploads gen+1
	nextGen := pushB.Generation + 1
	_ = wsjson.Write(ctx, wsConn, hub.AgentMessage{
		Type: "rt_upload", GrantID: leaseGrantID, AccountID: accID, Generation: nextGen,
		AccessToken: makeTestJWT("alice@example.com", now.Add(8*time.Hour).Unix()), RefreshToken: "rt-device-rotated-1", IDToken: pushB.IDToken, ChatGPTAccountID: "cg-acct-1",
	})

	// Admin initiates graceful lease return -> device receives lease_return -> sends return_ack with latest RT!
	code, resp = postJSON(adminHTTP, webTS.URL, "/api/grants/"+leaseGrantID+"/release", map[string]any{"force": false})
	if code != 200 || resp["status"] != "returning" {
		t.Fatalf("graceful release lease failed: code=%d resp=%+v", code, resp)
	}
	var retMsg hub.ServerMessage
	if err := wsjson.Read(ctx, wsConn, &retMsg); err != nil || retMsg.Type != "lease_return" {
		t.Fatalf("expected lease_return, got %+v err=%v", retMsg, err)
	}
	_ = wsjson.Write(ctx, wsConn, hub.AgentMessage{
		Type: "return_ack", GrantID: leaseGrantID, AccountID: accID, Generation: nextGen + 1,
		AccessToken: makeTestJWT("alice@example.com", now.Add(10*time.Hour).Unix()), RefreshToken: "rt-final-return", IDToken: pushB.IDToken, ChatGPTAccountID: "cg-acct-1", Wiped: true,
	})

	// Wait briefly for return_ack processing and verify refresh_owner returned to server & RT saved.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		acc, tok, err := st.GetAccountTokens(accID)
		if err == nil && acc.Mode == store.ModeIdle && acc.RefreshOwner == store.RefreshOwnerServer && tok.RefreshToken == "rt-final-return" {
			return // SUCCESS!
		}
		time.Sleep(25 * time.Millisecond)
	}
	acc, tok, _ := st.GetAccountTokens(accID)
	t.Fatalf("lease return did not restore server ownership: mode=%s owner=%s rt=%s", acc.Mode, acc.RefreshOwner, tok.RefreshToken)
}
