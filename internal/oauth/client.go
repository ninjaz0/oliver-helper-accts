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
	"sync"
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

	transportMu sync.Mutex
	transports  map[string]*http.Transport

	probeModelMu sync.Mutex
	probeModel   string
	probeModelAt time.Time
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
	tr, err := c.transport(strings.TrimSpace(proxyURL))
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func (c *Client) transport(proxyURL string) (http.RoundTripper, error) {
	if proxyURL == "" && c.HTTPTransport != nil {
		return c.HTTPTransport, nil
	}
	c.transportMu.Lock()
	defer c.transportMu.Unlock()
	if tr := c.transports[proxyURL]; tr != nil {
		return tr, nil
	}
	proxy, err := parseProxyURL(proxyURL)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 10,
	}
	if proxy != nil {
		tr.Proxy = http.ProxyURL(proxy)
	}
	if c.transports == nil {
		c.transports = make(map[string]*http.Transport)
	}
	c.transports[proxyURL] = tr
	return tr, nil
}

// CloseIdleConnections releases cached connections without interrupting active requests.
func (c *Client) CloseIdleConnections() {
	c.transportMu.Lock()
	transports := c.transports
	c.transports = nil
	c.transportMu.Unlock()
	for _, tr := range transports {
		tr.CloseIdleConnections()
	}
	if tr, ok := c.HTTPTransport.(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	}
}

// AuthResult contains the tokens and decoded user identity returned from OAuth exchange/refresh.
type AuthResult struct {
	Bundle      vault.TokenBundle
	UserInfo    UserInfo
	ATExpiresAt int64
	ExpiresIn   int64
	RotatedRT   bool // Upstream supplied a new, non-empty refresh token.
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
	RetryAfter        time.Duration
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
		return nil, errors.New("无法创建设备码请求")
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json")

	res, err := hc.Do(req)
	if err != nil {
		return nil, requestError("请求设备码失败", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode == http.StatusNotFound {
		return nil, errors.New("上游当前未开放设备码登录，请改用 1455 回调或导入 auth.json")
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("上游拒绝设备码请求 (%d)", res.StatusCode)
	}

	var parsed struct {
		DeviceAuthID string `json:"device_auth_id"`
		UserCode     string `json:"user_code"`
		UserCodeAlt  string `json:"usercode"`
		Interval     any    `json:"interval"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, errors.New("解析设备码响应失败")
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
		return nil, errors.New("无法创建设备码轮询请求")
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json")

	res, err := hc.Do(req)
	if err != nil {
		return nil, requestError("设备码轮询失败", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable {
		// A device session never outlives 15 minutes. Avoid overflowing a
		// duration when the upstream asks us to wait longer than that.
		raw := strings.TrimSpace(res.Header.Get("Retry-After"))
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return &DevicePollResult{Pending: true, RetryAfter: time.Duration(min(n, 900)) * time.Second}, nil
		}
		if until, err := http.ParseTime(raw); err == nil {
			if delay := until.Sub(c.now()); delay > 0 {
				return &DevicePollResult{Pending: true, RetryAfter: delay}, nil
			}
		}
	}
	if res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusNotFound {
		return &DevicePollResult{Pending: true}, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("设备码授权被拒绝 (%d)", res.StatusCode)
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

// ParseCallbackInput requires the complete loopback callback with one code and one state.
func ParseCallbackInput(input string) (code, state string, err error) {
	u, err := url.Parse(strings.TrimSpace(input))
	if err != nil || u.Scheme != "http" || u.User != nil || u.Fragment != "" ||
		(u.Host != "localhost:1455" && u.Host != "127.0.0.1:1455") || u.EscapedPath() != "/auth/callback" {
		return "", "", errors.New("请粘贴完整的本机 1455 授权回调地址")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", "", errors.New("无法解析回调 URL 参数")
	}
	if q.Has("error") || q.Has("error_description") {
		return "", "", errors.New("授权回调包含错误，请重新授权")
	}
	if len(q["code"]) != 1 || len(q["state"]) != 1 ||
		strings.TrimSpace(q.Get("code")) == "" || strings.TrimSpace(q.Get("state")) == "" {
		return "", "", errors.New("回调 URL 必须包含唯一且非空的 code 和 state 参数")
	}
	return q.Get("code"), q.Get("state"), nil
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
		return nil, errors.New("无法创建令牌请求")
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := hc.Do(req)
	if err != nil {
		return nil, requestError("请求 /oauth/token 失败", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return nil, responseError("上游令牌请求失败", res, raw)
	}

	var tr tokenResponse
	if err := json.Unmarshal(raw, &tr); err != nil {
		return nil, errors.New("解析令牌响应失败")
	}
	if tr.AccessToken == "" {
		return nil, errors.New("上游未返回 access_token")
	}
	rt := strings.TrimSpace(tr.RefreshToken)
	rotated := rt != "" && rt != strings.TrimSpace(prevRT)
	if !rotated {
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
		RotatedRT:   rotated,
	}, nil
}

// Revoke requires a 2xx response when revoking a usable refresh token.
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
		return errors.New("无法创建令牌撤销请求")
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := hc.Do(req)
	if err != nil {
		return requestError("请求 /oauth/revoke 失败", err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("revoke failed with status %d", res.StatusCode)
	}
	return nil
}

// FetchUsage queries /backend-api/wham/usage for 5h/7d rate limit windows and credit balances.
func (c *Client) FetchUsage(ctx context.Context, accessToken, chatgptAccountID, proxyURL string) (store.QuotaSnapshot, error) {
	res, err := c.FetchUsageResult(ctx, accessToken, chatgptAccountID, proxyURL)
	return res.Quota, err
}

func (c *Client) fetchUsageRaw(ctx context.Context, accessToken, chatgptAccountID, proxyURL string) ([]byte, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("缺少 access_token")
	}
	hc, err := c.httpClient(proxyURL, 20*time.Second)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.chatgptBase()+"/backend-api/wham/usage", nil)
	if err != nil {
		return nil, errors.New("无法创建额度查询请求")
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if strings.TrimSpace(chatgptAccountID) != "" {
		req.Header.Set("chatgpt-account-id", strings.TrimSpace(chatgptAccountID))
	}

	res, err := hc.Do(req)
	if err != nil {
		return nil, requestError("请求额度接口失败", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return nil, responseError("额度查询失败", res, raw)
	}
	return raw, nil
}

func (c *Client) parseUsage(raw []byte) (store.QuotaSnapshot, error) {
	var snap store.QuotaSnapshot
	type window struct {
		// Pointer so an explicit 0% is distinguishable from a missing/null value.
		UsedPercent        *float64 `json:"used_percent"`
		LimitWindowSeconds int64    `json:"limit_window_seconds"`
		ResetAfterSeconds  int64    `json:"reset_after_seconds"`
		ResetAt            int64    `json:"reset_at"`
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
		return snap, errors.New("解析额度响应失败")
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
		// A window only counts as present when it reports a percentage; a
		// window object with a missing/null used_percent must not be
		// recorded as an explicit 0%.
		if w := payload.RateLimit.PrimaryWindow; w != nil {
			snap.HasPrimaryWindow = w.UsedPercent != nil
			if w.UsedPercent != nil {
				snap.PrimaryUsedPercent = *w.UsedPercent
			}
			snap.PrimaryWindowSeconds = w.LimitWindowSeconds
			snap.PrimaryResetAt = windowReset(w)
		}
		if w := payload.RateLimit.SecondaryWindow; w != nil {
			snap.HasSecondaryWindow = w.UsedPercent != nil
			if w.UsedPercent != nil {
				snap.SecondaryUsedPercent = *w.UsedPercent
			}
			snap.SecondaryWindowSeconds = w.LimitWindowSeconds
			snap.SecondaryResetAt = windowReset(w)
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
