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
	"sync"
	"sync/atomic"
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

// InspectCheckup is for inspect-cloud on a Mac without a running Core.
// Use the same read-only lifecycle reconstruction as normal idle presence.
func InspectCheckup(ctx context.Context, dir string, expected UIConfig) CheckupState {
	if dir == "" {
		return CheckupState{Result: "unknown"}
	}
	return inspectionCore(dir, nil).checkupState(ctx, expected)
}

func sameCheckupProfile(cfg, expected UIConfig) bool {
	return cfg.DeviceID == expected.DeviceID && cfg.TenantID == expected.TenantID &&
		cfg.BindingID == expected.BindingID && cfg.ServerURL == expected.ServerURL
}

// The profile only fences identity changes. The running Core owns both the
// destination and the execution state. Never apply the response as a refresh.
func (c *Core) checkupState(parent context.Context, expected UIConfig) CheckupState {
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	unknown := CheckupState{Result: "unknown"}
	local := c.localExecutionState()
	if local == "" || expected.DeviceID == "" || expected.TenantID == "" {
		return unknown
	}
	c.mu.Lock()
	cfg, gen := c.cfg, c.identityGen
	if !sameCheckupProfile(cfg, expected) {
		c.mu.Unlock()
		return unknown
	}
	hc, _, err := c.buildClientLocked()
	c.mu.Unlock()
	if err != nil {
		return unknown
	}
	defer hc.CloseIdleConnections()
	if _, err := ValidateServerURL(cfg.ServerURL, cfg.InsecureLocal); err != nil {
		return unknown
	}
	// A detached inspector has no live identity generation. Recheck the
	// disk binding after opening the client and after receiving the answer.
	current := func() bool {
		if c.HostMode == "none" {
			disk, _, err := (&Reporter{Dir: c.stateDir}).config()
			return err == nil && sameCheckupProfile(disk, expected)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.identityGen == gen && sameCheckupProfile(c.cfg, expected)
	}
	if !current() {
		return unknown
	}
	result := checkupCloud(ctx, hc, cfg, local)
	if !current() {
		return unknown
	}
	return result
}

func checkupCloud(ctx context.Context, hc *http.Client, cfg UIConfig, local string) CheckupState {
	unknown := CheckupState{Result: "unknown"}
	req, err := deviceStateRequest(ctx, cfg.ServerURL, local)
	if err != nil || local == "" {
		return unknown
	}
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
	return checkupSite(req, http.ProxyFromEnvironment, readProxyEnv(), readSystemProxy)
}

func checkupSite(req *http.Request, fromEnv func(*http.Request) (*url.URL, error), env proxyEnv, system func() proxySettings) string {
	var settings proxySettings
	readSettings := sync.OnceValue(system)
	proxy, err := resolveProxy(req, fromEnv, env, readSettings)
	if err != nil || proxy != nil && proxy.User != nil {
		return "unknown"
	}
	if proxy == nil {
		settings = readSettings()
		if settings.PAC {
			return "unknown"
		}
	}
	disabled := proxy == nil && settings.Disabled && env.all == "" && firstEnv("HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy") == ""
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
		} else if proxy != nil && isLoopbackHost(proxy.Hostname()) && errors.Is(err, checkupRefused) {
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
	if ctx.Err() == context.Canceled {
		return "timeout"
	}
	if connected.Load() {
		return "ok"
	}
	if refused.Load() {
		return "proxyRefused"
	}
	if disabled {
		return "proxyOff"
	}
	if checkupFailure(ctx, err) == "timeout" {
		return "timeout"
	}
	return "failed"
}
