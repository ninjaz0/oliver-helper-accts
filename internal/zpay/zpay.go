// Package zpay speaks the page payment protocol of ZPAY, an aggregator that
// is compatible with EasyPay. Amounts are integers in fen everywhere.
package zpay

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const DefaultGateway = "https://zpayz.cn"

// Provider names this channel in stored records.
const Provider = "zpay"

type Config struct {
	PID, Key, CID string
	Gateway       string // origin, default DefaultGateway
	PublicURL     string // origin of this site, for notices and the way back
}

type Client struct {
	cfg  Config
	http *http.Client
}

// New returns nil without an error when the channel is not configured.
func New(cfg Config) (*Client, error) {
	cfg.PID, cfg.Key, cfg.CID = strings.TrimSpace(cfg.PID), strings.TrimSpace(cfg.Key), strings.TrimSpace(cfg.CID)
	if cfg.PID == "" && cfg.Key == "" {
		return nil, nil
	}
	if cfg.PID == "" || cfg.Key == "" {
		return nil, errors.New("ACCTS_ZPAY_PID 与 ACCTS_ZPAY_KEY 必须同时设置")
	}
	if cfg.Gateway == "" {
		cfg.Gateway = DefaultGateway
	}
	for name, raw := range map[string]*string{"ACCTS_ZPAY_GATEWAY": &cfg.Gateway, "ACCTS_PUBLIC_URL": &cfg.PublicURL} {
		*raw = strings.TrimRight(strings.TrimSpace(*raw), "/")
		u, err := url.Parse(*raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
			return nil, fmt.Errorf("%s 必须是 https:// 开头且不带路径的地址", name)
		}
	}
	return &Client{cfg: cfg, http: &http.Client{
		Timeout: 12 * time.Second,
		// The key travels in the address of queries. Never carry it elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Origin is where the browser submits the payment form.
func (c *Client) Origin() string { return c.cfg.Gateway }

func (c *Client) sign(v map[string]string) string {
	keys := make([]string, 0, len(v))
	for k, s := range v {
		if s != "" && k != "sign" && k != "sign_type" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(k + "=" + v[k])
	}
	sum := md5.Sum([]byte(b.String() + c.cfg.Key))
	return hex.EncodeToString(sum[:])
}

// Form returns the address and the signed fields the browser posts.
func (c *Client) Form(no, title string, amount int64) (string, map[string]string) {
	v := map[string]string{
		"pid": c.cfg.PID, "type": "alipay", "out_trade_no": no, "name": title, "money": yuan(amount),
		"notify_url": c.cfg.PublicURL + "/api/payments/zpay/notify", "return_url": c.cfg.PublicURL + "/pay/result",
	}
	if c.cfg.CID != "" {
		v["cid"] = c.cfg.CID
	}
	v["sign"], v["sign_type"] = c.sign(v), "MD5"
	return c.cfg.Gateway + "/submit.php", v
}

const (
	maxCode  = 271 // what the encoder in web/qr.js can draw
	codeHost = "qr.alipay.com"
)

// Code asks for a payment that is paid by scanning a code, and returns its
// content. ip is where the payer is. Ask once for each number: the provider does
// not say what a second time does. After an error it may have made one, but nobody
// has seen it.
func (c *Client) Code(ctx context.Context, no, title string, amount int64, ip string) (string, error) {
	v := map[string]string{
		"pid": c.cfg.PID, "cid": c.cfg.CID, "type": "alipay", "out_trade_no": no, "name": title, "money": yuan(amount),
		"notify_url": c.cfg.PublicURL + "/api/payments/zpay/notify", "clientip": ip,
	}
	v["sign"], v["sign_type"] = c.sign(v), "MD5"
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for k, s := range v {
		if s != "" {
			_ = form.WriteField(k, s)
		}
	}
	form.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Gateway+"/mapi.php", &body)
	if err != nil {
		return "", ErrNoCode
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	var r struct {
		Code   text
		QRCode text `json:"qrcode"`
	}
	if err = c.send(req, &r); err != nil {
		return "", err
	}
	// Whatever is drawn here gets paid. It must lead to where it is known to lead.
	u, err := url.Parse(string(r.QRCode))
	if r.Code != "1" || err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || !strings.EqualFold(u.Hostname(), codeHost) || len(r.QRCode) > maxCode {
		return "", ErrNoCode
	}
	return string(r.QRCode), nil
}

type Payment struct {
	No, TradeNo string
	Amount      int64
	Paid        bool
}

var (
	ErrSignature = errors.New("支付通知签名无效")
	ErrMerchant  = errors.New("支付通知的商户或状态不符")
	// ErrUnclear means the provider gave no usable answer. Ask again later.
	ErrUnclear = errors.New("支付通道没有给出明确结果")
	ErrUnknown = errors.New("支付通道没有这笔订单")
	ErrRefused = errors.New("支付通道拒绝了请求")
	ErrNoCode  = errors.New("支付通道没有给出可用的二维码")
)

// Verify reads a notice. It proves who sent it, not that it is news.
func (c *Client) Verify(q url.Values) (Payment, error) {
	v := make(map[string]string, len(q))
	for k, list := range q {
		if len(list) != 1 {
			return Payment{}, ErrSignature
		}
		v[k] = list[0]
	}
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(v["sign"])), []byte(c.sign(v))) != 1 {
		return Payment{}, ErrSignature
	}
	if v["pid"] != c.cfg.PID || v["trade_status"] != "TRADE_SUCCESS" {
		return Payment{}, ErrMerchant
	}
	amount, err := ParseYuan(v["money"])
	if err != nil {
		return Payment{}, err
	}
	return Payment{No: v["out_trade_no"], TradeNo: v["trade_no"], Amount: amount, Paid: true}, nil
}

// text accepts a JSON string or number, which the provider mixes.
type text string

func (t *text) UnmarshalJSON(raw []byte) error {
	s := string(raw)
	if s == "null" {
		*t = ""
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		*t = text(v)
		return nil
	}
	*t = text(s)
	return nil
}

func (c *Client) call(ctx context.Context, method, act string, fields url.Values, dst any) error {
	fields.Set("pid", c.cfg.PID)
	fields.Set("key", c.cfg.Key)
	target, body := c.cfg.Gateway+"/api.php?act="+act, io.Reader(nil)
	if method == http.MethodGet {
		target += "&" + fields.Encode()
	} else {
		body = strings.NewReader(fields.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return ErrUnclear
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return c.send(req, dst)
}

func (c *Client) send(req *http.Request, dst any) error {
	// Errors of this client contain the address and with it the key.
	res, err := c.http.Do(req)
	if err != nil {
		return ErrUnclear
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil || res.StatusCode != http.StatusOK || json.Unmarshal(raw, dst) != nil {
		return ErrUnclear
	}
	return nil
}

// Query asks for the state of one payment.
func (c *Client) Query(ctx context.Context, no string) (Payment, error) {
	var r struct {
		Code, Status, Money, PID text
		OutTradeNo               text `json:"out_trade_no"`
		TradeNo                  text `json:"trade_no"`
	}
	if err := c.call(ctx, http.MethodGet, "order", url.Values{"out_trade_no": {no}}, &r); err != nil {
		return Payment{}, err
	}
	if r.Code != "1" {
		// Its own answers are small or negative. An error of the gateway in the
		// same place says nothing about the payment.
		if n, err := strconv.Atoi(string(r.Code)); err != nil || n >= 400 {
			return Payment{}, ErrUnclear
		}
		return Payment{}, ErrUnknown
	}
	if string(r.OutTradeNo) != no || r.PID != "" && string(r.PID) != c.cfg.PID {
		return Payment{}, ErrUnclear
	}
	amount, err := ParseYuan(string(r.Money))
	if err != nil || r.Status != "0" && r.Status != "1" {
		return Payment{}, ErrUnclear
	}
	return Payment{No: no, TradeNo: string(r.TradeNo), Amount: amount, Paid: r.Status == "1"}, nil
}

// Refund returns a whole payment. ErrUnclear means the money may have moved.
func (c *Client) Refund(ctx context.Context, no string, amount int64) error {
	var r struct{ Code text }
	if err := c.call(ctx, http.MethodPost, "refund", url.Values{"out_trade_no": {no}, "money": {yuan(amount)}}, &r); err != nil {
		return err
	}
	switch r.Code {
	case "1":
		return nil
	case "":
		return ErrUnclear
	}
	return ErrRefused
}

func yuan(fen int64) string { return fmt.Sprintf("%d.%02d", fen/100, fen%100) }

// ParseYuan reads a plain decimal amount without floating point.
func ParseYuan(s string) (int64, error) {
	bad := errors.New("支付金额格式无效")
	whole, frac, dotted := strings.Cut(s, ".")
	if whole == "" || len(whole) > 9 || dotted && frac == "" || strings.Trim(whole+frac, "0123456789") != "" {
		return 0, bad
	}
	if len(frac) > 2 {
		if strings.Trim(frac[2:], "0") != "" {
			return 0, bad
		}
		frac = frac[:2]
	}
	n, err := strconv.ParseInt(whole+(frac + "00")[:2], 10, 64)
	if err != nil {
		return 0, bad
	}
	return n, nil
}
