// Package cleanip asks cleanip.io about an address, with the key of a paid
// plan. Only the address is sent, nothing about who uses it.
package cleanip

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/egressstore"
)

const (
	// Name marks answers from here.
	Name = "cleanip"

	endpoint  = "https://cleanip.io/mcp"
	protocol  = "2025-06-18"
	timeout   = 10 * time.Second
	bodyLimit = 64 << 10
)

var (
	// ErrKey: there is no usable key, or the service refuses it.
	ErrKey = errors.New("CleanIP 密钥不可用")
	// ErrQuota: no further addresses can be looked up for now.
	ErrQuota = errors.New("CleanIP 额度已用完")
	// ErrAnswer: the service answered, but not about this address.
	ErrAnswer = errors.New("CleanIP 返回的内容无法识别")
)

// RetryError says when the service wants to be asked again.
type RetryError struct{ After time.Duration }

func (e *RetryError) Error() string { return "CleanIP 要求稍后再查" }

// Client looks up addresses one at a time.
type Client struct {
	keyFile string
	// Replaced in tests.
	URL  string
	HTTP *http.Client

	mu      sync.Mutex
	session string
	id      int64
}

// New returns a client that reads its key from a file. The file may appear or
// change later. It must not be readable by anybody else.
func New(keyFile string) *Client {
	return &Client{keyFile: keyFile, URL: endpoint, HTTP: &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Ready reports whether there is a key at all.
func (c *Client) Ready() bool {
	_, err := c.key()
	return err == nil
}

func (c *Client) key() (string, error) {
	f, err := os.Open(c.keyFile)
	if err != nil {
		return "", fmt.Errorf("%w: 没有密钥文件", ErrKey)
	}
	defer f.Close()
	info, err := f.Stat()
	// Windows, where only developers run this, has no such bits and shows
	// every file as readable by all.
	open := err == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0
	if err != nil || !info.Mode().IsRegular() || open {
		return "", fmt.Errorf("%w: 密钥文件的权限必须是 0600", ErrKey)
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4096))
	key := strings.TrimSpace(string(raw))
	if err != nil || key == "" || strings.ContainsAny(key, " \t\r\n") {
		return "", fmt.Errorf("%w: 密钥文件的内容无效", ErrKey)
	}
	return key, nil
}

type reply struct {
	Result *struct {
		IsError    bool            `json:"isError"`
		Structured json.RawMessage `json:"structuredContent"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// errSession: the service wants a session first.
var errSession = errors.New("session required")

// Check looks up one address.
func (c *Client) Check(ctx context.Context, addr netip.Addr) (egressstore.Lookup, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key, err := c.key()
	if err != nil {
		return egressstore.Lookup{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*timeout)
	defer cancel()
	call := map[string]any{"name": "check_ip", "arguments": map[string]string{"ip": addr.String()}}
	r, err := c.call(ctx, key, "tools/call", call)
	if errors.Is(err, errSession) {
		c.session = ""
		if err = c.begin(ctx, key); err == nil {
			r, err = c.call(ctx, key, "tools/call", call)
		}
	}
	if errors.Is(err, errSession) {
		err = ErrAnswer
	}
	if err != nil {
		return egressstore.Lookup{}, err
	}
	l, err := read(r, addr)
	if err != nil {
		return egressstore.Lookup{}, err
	}
	// Raw answers are visible to administrators. Reject an echoed key even
	// in unknown fields or escaped JSON strings before storing any part.
	decoder := json.NewDecoder(bytes.NewReader(l.Raw))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return l, nil
		}
		if value, ok := token.(string); err != nil || ok && strings.Contains(value, key) {
			return egressstore.Lookup{}, ErrAnswer
		}
	}
}

func (c *Client) begin(ctx context.Context, key string) error {
	if _, err := c.call(ctx, key, "initialize", map[string]any{
		"protocolVersion": protocol, "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "ip-check", "version": "1"},
	}); err != nil {
		return err
	}
	_, err := c.call(ctx, key, "notifications/initialized", nil)
	return err
}

func (c *Client) call(ctx context.Context, key, method string, params any) (reply, error) {
	var out reply
	body := map[string]any{"jsonrpc": "2.0", "method": method}
	notice := strings.HasPrefix(method, "notifications/")
	if !notice {
		c.id++
		body["id"] = c.id
	}
	if params != nil {
		body["params"] = params
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(raw))
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", protocol)
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		// Transport errors can include arbitrary response text.
		return out, errors.New("CleanIP 连接失败")
	}
	defer res.Body.Close()
	if id := res.Header.Get("Mcp-Session-Id"); id != "" {
		c.session = id
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized, res.StatusCode == http.StatusForbidden:
		return out, ErrKey
	case res.StatusCode == http.StatusPaymentRequired:
		return out, ErrQuota
	case res.StatusCode == http.StatusTooManyRequests:
		return out, &RetryError{After: retryAfter(res.Header.Get("Retry-After"))}
	case res.StatusCode == http.StatusNotFound && c.session != "":
		return out, errSession
	case notice && res.StatusCode/100 == 2:
		return out, nil
	}
	answer, err := message(res)
	if err != nil {
		return out, ErrAnswer
	}
	if res.StatusCode/100 != 2 && !json.Valid(answer) {
		return out, fmt.Errorf("CleanIP 返回 HTTP %d", res.StatusCode)
	}
	if json.Unmarshal(answer, &out) != nil {
		return out, ErrAnswer
	}
	if out.Error != nil {
		text := strings.ToLower(out.Error.Message)
		switch {
		case strings.Contains(text, "session") || strings.Contains(text, "initializ"):
			return out, errSession
		case overQuota(text):
			return out, ErrQuota
		}
		return out, fmt.Errorf("CleanIP 返回错误 %d", out.Error.Code)
	}
	if res.StatusCode/100 != 2 {
		return out, fmt.Errorf("CleanIP 返回 HTTP %d", res.StatusCode)
	}
	return out, nil
}

// message reads the answer, which may come as an event stream.
func message(res *http.Response) ([]byte, error) {
	body := io.LimitReader(res.Body, bodyLimit+1)
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		raw, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		if len(raw) > bodyLimit {
			return nil, ErrAnswer
		}
		return raw, nil
	}
	lines := bufio.NewScanner(body)
	lines.Buffer(nil, bodyLimit)
	var data []byte
	for lines.Scan() {
		line := lines.Text()
		if part, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(part, " ")...)
			continue
		}
		if line == "" && len(data) > 0 {
			var is struct {
				ID any `json:"id"`
			}
			if json.Unmarshal(data, &is) == nil && is.ID != nil {
				return data, nil
			}
			data = nil
		}
	}
	if len(data) > 0 {
		return data, nil
	}
	return nil, ErrAnswer
}

func retryAfter(raw string) time.Duration {
	wait := time.Minute
	if n, err := strconv.Atoi(raw); err == nil {
		wait = time.Duration(min(n, 86400)) * time.Second
	} else if at, err := http.ParseTime(raw); err == nil {
		wait = time.Until(at)
	}
	return min(max(wait, 10*time.Second), 24*time.Hour)
}

func overQuota(text string) bool {
	for _, word := range []string{"quota", "额度", "limit", "上限", "exceed"} {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

func read(r reply, addr netip.Addr) (egressstore.Lookup, error) {
	if r.Result == nil {
		return egressstore.Lookup{}, ErrAnswer
	}
	raw := []byte(r.Result.Structured)
	if len(raw) == 0 || string(raw) == "null" {
		raw = nil
		for _, c := range r.Result.Content {
			if c.Type == "text" && json.Valid([]byte(c.Text)) {
				raw = []byte(c.Text)
				break
			}
		}
	}
	if r.Result.IsError {
		for _, c := range r.Result.Content {
			if overQuota(strings.ToLower(c.Text)) {
				return egressstore.Lookup{}, ErrQuota
			}
		}
		return egressstore.Lookup{}, ErrAnswer
	}
	return Parse(raw, addr)
}

// Parse reads the parts of an answer that have columns of their own. A part of
// another kind than expected counts as missing, so that a change of the service
// costs a column and not the whole answer, which is kept anyway.
func Parse(raw []byte, addr netip.Addr) (egressstore.Lookup, error) {
	l := egressstore.Lookup{Addr: addr, Source: Name}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return l, ErrAnswer
	}
	if got, err := netip.ParseAddr(text(top["ip"])); err != nil || got.Unmap() != addr {
		return l, ErrAnswer
	}
	var packed bytes.Buffer
	if json.Compact(&packed, raw) != nil {
		return l, ErrAnswer
	}
	l.Raw = packed.Bytes()
	l.Score, l.Grade = percent(top["cleanip_score"]), text(top["grade"])
	l.Type, l.Nature = text(top["ip_type"]), text(top["native_or_broadcast"])
	risk, scores, location, network := object(top["risk"]), object(top["scenario_scores"]), object(top["location"]), object(top["network"])
	l.AI = percent(scores["ai_subscription"])
	l.ISO, l.City = strings.ToUpper(text(location["country_code"])), text(location["city"])
	if len(l.ISO) != 2 {
		l.ISO = ""
	}
	l.Flags = egressstore.LookupFlags{
		VPN: flag(risk["vpn"]), Proxy: flag(risk["proxy"]), ResidentialProxy: flag(risk["residential_proxy"]), Tor: flag(risk["tor"]), Relay: flag(risk["relay"]),
		Hosting: flag(risk["hosting"]), Abuser: flag(risk["abuser"]), Mobile: flag(risk["mobile"]), Anycast: flag(risk["anycast"]),
	}
	l.Reports, l.Level = number(risk["abuse_reports"]), text(risk["level"])
	l.ASN, l.Operator = number(network["asn"]), text(network["organization"])
	if at, err := time.Parse(time.RFC3339, text(top["data_as_of"])); err == nil {
		l.DataAt = at.UTC()
	}
	return l, nil
}

func object(raw json.RawMessage) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	_ = json.Unmarshal(raw, &out)
	return out
}

func text(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	if r := []rune(strings.TrimSpace(s)); len(r) > 120 {
		return string(r[:120])
	} else {
		return string(r)
	}
}

func flag(raw json.RawMessage) *bool {
	var v *bool
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

func number(raw json.RawMessage) *int64 {
	var v *int64
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

func percent(raw json.RawMessage) *int {
	var n *float64
	if json.Unmarshal(raw, &n) != nil || n == nil || !(*n >= 0 && *n <= 100) {
		return nil
	}
	v := int(*n)
	return &v
}
