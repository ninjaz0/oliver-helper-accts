package oauth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Account health states shared with the store layer.
const (
	HealthHealthy     = "healthy"
	HealthRateLimited = "rate_limited"
	HealthDowngraded  = "downgraded"
	HealthBanned      = "banned"
	HealthAuthInvalid = "auth_invalid"
	HealthProbeError  = "probe_error"

	ProbeL1Refresh   = "l1_refresh"
	ProbeL2Usage     = "l2_usage"
	ProbeL3Responses = "l3_responses"

	// DefaultProbeModel is the default Codex model used for L3 deep probes.
	// If upstream retires it with 400 model_not_found, ProbeCodexResponses
	// automatically discovers a current model via /backend-api/codex/models.
	DefaultProbeModel = "gpt-6.3-astra"

	probeModelCacheTTL = 6 * time.Hour
)

// UpstreamError keeps the HTTP status, headers and a bounded copy of the body
// so that health classification never depends on the (redacted) error text.
// Error() only ever exposes the operation and status code.
type UpstreamError struct {
	Op       string
	Status   int
	Header   http.Header
	Body     []byte
	terminal bool
}

func (e *UpstreamError) Error() string {
	if e.terminal {
		return fmt.Sprintf("%s (%d): %s", e.Op, e.Status, ErrTerminalAuth.Error())
	}
	return fmt.Sprintf("%s (%d)", e.Op, e.Status)
}

// Unwrap lets errors.Is(err, ErrTerminalAuth) keep working for callers.
func (e *UpstreamError) Unwrap() error {
	if e.terminal {
		return ErrTerminalAuth
	}
	return nil
}

func responseError(operation string, res *http.Response, raw []byte) error {
	var header http.Header
	if res != nil {
		header = res.Header.Clone()
	}
	status := 0
	if res != nil {
		status = res.StatusCode
	}
	return &UpstreamError{Op: operation, Status: status, Header: header, Body: raw, terminal: isTerminalOAuthError(status, raw)}
}

// Classification is the unified result of mapping an upstream response to an
// account health state. Reason is a short, credential-free Chinese summary.
type Classification struct {
	Status             string
	Code               string
	Reason             string
	HTTPStatus         int
	TeamLinked         bool  // deactivated_workspace: mark every account of the same workspace
	NeedsRefreshVerify bool  // plain 401: verify with one refresh before judging
	Strike403          bool  // structured, non-ban 403: counts toward the 3h window
	ResetAt            int64 // rate limit recovery point (unix seconds)
}

// Severe reports whether the state is an account-level failure that may
// trigger automatic replacement.
func (c Classification) Severe() bool {
	switch c.Status {
	case HealthBanned, HealthAuthInvalid, HealthDowngraded, HealthRateLimited:
		return true
	}
	return false
}

var (
	bannedCodePattern  = regexp.MustCompile(`^(?:workspace|account|organization|org)_(?:deactivated|disabled|suspended)$`)
	bannedCodeReversed = regexp.MustCompile(`^(?:deactivated|disabled|suspended)_(?:workspace|account|organization|org)$`)
	authInvalidCodes   = map[string]bool{
		"invalid_grant": true, "invalid_refresh_token": true, "app_session_terminated": true,
		"refresh_token_reused": true, "refresh_token_invalidated": true, "token_revoked": true,
		"token_invalidated": true, "token_expired": true, "invalid_token": true,
		"invalid_client": true, "unauthorized_client": true, "access_denied": true,
	}
	cfBlockPattern = regexp.MustCompile(`(?i)error code:?\s*1010\b`)
)

func isBannedCode(code string) bool {
	switch code {
	case "deactivated_workspace", "account_banned", "user_deactivated", "user_banned":
		return true
	}
	return bannedCodePattern.MatchString(code) || bannedCodeReversed.MatchString(code)
}

func normCode(v any) string {
	switch t := v.(type) {
	case string:
		return strings.ToLower(strings.TrimSpace(t))
	case float64:
		return strconv.FormatInt(int64(t), 10)
	}
	return ""
}

// structuredCodes extracts machine-readable error codes from the documented
// JSON paths only. Free-text "message" fields are never scanned for bans.
func structuredCodes(body map[string]any) []string {
	var out []string
	add := func(v any) {
		if c := normCode(v); c != "" {
			out = append(out, c)
		}
	}
	if body == nil {
		return nil
	}
	add(body["code"])
	switch e := body["error"].(type) {
	case string:
		add(e) // OAuth style {"error":"invalid_grant"}
	case map[string]any:
		add(e["code"])
		add(e["type"])
	}
	if resp, ok := body["response"].(map[string]any); ok {
		if e, ok := resp["error"].(map[string]any); ok {
			add(e["code"])
		}
	}
	if d, ok := body["detail"].(map[string]any); ok {
		add(d["code"])
	}
	return out
}

func parseJSONBody(raw []byte) map[string]any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var body map[string]any
	if json.Unmarshal(trimmed, &body) != nil {
		return nil
	}
	return body
}

func looksHTML(header http.Header, raw []byte) bool {
	if header != nil && strings.Contains(strings.ToLower(header.Get("Content-Type")), "text/html") {
		return true
	}
	head := strings.ToLower(string(bytes.TrimSpace(raw[:min(len(raw), 64)])))
	return strings.HasPrefix(head, "<!doctype") || strings.HasPrefix(head, "<html") || strings.HasPrefix(head, "<head") || strings.HasPrefix(head, "<body")
}

func isCloudflareBlock(header http.Header, body map[string]any, raw []byte) bool {
	if body != nil {
		cf, _ := body["cloudflare_error"].(bool)
		code := normCode(body["code"])
		if code == "" {
			code = normCode(body["error_code"])
		}
		if (cf || (header != nil && strings.TrimSpace(header.Get("cf-ray")) != "")) && code == "1010" {
			return true
		}
		if normCode(body["error_name"]) == "browser_signature_banned" {
			return true
		}
	}
	return cfBlockPattern.Match(raw)
}

func hasStructuredErrorFields(body map[string]any, codes []string) bool {
	if len(codes) > 0 {
		return true
	}
	if body == nil {
		return false
	}
	for _, k := range []string{"error", "detail", "message", "code"} {
		if v, ok := body[k]; ok && v != nil {
			switch t := v.(type) {
			case string:
				if strings.TrimSpace(t) != "" {
					return true
				}
			case map[string]any:
				if len(t) > 0 {
					return true
				}
			default:
				return true
			}
		}
	}
	return false
}

func hasWorkspaceMismatch(body map[string]any, codes []string) bool {
	for _, code := range codes {
		if code == "sa_server_user_does_not_belong_to_workspace" {
			return true
		}
	}
	if body == nil {
		return false
	}
	for _, obj := range []map[string]any{body, nestedErr(body)} {
		if obj == nil {
			continue
		}
		for _, k := range []string{"code", "message", "detail"} {
			if s, ok := obj[k].(string); ok && strings.Contains(strings.ToLower(s), "sa_server_user_does_not_belong_to_workspace") {
				return true
			}
		}
	}
	if d, ok := body["detail"].(map[string]any); ok {
		for _, k := range []string{"code", "message"} {
			if s, ok := d[k].(string); ok && strings.Contains(strings.ToLower(s), "sa_server_user_does_not_belong_to_workspace") {
				return true
			}
		}
	}
	return false
}

// ClassifyHTTP maps a non-success upstream response to a health state using
// sub2api-style anti-false-positive rules.
func ClassifyHTTP(status int, header http.Header, raw []byte, now time.Time) Classification {
	body := parseJSONBody(raw)
	codes := structuredCodes(body)
	c := Classification{HTTPStatus: status}

	if status >= 500 {
		if status == http.StatusServiceUnavailable && isCloudflareBlock(header, body, raw) {
			c.Status, c.Code, c.Reason = HealthProbeError, "cf_1010", "被 Cloudflare 拦截，非账号问题"
			return c
		}
		c.Status, c.Code, c.Reason = HealthProbeError, fmt.Sprintf("http_%d", status), "上游暂时异常"
		return c
	}
	if status == http.StatusConflict {
		if hasWorkspaceMismatch(body, codes) {
			c.Status, c.Code, c.Reason = HealthBanned, "workspace_mismatch_409", "账号已不属于该工作区"
			return c
		}
	}
	if status == http.StatusForbidden {
		// Edge/WAF blocks say nothing about the account. Never count them.
		if isCloudflareBlock(header, body, raw) {
			c.Status, c.Code, c.Reason = HealthProbeError, "cf_1010", "被 Cloudflare 拦截，非账号问题"
			return c
		}
	}
	for _, code := range codes {
		if isBannedCode(code) {
			c.Status, c.Code, c.Reason = HealthBanned, code, "账号或工作区已停用"
			c.TeamLinked = code == "deactivated_workspace" && (status == 0 || status == http.StatusPaymentRequired || status == http.StatusForbidden || status == http.StatusUnauthorized)
			return c
		}
	}
	for _, code := range codes {
		if code == "usage_limit_reached" || code == "rate_limit_exceeded" {
			c.Status, c.Code, c.Reason = HealthRateLimited, code, "额度已用尽"
			c.ResetAt = rateLimitReset(header, body, now)
			return c
		}
	}
	for _, code := range codes {
		if authInvalidCodes[code] {
			c.Status, c.Code, c.Reason = HealthAuthInvalid, code, "登录凭据已失效"
			return c
		}
	}
	switch {
	case status == http.StatusUnauthorized:
		if body != nil && normCode(body["detail"]) == "unauthorized" {
			c.Status, c.Code, c.Reason = HealthAuthInvalid, "unauthorized", "登录凭据已失效"
			c.NeedsRefreshVerify = true
			return c
		}
		c.Status, c.Code, c.Reason = HealthProbeError, "http_401", "鉴权失败，待刷新复核"
		c.NeedsRefreshVerify = true
	case status == http.StatusForbidden:
		if !hasStructuredErrorFields(body, codes) {
			code := "http_403_unstructured"
			if looksHTML(header, raw) {
				code = "html_403"
			}
			c.Status, c.Code, c.Reason = HealthProbeError, code, "上游返回拦截页，非账号问题"
			return c
		}
		c.Status, c.Code, c.Reason = HealthProbeError, "http_403", "上游拒绝访问"
		c.Strike403 = true
	case status == http.StatusTooManyRequests:
		c.Status, c.Code, c.Reason = HealthRateLimited, "http_429", "请求受限"
		c.ResetAt = rateLimitReset(header, body, now)
	default:
		c.Status, c.Code, c.Reason = HealthProbeError, fmt.Sprintf("http_%d", status), "上游暂时异常"
	}
	return c
}

// ClassifyError maps any client error (HTTP, OAuth or network) to a health state.
func ClassifyError(err error, now time.Time) Classification {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ClassifyHTTP(ue.Status, ue.Header, ue.Body, now)
	}
	if errors.Is(err, ErrTerminalAuth) {
		return Classification{Status: HealthAuthInvalid, Code: "invalid_refresh_token", Reason: "登录凭据已失效"}
	}
	var se *streamError
	if errors.As(err, &se) {
		return se.c
	}
	return Classification{Status: HealthProbeError, Code: "network_error", Reason: "网络或代理异常"}
}

func headerSeconds(h http.Header, key string) (float64, bool) {
	if h == nil {
		return 0, false
	}
	raw := strings.TrimSpace(h.Get(key))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// rateLimitReset picks the most conservative (latest) recovery point among
// Codex headers, Retry-After and the JSON body. Unknown resets default to 10m.
func rateLimitReset(h http.Header, body map[string]any, now time.Time) int64 {
	base := now.Unix()
	var best int64
	consider := func(ts int64) {
		if ts > base && ts > best {
			best = ts
		}
	}
	primary, hasPrimary := headerSeconds(h, "x-codex-primary-reset-after-seconds")
	secondary, hasSecondary := headerSeconds(h, "x-codex-secondary-reset-after-seconds")
	secondaryUsed, hasSecondaryUsed := headerSeconds(h, "x-codex-secondary-used-percent")
	primaryUsed, hasPrimaryUsed := headerSeconds(h, "x-codex-primary-used-percent")
	exhausted := false
	if hasSecondary && secondaryUsed >= 100 {
		consider(base + int64(math.Ceil(secondary)))
		exhausted = true
	}
	if hasPrimary && primaryUsed >= 100 {
		consider(base + int64(math.Ceil(primary)))
		exhausted = true
	}
	if !exhausted {
		if hasPrimary && !hasPrimaryUsed {
			consider(base + int64(math.Ceil(primary)))
		}
		if hasSecondary && !hasSecondaryUsed {
			consider(base + int64(math.Ceil(secondary)))
		}
		if best == 0 && hasPrimary {
			consider(base + int64(math.Ceil(primary)))
		}
		if best == 0 && hasSecondary {
			consider(base + int64(math.Ceil(secondary)))
		}
	}
	if h != nil {
		if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
			if secs, err := strconv.ParseInt(ra, 10, 64); err == nil && secs >= 0 {
				consider(base + secs)
			} else if t, err := http.ParseTime(ra); err == nil {
				consider(t.Unix())
			}
		}
	}
	for _, obj := range []map[string]any{body, nestedErr(body)} {
		if obj == nil {
			continue
		}
		if v, ok := obj["resets_at"].(float64); ok {
			consider(int64(v))
		}
		if v, ok := obj["resets_in_seconds"].(float64); ok {
			consider(base + int64(math.Ceil(v)))
		}
	}
	if best == 0 {
		best = base + 600
	}
	return best
}

func nestedErr(body map[string]any) map[string]any {
	if body == nil {
		return nil
	}
	e, _ := body["error"].(map[string]any)
	return e
}

// UsageResult is the parsed /backend-api/wham/usage response.
type UsageResult struct {
	Quota             store.QuotaSnapshot
	PlanType          string
	AccountID         string `json:"-"`
	Email             string `json:"-"`
	IdentityMalformed bool   `json:"-"`
}

// ClassifyUsage inspects a successful usage response for subscription
// downgrades and exhausted windows.
func ClassifyUsage(res UsageResult, expectedPlan string, now time.Time) Classification {
	plan := strings.ToLower(strings.TrimSpace(res.PlanType))
	expected := strings.ToLower(strings.TrimSpace(expectedPlan))
	if plan == "free" && expected != "" && expected != "free" {
		return Classification{Status: HealthDowngraded, Code: "downgraded_free", Reason: "会员已降级为免费版", HTTPStatus: http.StatusOK}
	}
	q := res.Quota
	if !q.Allowed || q.LimitReached || q.PrimaryUsedPercent >= 100 || q.SecondaryUsedPercent >= 100 {
		reset := int64(0)
		pick := func(raw string) {
			if t, err := time.Parse(time.RFC3339, raw); err == nil && t.Unix() > reset {
				reset = t.Unix()
			}
		}
		if q.SecondaryUsedPercent >= 100 {
			pick(q.SecondaryResetAt)
		}
		if q.PrimaryUsedPercent >= 100 || reset == 0 {
			pick(q.PrimaryResetAt)
		}
		if reset <= now.Unix() {
			reset = now.Unix() + 600
		}
		return Classification{Status: HealthRateLimited, Code: "usage_limit_reached", Reason: "额度已用尽", HTTPStatus: http.StatusOK, ResetAt: reset}
	}
	return Classification{Status: HealthHealthy, HTTPStatus: http.StatusOK}
}

// IsPaidPlan reports whether a plan type should be remembered as the expected tier.
func IsPaidPlan(plan string) bool {
	p := strings.ToLower(strings.TrimSpace(plan))
	return p != "" && p != "free" && p != "unknown"
}

// streamError carries a classification extracted from an SSE failure event.
type streamError struct{ c Classification }

func (e *streamError) Error() string { return "深度探测失败: " + e.c.Code }

func (c *Client) currentProbeModel() string {
	c.probeModelMu.Lock()
	defer c.probeModelMu.Unlock()
	if c.probeModel != "" && c.now().Sub(c.probeModelAt) < probeModelCacheTTL {
		return c.probeModel
	}
	return DefaultProbeModel
}

func (c *Client) rememberProbeModel(slug string) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return
	}
	c.probeModelMu.Lock()
	c.probeModel = slug
	c.probeModelAt = c.now()
	c.probeModelMu.Unlock()
}

func (c *Client) clientVersion() string {
	ua := strings.TrimSpace(c.UserAgent)
	if ua == "" {
		ua = DefaultUserAgent
	}
	if i := strings.IndexByte(ua, '/'); i >= 0 {
		rest := ua[i+1:]
		if j := strings.IndexAny(rest, " \t("); j > 0 {
			rest = rest[:j]
		}
		if rest = strings.TrimSpace(rest); rest != "" {
			return rest
		}
	}
	return "0.166.0"
}

func isUnsupportedModelError(err error) bool {
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.Status != http.StatusBadRequest {
		return false
	}
	body := parseJSONBody(ue.Body)
	for _, code := range structuredCodes(body) {
		if code == "model_not_found" || code == "unsupported_model" || code == "invalid_model" {
			return true
		}
	}
	lower := strings.ToLower(string(ue.Body))
	return strings.Contains(lower, "model_not_found") ||
		(strings.Contains(lower, "model") && strings.Contains(lower, "not supported"))
}

// discoverProbeModel fetches /backend-api/codex/models and picks the first
// listed API-supported model (excluding rejected) according to upstream priority.
func (c *Client) discoverProbeModel(ctx context.Context, accessToken, chatgptAccountID, proxyURL, rejected string) (string, error) {
	hc, err := c.httpClient(proxyURL, 20*time.Second)
	if err != nil {
		return "", err
	}
	endpoint := c.chatgptBase() + "/backend-api/codex/models?client_version=" + c.clientVersion()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if id := strings.TrimSpace(chatgptAccountID); id != "" {
		req.Header.Set("chatgpt-account-id", id)
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", requestError("查询可用模型失败", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return "", requestError("读取模型列表失败", err)
	}
	if res.StatusCode != http.StatusOK {
		return "", responseError("查询可用模型失败", res, raw[:min(len(raw), 64<<10)])
	}
	var parsed struct {
		Models []struct {
			Slug           string `json:"slug"`
			Visibility     string `json:"visibility"`
			SupportedInAPI bool   `json:"supported_in_api"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", errors.New("解析模型列表失败")
	}
	fallback := ""
	for _, m := range parsed.Models {
		slug := strings.TrimSpace(m.Slug)
		if slug == "" || slug == rejected {
			continue
		}
		if m.Visibility == "list" && m.SupportedInAPI {
			return slug, nil
		}
		if fallback == "" && m.SupportedInAPI {
			fallback = slug
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", errors.New("未找到可用的深度探测模型")
}

// ProbeCodexResponses sends the smallest possible streaming request to
// /backend-api/codex/responses and closes the body after the first output event.
// If upstream rejects the configured model with HTTP 400 model_not_found, it
// discovers a live model from /backend-api/codex/models, caches it, and retries once.
func (c *Client) ProbeCodexResponses(ctx context.Context, accessToken, chatgptAccountID, proxyURL string) error {
	if strings.TrimSpace(accessToken) == "" {
		return errors.New("缺少 access_token")
	}
	model := c.currentProbeModel()
	err := c.probeCodexResponsesOnce(ctx, accessToken, chatgptAccountID, proxyURL, model)
	if err == nil || !isUnsupportedModelError(err) {
		return err
	}
	discovered, derr := c.discoverProbeModel(ctx, accessToken, chatgptAccountID, proxyURL, model)
	if derr != nil || discovered == "" || discovered == model {
		return err
	}
	if rerr := c.probeCodexResponsesOnce(ctx, accessToken, chatgptAccountID, proxyURL, discovered); rerr != nil {
		return rerr
	}
	c.rememberProbeModel(discovered)
	return nil
}

func (c *Client) probeCodexResponsesOnce(ctx context.Context, accessToken, chatgptAccountID, proxyURL, model string) error {
	hc, err := c.httpClient(proxyURL, 30*time.Second)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{
		"model":        model,
		"instructions": "Reply OK",
		"input": []map[string]any{{
			"role":    "user",
			"content": []map[string]any{{"type": "input_text", "text": "hi"}},
		}},
		"stream": true,
		"store":  false,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.chatgptBase()+"/backend-api/codex/responses", bytes.NewReader(payload))
	if err != nil {
		return errors.New("无法创建深度探测请求")
	}
	c.applyHeaders(req.Header)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if id := strings.TrimSpace(chatgptAccountID); id != "" {
		req.Header.Set("chatgpt-account-id", id)
	}
	res, err := hc.Do(req)
	if err != nil {
		return requestError("深度探测请求失败", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return responseError("深度探测失败", res, raw)
	}
	sc := bufio.NewScanner(io.LimitReader(res.Body, 256<<10))
	sc.Buffer(make([]byte, 0, 16<<10), 256<<10)
	var event string
	sawLifecycle := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		case !strings.HasPrefix(line, "data:"):
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			if sawLifecycle {
				return nil
			}
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		typ, _ := ev["type"].(string)
		if typ == "" {
			typ = event
		}
		switch typ {
		case "error", "response.failed":
			return &streamError{c: classifyStreamFailure(ev, c.now())}
		case "response.output_text.delta", "response.output_text.done", "response.output_item.added",
			"response.output_item.done", "response.content_part.added", "response.completed":
			return nil
		case "response.created", "response.in_progress":
			sawLifecycle = true
		}
	}
	if err := sc.Err(); err != nil {
		return requestError("读取深度探测流失败", err)
	}
	if sawLifecycle {
		return errors.New("深度探测未收到模型输出或完成事件")
	}
	return errors.New("深度探测未收到有效事件")
}

func classifyStreamFailure(ev map[string]any, now time.Time) Classification {
	var errObj map[string]any
	if resp, ok := ev["response"].(map[string]any); ok {
		errObj, _ = resp["error"].(map[string]any)
	}
	if errObj == nil {
		errObj, _ = ev["error"].(map[string]any)
	}
	if errObj == nil {
		errObj = ev
	}
	raw, _ := json.Marshal(map[string]any{"error": errObj})
	cl := ClassifyHTTP(0, nil, raw, now)
	if cl.Code == "http_0" {
		cl.Code, cl.Reason = "stream_failed", "深度探测返回失败事件"
	}
	return cl
}

// FetchUsageResult is FetchUsage plus the account plan reported by upstream.
func (c *Client) FetchUsageResult(ctx context.Context, accessToken, chatgptAccountID, proxyURL string) (UsageResult, error) {
	var out UsageResult
	raw, err := c.fetchUsageRaw(ctx, accessToken, chatgptAccountID, proxyURL)
	if err != nil {
		return out, err
	}
	q, err := c.parseUsage(raw)
	if err != nil {
		return out, err
	}
	var plan struct {
		PlanType  string `json:"plan_type"`
		AccountID string `json:"account_id"`
		Email     string `json:"email"`
	}
	// Existing pool probes tolerate optional metadata. Only a caller binding a
	// reading to a particular login needs to reject malformed identity fields.
	metadataErr := json.Unmarshal(raw, &plan)
	return UsageResult{Quota: q, PlanType: strings.TrimSpace(plan.PlanType), AccountID: strings.TrimSpace(plan.AccountID),
		Email: strings.TrimSpace(plan.Email), IdentityMalformed: metadataErr != nil}, nil
}
