package oauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const (
	DefaultClientID       = "app_EMoamEEZ73f0CkXaXp7hrann"
	DefaultAuthBaseURL    = "https://auth.openai.com"
	DefaultChatGPTBaseURL = "https://chatgpt.com"
	DefaultRedirectURI    = "http://localhost:1455/auth/callback"
	DeviceRedirectPath    = "/deviceauth/callback"
	DeviceVerifyPath      = "/codex/device"

	DefaultScopes     = "openid profile email offline_access"
	RefreshScopes     = "openid profile email"
	DefaultOriginator = "codex_cli_rs"
	DefaultUserAgent  = "codex_cli_rs/0.166.0 (Mac OS 15.0.0; arm64)"
)

// ErrTerminalAuth indicates an unrecoverable OAuth error (invalid_grant,
// refresh_token_reused, token_revoked, etc.) that requires admin re-login.
var ErrTerminalAuth = errors.New("terminal oauth auth error")

// Client speaks Codex/ChatGPT OAuth and /backend-api/wham/usage endpoints.
type Client struct {
	AuthBaseURL    string
	ChatGPTBaseURL string
	ClientID       string
	UserAgent      string
	Originator     string
	HTTPTransport  http.RoundTripper // optional override for tests
	Now            func() time.Time
}

// NewClient constructs a Client using production Codex OAuth endpoints.
func NewClient() *Client {
	return &Client{
		AuthBaseURL:    DefaultAuthBaseURL,
		ChatGPTBaseURL: DefaultChatGPTBaseURL,
		ClientID:       DefaultClientID,
		UserAgent:      DefaultUserAgent,
		Originator:     DefaultOriginator,
		Now:            time.Now,
	}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) authBase() string {
	b := strings.TrimSuffix(strings.TrimSpace(c.AuthBaseURL), "/")
	if b == "" {
		return DefaultAuthBaseURL
	}
	return b
}

func (c *Client) chatgptBase() string {
	b := strings.TrimSuffix(strings.TrimSpace(c.ChatGPTBaseURL), "/")
	if b == "" {
		return DefaultChatGPTBaseURL
	}
	return b
}

func (c *Client) clientID() string {
	if strings.TrimSpace(c.ClientID) != "" {
		return c.ClientID
	}
	return DefaultClientID
}

func (c *Client) applyHeaders(h http.Header) {
	ua := c.UserAgent
	if ua == "" {
		ua = DefaultUserAgent
	}
	orig := c.Originator
	if orig == "" {
		orig = DefaultOriginator
	}
	h.Set("User-Agent", ua)
	h.Set("originator", orig)
	h.Set("Accept", "application/json")
}

func (c *Client) httpClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	if c.HTTPTransport != nil && strings.TrimSpace(proxyURL) == "" {
		return &http.Client{
			Transport: c.HTTPTransport,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}, nil
	}
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if p := strings.TrimSpace(proxyURL); p != "" {
		u, err := url.Parse(p)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("无效代理地址: %s", p)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// AuthResult contains the tokens and decoded user identity returned from OAuth exchange/refresh.
type AuthResult struct {
	Bundle      vault.TokenBundle
	UserInfo    UserInfo
	ATExpiresAt int64
	ExpiresIn   int64
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

// --- Device Code Flow ---

type DeviceAuthChallenge struct {
	DeviceAuthID    string
	UserCode        string
	VerificationURL string
	IntervalSec     int
	ExpiresAt       time.Time
}

type DevicePollResult struct {
	Pending           bool
	AuthorizationCode string
	CodeVerifier      string
}

// StartDeviceAuth requests a Codex device code from auth.openai.com.
func (c *Client) StartDeviceAuth(ctx context.Context, proxyURL string) (*DeviceAuthChallenge, error) {
	hc, err := c.httpClient(proxyURL, 20*time.Second)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]string{"client_id": c.clientID()})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authBase()+"/api/accounts/deviceauth/usercode", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json")

	res, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求设备码失败: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode == http.StatusNotFound {
		return nil, errors.New("上游当前未开放设备码登录，请改用 1455 回调或导入 auth.json")
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("上游拒绝设备码请求 (%d): %s", res.StatusCode, extractOAuthError(raw))
	}

	var parsed struct {
		DeviceAuthID string `json:"device_auth_id"`
		UserCode     string `json:"user_code"`
		UserCodeAlt  string `json:"usercode"`
		Interval     any    `json:"interval"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("解析设备码响应失败: %w", err)
	}
	userCode := firstNonEmpty(parsed.UserCode, parsed.UserCodeAlt)
	if parsed.DeviceAuthID == "" || userCode == "" {
		return nil, errors.New("上游返回了空的设备码")
	}
	interval := 5
	switch v := parsed.Interval.(type) {
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 2 {
			interval = n
		}
	case float64:
		if int(v) >= 2 {
			interval = int(v)
		}
	}
	return &DeviceAuthChallenge{
		DeviceAuthID:    parsed.DeviceAuthID,
		UserCode:        userCode,
		VerificationURL: c.authBase() + DeviceVerifyPath,
		IntervalSec:     interval,
		ExpiresAt:       c.now().Add(15 * time.Minute),
	}, nil
}

// PollDeviceAuthOnce polls /api/accounts/deviceauth/token once.
func (c *Client) PollDeviceAuthOnce(ctx context.Context, deviceAuthID, userCode, proxyURL string) (*DevicePollResult, error) {
	hc, err := c.httpClient(proxyURL, 20*time.Second)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]string{
		"device_auth_id": deviceAuthID,
		"user_code":      userCode,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authBase()+"/api/accounts/deviceauth/token", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json")

	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusNotFound {
		return &DevicePollResult{Pending: true}, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("设备码授权被拒绝 (%d): %s", res.StatusCode, extractOAuthError(raw))
	}
	var ok struct {
		Code     string `json:"authorization_code"`
		Verifier string `json:"code_verifier"`
	}
	if err := json.Unmarshal(raw, &ok); err != nil || ok.Code == "" || ok.Verifier == "" {
		return nil, errors.New("设备码授权已完成但未返回 authorization_code")
	}
	return &DevicePollResult{
		Pending:           false,
		AuthorizationCode: ok.Code,
		CodeVerifier:      ok.Verifier,
	}, nil
}

// ExchangeDeviceCode exchanges the device authorization_code + server-provided code_verifier for OAuth tokens.
func (c *Client) ExchangeDeviceCode(ctx context.Context, authCode, codeVerifier, proxyURL string) (*AuthResult, error) {
	return c.ExchangeAuthCode(ctx, authCode, codeVerifier, c.authBase()+DeviceRedirectPath, proxyURL)
}

// --- 1455 Browser Callback Flow (PKCE S256) ---

type PKCEChallenge struct {
	State        string
	CodeVerifier string
	AuthorizeURL string
	RedirectURI  string
	ExpiresAt    time.Time
}

// StartPKCE creates a PKCE S256 authorization URL targeting http://localhost:1455/auth/callback.
func (c *Client) StartPKCE() (*PKCEChallenge, error) {
	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		return nil, err
	}
	verBytes := make([]byte, 64)
	if _, err := rand.Read(verBytes); err != nil {
		return nil, err
	}
	state := hex.EncodeToString(stateBytes)
	verifier := hex.EncodeToString(verBytes)
	sum := sha256.Sum256([]byte(verifier))
	challenge := strings.TrimRight(base64.URLEncoding.EncodeToString(sum[:]), "=")

	params := url.Values{}
	params.Set("response_type", "code")
	params.Set("client_id", c.clientID())
	params.Set("redirect_uri", DefaultRedirectURI)
	params.Set("scope", DefaultScopes)
	params.Set("state", state)
	params.Set("code_challenge", challenge)
	params.Set("code_challenge_method", "S256")
	params.Set("id_token_add_organizations", "true")
	params.Set("codex_cli_simplified_flow", "true")

	return &PKCEChallenge{
		State:        state,
		CodeVerifier: verifier,
		AuthorizeURL: c.authBase() + "/oauth/authorize?" + params.Encode(),
		RedirectURI:  DefaultRedirectURI,
		ExpiresAt:    c.now().Add(30 * time.Minute),
	}, nil
}

// ParseCallbackInput extracts code and optional state from a pasted localhost:1455 callback URL or bare code.
func ParseCallbackInput(input string) (code, state string, err error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", "", errors.New("请粘贴完整的回调地址或授权码")
	}
	if strings.Contains(s, "://") || strings.Contains(s, "?") || strings.Contains(s, "code=") {
		qStr := s
		if u, parseErr := url.Parse(s); parseErr == nil && u.RawQuery != "" {
			qStr = u.RawQuery
		} else if idx := strings.IndexByte(s, '?'); idx >= 0 {
			qStr = s[idx+1:]
		}
		q, parseErr := url.ParseQuery(qStr)
		if parseErr != nil {
			return "", "", errors.New("无法解析回调 URL 参数")
		}
		if errDesc := firstNonEmpty(q.Get("error_description"), q.Get("error")); errDesc != "" {
			return "", "", fmt.Errorf("授权回调包含错误: %s", errDesc)
		}
		code = strings.TrimSpace(q.Get("code"))
		state = strings.TrimSpace(q.Get("state"))
		if code == "" {
			return "", "", errors.New("回调 URL 中缺少 code 参数")
		}
		return code, state, nil
	}
	return s, "", nil
}

// ExchangeAuthCode exchanges an authorization code + PKCE verifier at /oauth/token.
func (c *Client) ExchangeAuthCode(ctx context.Context, code, codeVerifier, redirectURI, proxyURL string) (*AuthResult, error) {
	if redirectURI == "" {
		redirectURI = DefaultRedirectURI
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", c.clientID())
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", codeVerifier)

	return c.postTokenForm(ctx, form, "", proxyURL)
}

// Refresh rotates a refresh_token and returns the new AuthResult.
// Returns an error wrapping ErrTerminalAuth when upstream indicates the RT is permanently invalid/reused/revoked.
func (c *Client) Refresh(ctx context.Context, refreshToken, proxyURL string) (*AuthResult, error) {
	if strings.TrimSpace(refreshToken) == "" || refreshToken == vault.PlaceholderRefreshToken {
		return nil, fmt.Errorf("%w: 缺少可用的 refresh_token", ErrTerminalAuth)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", c.clientID())
	form.Set("scope", RefreshScopes)

	return c.postTokenForm(ctx, form, refreshToken, proxyURL)
}

func (c *Client) postTokenForm(ctx context.Context, form url.Values, prevRT, proxyURL string) (*AuthResult, error) {
	hc, err := c.httpClient(proxyURL, 25*time.Second)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authBase()+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 /oauth/token 失败: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		errMsg := extractOAuthError(raw)
		if isTerminalOAuthError(res.StatusCode, errMsg) {
			return nil, fmt.Errorf("%w (%d): %s", ErrTerminalAuth, res.StatusCode, errMsg)
		}
		return nil, fmt.Errorf("上游令牌接口临时异常 (%d): %s", res.StatusCode, errMsg)
	}

	var tr tokenResponse
	if err := json.Unmarshal(raw, &tr); err != nil {
		return nil, fmt.Errorf("解析令牌响应失败: %w", err)
	}
	if tr.AccessToken == "" {
		return nil, errors.New("上游未返回 access_token")
	}
	rt := tr.RefreshToken
	if rt == "" && prevRT != "" {
		rt = prevRT
	}
	ui := ExtractUserInfo(tr.IDToken, tr.AccessToken)
	atExp := ExtractAccessTokenExp(tr.AccessToken, tr.ExpiresIn, c.now())

	return &AuthResult{
		Bundle: vault.TokenBundle{
			AuthMode:         "chatgpt",
			AccessToken:      tr.AccessToken,
			RefreshToken:     rt,
			IDToken:          tr.IDToken,
			ChatGPTAccountID: ui.ChatGPTAccountID,
		},
		UserInfo:    ui,
		ATExpiresAt: atExp,
		ExpiresIn:   tr.ExpiresIn,
	}, nil
}

// Revoke performs a best-effort OAuth token revocation against /oauth/revoke.
func (c *Client) Revoke(ctx context.Context, refreshToken, proxyURL string) error {
	if strings.TrimSpace(refreshToken) == "" || refreshToken == vault.PlaceholderRefreshToken {
		return nil
	}
	hc, err := c.httpClient(proxyURL, 15*time.Second)
	if err != nil {
		return err
	}
	form := url.Values{}
	form.Set("client_id", c.clientID())
	form.Set("token", refreshToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authBase()+"/oauth/revoke", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	if res.StatusCode >= 500 {
		return fmt.Errorf("revoke failed with status %d", res.StatusCode)
	}
	return nil
}

// FetchUsage queries /backend-api/wham/usage for 5h/7d rate limit windows and credit balances.
func (c *Client) FetchUsage(ctx context.Context, accessToken, chatgptAccountID, proxyURL string) (store.QuotaSnapshot, error) {
	var snap store.QuotaSnapshot
	if strings.TrimSpace(accessToken) == "" {
		return snap, errors.New("缺少 access_token")
	}
	hc, err := c.httpClient(proxyURL, 20*time.Second)
	if err != nil {
		return snap, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.chatgptBase()+"/backend-api/wham/usage", nil)
	if err != nil {
		return snap, err
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if strings.TrimSpace(chatgptAccountID) != "" {
		req.Header.Set("chatgpt-account-id", strings.TrimSpace(chatgptAccountID))
	}

	res, err := hc.Do(req)
	if err != nil {
		return snap, fmt.Errorf("请求额度接口失败: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return snap, fmt.Errorf("%w (%d): %s", ErrTerminalAuth, res.StatusCode, extractOAuthError(raw))
	}
	if res.StatusCode != http.StatusOK {
		return snap, fmt.Errorf("额度查询失败 (%d): %s", res.StatusCode, extractOAuthError(raw))
	}

	type window struct {
		UsedPercent        float64 `json:"used_percent"`
		LimitWindowSeconds int64   `json:"limit_window_seconds"`
		ResetAfterSeconds  int64   `json:"reset_after_seconds"`
		ResetAt            int64   `json:"reset_at"`
	}
	var payload struct {
		RateLimit *struct {
			Allowed         bool    `json:"allowed"`
			LimitReached    bool    `json:"limit_reached"`
			PrimaryWindow   *window `json:"primary_window"`
			SecondaryWindow *window `json:"secondary_window"`
		} `json:"rate_limit"`
		Credits *struct {
			HasCredits bool    `json:"has_credits"`
			Unlimited  bool    `json:"unlimited"`
			Balance    *string `json:"balance"`
		} `json:"credits"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return snap, fmt.Errorf("解析额度响应失败: %w", err)
	}

	now := c.now().Unix()
	windowReset := func(w *window) string {
		if w == nil {
			return ""
		}
		if w.ResetAt > 0 {
			return store.FormatTime(w.ResetAt)
		}
		if w.ResetAfterSeconds > 0 {
			return store.FormatTime(now + w.ResetAfterSeconds)
		}
		return ""
	}
	snap.Allowed = true
	if payload.RateLimit != nil {
		snap.Allowed = payload.RateLimit.Allowed
		snap.LimitReached = payload.RateLimit.LimitReached
		if payload.RateLimit.PrimaryWindow != nil {
			snap.PrimaryUsedPercent = payload.RateLimit.PrimaryWindow.UsedPercent
			snap.PrimaryWindowSeconds = payload.RateLimit.PrimaryWindow.LimitWindowSeconds
			snap.PrimaryResetAt = windowReset(payload.RateLimit.PrimaryWindow)
		}
		if payload.RateLimit.SecondaryWindow != nil {
			snap.SecondaryUsedPercent = payload.RateLimit.SecondaryWindow.UsedPercent
			snap.SecondaryWindowSeconds = payload.RateLimit.SecondaryWindow.LimitWindowSeconds
			snap.SecondaryResetAt = windowReset(payload.RateLimit.SecondaryWindow)
		}
	}
	if payload.Credits != nil {
		snap.HasCredits = payload.Credits.HasCredits
		snap.Unlimited = payload.Credits.Unlimited
		if payload.Credits.Balance != nil {
			snap.Balance = *payload.Credits.Balance
		}
	}
	return snap, nil
}

func extractOAuthError(raw []byte) string {
	var parsed struct {
		Error            any    `json:"error"`
		ErrorDescription string `json:"error_description"`
		Detail           string `json:"detail"`
		Message          string `json:"message"`
	}
	if json.Unmarshal(raw, &parsed) == nil {
		var code string
		switch e := parsed.Error.(type) {
		case string:
			code = e
		case map[string]any:
			if m, ok := e["code"].(string); ok && m != "" {
				code = m
			}
			if m, ok := e["message"].(string); ok && m != "" {
				if code != "" {
					code += ": " + m
				} else {
					code = m
				}
			}
		}
		parts := []string{}
		if code != "" {
			parts = append(parts, code)
		}
		if parsed.ErrorDescription != "" {
			parts = append(parts, parsed.ErrorDescription)
		}
		if parsed.Detail != "" {
			parts = append(parts, parsed.Detail)
		}
		if parsed.Message != "" {
			parts = append(parts, parsed.Message)
		}
		if len(parts) > 0 {
			return strings.Join(parts, " - ")
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200]
	}
	if s == "" {
		return "empty upstream error"
	}
	return s
}

func isTerminalOAuthError(status int, errText string) bool {
	low := strings.ToLower(errText)
	for _, needle := range []string{
		"invalid_grant",
		"refresh_token_reused",
		"token_revoked",
		"revoked",
		"invalid_token",
		"account_suspended",
		"account_deactivated",
		"invalid_client",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return status == http.StatusUnauthorized
}
