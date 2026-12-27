package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Decode only what the checkup can use. In particular, never process quota
// requests, grant deliveries, credentials, messages or banners in this path.
type CheckupState struct {
	Result             string        `json:"result"`
	ServerTime         string        `json:"serverTime,omitempty"`
	UserKind           string        `json:"userKind,omitempty"`
	ExclusiveCurrentID string        `json:"exclusiveCurrentId,omitempty"`
	Cards              []checkupCard `json:"exclusiveAccounts"`
	Grants             []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		EndsAt string `json:"endsAt"`
	} `json:"grants"`
	Budgets []struct {
		State   string `json:"state"`
		Status  string `json:"status"`
		ResetAt int64  `json:"resetAt"`
	} `json:"budgets,omitempty"`
	PendingSwap bool `json:"pendingSwap,omitempty"`
	IP          *struct {
		Score  *int `json:"score"`
		Asking bool `json:"asking"`
		Low    bool `json:"low"`
	} `json:"ip,omitempty"`
	Pause    *checkupPause    `json:"ipPause,omitempty"`
	Signin   *checkupPause    `json:"ipSignin,omitempty"`
	Incident *checkupIncident `json:"openaiStatus,omitempty"`
	Update   *UpdatePolicy    `json:"clientUpdate,omitempty"`
}

type checkupIncident struct {
	Source     string   `json:"source"`
	Level      string   `json:"level"`
	Scope      string   `json:"scope"`
	Components []string `json:"components"`
	Expires    string   `json:"expiresAt"`
}
type checkupPause struct {
	Rule        string `json:"rule"`
	CardID      string `json:"cardId"`
	CanContinue bool   `json:"canContinue"`
}
type checkupCard struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	EndsAt         string `json:"endsAt"`
	Login          string `json:"login"`
	SigninLost     bool   `json:"signinLost"`
	PlanType       string `json:"planType"`
	QuotaUpdatedAt string `json:"quotaUpdatedAt"`
	QuotaFailed    bool   `json:"quotaFailed"`
	QuotaError     string `json:"quotaError,omitempty"`
	Quota          []struct {
		Seconds   int      `json:"seconds"`
		Remaining *float64 `json:"remaining"`
		ResetAt   string   `json:"resetAt"`
	} `json:"quota"`
}

// InspectCheckup reads the same device binding as the desktop reporter. No
// Core startup, no state locks, no auth.json or home discovery. The expected
// profile only fences a change of identity. It cannot choose the destination.
func InspectCheckup(ctx context.Context, dir string, expected UIConfig) CheckupState {
	unknown := CheckupState{Result: "unknown"}
	if dir == "" || expected.DeviceID == "" || expected.TenantID == "" {
		return unknown
	}
	read := func() (UIConfig, bool) {
		cfg, _, err := (&Reporter{Dir: dir}).config()
		return cfg, err == nil && cfg.DeviceID == expected.DeviceID && cfg.TenantID == expected.TenantID && cfg.BindingID == expected.BindingID && cfg.ServerURL == expected.ServerURL
	}
	cfg, ok := read()
	if !ok {
		return unknown
	}
	c := Core{tokenPath: filepath.Join(dir, "device-token"), cfg: cfg}
	hc, _, err := c.buildClientLocked()
	if err != nil {
		return unknown
	}
	defer hc.CloseIdleConnections()
	if _, ok := read(); !ok {
		return unknown
	}
	result := checkupCloud(ctx, hc, cfg)
	if _, ok := read(); !ok {
		return unknown
	}
	return result
}

func checkupCloud(ctx context.Context, hc *http.Client, cfg UIConfig) CheckupState {
	unknown := CheckupState{Result: "unknown"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(cfg.ServerURL, "/")+"/agent/v1/state", nil)
	if err != nil {
		return unknown
	}
	announce(req)
	res, err := hc.Do(req)
	if err != nil {
		return CheckupState{Result: checkupFailure(ctx, err)}
	}
	defer res.Body.Close()
	if saysRevoked(res) {
		return CheckupState{Result: "revoked"}
	}
	if res.StatusCode >= 500 && res.StatusCode < 600 {
		return CheckupState{Result: "unavailable"}
	}
	if res.StatusCode != http.StatusOK {
		return CheckupState{Result: "rejected"}
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if err != nil || len(data) > 2<<20 {
		return unknown
	}
	var raw struct {
		CheckupState
		DeviceID string          `json:"deviceId"`
		TenantID string          `json:"tenantId"`
		Official json.RawMessage `json:"openaiStatus"`
	}
	if json.Unmarshal(data, &raw) != nil || raw.DeviceID != cfg.DeviceID || raw.TenantID != cfg.TenantID || raw.Grants == nil {
		return unknown
	}
	if _, err := time.Parse(time.RFC3339Nano, raw.ServerTime); err != nil {
		return unknown
	}
	var incident checkupIncident
	if json.Unmarshal(raw.Official, &incident) == nil && incident.Source == "official" {
		raw.Incident = &incident
	}
	for i, card := range raw.Cards {
		if card.QuotaError != "" {
			raw.Cards[i].QuotaError = ""
			raw.Cards[i].QuotaFailed = true
		}
	}
	raw.Result = "ok"
	return raw.CheckupState
}

func checkupFailure(ctx context.Context, err error) string {
	var netErr net.Error
	if ctx.Err() != nil || errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "failed"
}

// Use the ordinary proxy resolver and the system trust store. GotConn runs
// after CONNECT and certificate verification, before HTTP/1 writes anything.
// Disable h2 (including its preface) and close the fresh connection here.
func CheckupSite(ctx context.Context) string {
	req, _ := http.NewRequestWithContext(ctx, http.MethodHead, "https://chatgpt.com/", nil)
	var settings proxySettings
	env := readProxyEnv()
	proxy, err := resolveProxy(req, http.ProxyFromEnvironment, env, func() proxySettings { settings = readSystemProxy(); return settings })
	if err != nil || proxy != nil && proxy.User != nil {
		return "unknown"
	}
	disabled := proxy == nil && settings.Disabled && !settings.PAC && env.all == "" && firstEnv("HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy") == ""
	tr := newTransport(&tls.Config{MinVersion: tls.VersionTLS12})
	tr.Proxy = http.ProxyURL(proxy)
	return checkupTLS(req, tr, proxy, disabled)
}

func checkupTLS(req *http.Request, tr *http.Transport, proxy *url.URL, disabled bool) string {
	ctx := req.Context()
	tr.DisableKeepAlives = true
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	defer tr.CloseIdleConnections()
	var connected, refused atomic.Bool
	dial := tr.DialContext
	tr.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err == nil {
			context.AfterFunc(ctx, func() { conn.Close() })
		} else if proxy != nil && isLoopbackHost(proxy.Hostname()) && errors.Is(err, syscall.ECONNREFUSED) {
			refused.Store(true)
		}
		return conn, err
	}
	trace := &httptrace.ClientTrace{GotConn: func(c httptrace.GotConnInfo) {
		connected.Store(true)
		c.Conn.Close()
	}}
	res, err := tr.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if res != nil {
		res.Body.Close()
	}
	if ctx.Err() != nil {
		return "timeout"
	}
	if connected.Load() {
		return "ok"
	}
	if refused.Load() {
		return "proxyRefused"
	}
	if checkupFailure(ctx, err) == "timeout" {
		return "timeout"
	}
	if disabled {
		return "proxyOff"
	}
	return "failed"
}
