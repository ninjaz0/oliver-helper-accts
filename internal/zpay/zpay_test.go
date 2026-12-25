package zpay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func client(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	c, err := New(Config{PID: "1001", Key: "secret-key", PublicURL: "https://accts.test/"})
	if err != nil {
		t.Fatal(err)
	}
	if h != nil {
		ts := httptest.NewServer(h)
		t.Cleanup(ts.Close)
		c.cfg.Gateway = ts.URL
	}
	return c
}

func TestSignature(t *testing.T) {
	c := client(t, nil)
	// md5("a=1&b=2" + "secret-key"), computed independently.
	if got := c.sign(map[string]string{"b": "2", "a": "1", "c": "", "sign": "x", "sign_type": "MD5"}); got != "e4bb56f677cb105149dc2aff98ab968b" {
		t.Fatal(got)
	}
	action, form := c.Form("86", "账户充值", 1005)
	if action != DefaultGateway+"/submit.php" || form["money"] != "10.05" || form["notify_url"] != "https://accts.test/api/payments/zpay/notify" || form["sign"] != c.sign(form) {
		t.Fatal(action, form)
	}
}

func notice(c *Client, change map[string]string) url.Values {
	v := map[string]string{"pid": "1001", "name": "账户充值", "money": "10.00", "out_trade_no": "86", "trade_no": "Z1", "trade_status": "TRADE_SUCCESS", "type": "alipay"}
	for k, s := range change {
		v[k] = s
	}
	v["sign"], v["sign_type"] = c.sign(v), "MD5"
	q := url.Values{}
	for k, s := range v {
		q.Set(k, s)
	}
	return q
}

func TestVerify(t *testing.T) {
	c := client(t, nil)
	p, err := c.Verify(notice(c, nil))
	if err != nil || p != (Payment{No: "86", TradeNo: "Z1", Amount: 1000, Paid: true}) {
		t.Fatal(p, err)
	}
	for name, change := range map[string]func(url.Values){
		"amount changed": func(q url.Values) { q.Set("money", "1.00") },
		"no signature":   func(q url.Values) { q.Del("sign") },
		"field added":    func(q url.Values) { q.Set("x", "1") },
		"field repeated": func(q url.Values) { q.Add("money", "1.00") },
	} {
		q := notice(c, nil)
		change(q)
		if _, err := c.Verify(q); !errors.Is(err, ErrSignature) {
			t.Error(name, err)
		}
	}
	for _, change := range []map[string]string{{"pid": "1002"}, {"trade_status": "WAIT"}} {
		if _, err := c.Verify(notice(c, change)); !errors.Is(err, ErrMerchant) {
			t.Error(change, err)
		}
	}
}

func TestParseYuan(t *testing.T) {
	for s, want := range map[string]int64{"10": 1000, "10.5": 1050, "10.05": 1005, "0.01": 1, "10.0500": 1005} {
		if got, err := ParseYuan(s); err != nil || got != want {
			t.Error(s, got, err)
		}
	}
	for _, s := range []string{"", ".5", "5.", "-1", "1e3", "1.005", "1,000", " 1", "10000000000"} {
		if _, err := ParseYuan(s); err == nil {
			t.Error("accepted", s)
		}
	}
}

func TestQueryAndRefund(t *testing.T) {
	answer, status := "", 200
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("pid") != "1001" || r.FormValue("key") != "secret-key" || r.FormValue("out_trade_no") != "86" {
			t.Error("missing fields", r.Method)
		}
		if act := r.URL.Query().Get("act"); (act == "refund") != (r.Method == "POST") || act == "refund" && strings.Contains(r.URL.RawQuery, "secret") {
			t.Error("wrong request", r.Method, act)
		}
		w.WriteHeader(status)
		io.WriteString(w, answer)
	})
	for _, tc := range []struct {
		answer string
		status int
		want   Payment
		err    error
	}{
		{`{"code":1,"status":1,"money":"10.00","out_trade_no":"86","trade_no":"Z1","pid":1001}`, 200, Payment{"86", "Z1", 1000, true}, nil},
		{`{"code":"1","status":"0","money":"10.00","out_trade_no":"86","trade_no":null}`, 200, Payment{"86", "", 1000, false}, nil},
		{`{"code":-1,"msg":"no"}`, 200, Payment{}, ErrUnknown},
		{`{"code":503,"msg":"busy"}`, 200, Payment{}, ErrUnclear},
		{`{"code":"error"}`, 200, Payment{}, ErrUnclear},
		{`{"code":1,"status":1,"money":"10.00","out_trade_no":"87"}`, 200, Payment{}, ErrUnclear},
		{`<html>`, 200, Payment{}, ErrUnclear},
		{`{}`, 200, Payment{}, ErrUnclear},
		{`{"code":1}`, 502, Payment{}, ErrUnclear},
	} {
		answer, status = tc.answer, tc.status
		if got, err := c.Query(context.Background(), "86"); got != tc.want || !errors.Is(err, tc.err) {
			t.Error(tc.answer, got, err)
		}
	}
	for a, want := range map[string]error{`{"code":1}`: nil, `{"code":0}`: ErrRefused, `x`: ErrUnclear} {
		answer, status = a, 200
		if err := c.Refund(context.Background(), "86", 1000); !errors.Is(err, want) {
			t.Error(a, err)
		}
	}
	// A failed call must not reveal the key that is part of its address.
	c.cfg.Gateway = "http://127.0.0.1:1"
	if _, err := c.Query(context.Background(), "86"); !errors.Is(err, ErrUnclear) || strings.Contains(err.Error(), "secret") {
		t.Error(err)
	}
}

func TestConfig(t *testing.T) {
	if c, err := New(Config{}); c != nil || err != nil {
		t.Fatal(c, err)
	}
	for _, cfg := range []Config{{PID: "1"}, {PID: "1", Key: "k"}, {PID: "1", Key: "k", PublicURL: "http://a.test"}, {PID: "1", Key: "k", PublicURL: "https://a.test/x"}} {
		if _, err := New(cfg); err == nil {
			t.Error("accepted", cfg.PublicURL)
		}
	}
}

func TestCode(t *testing.T) {
	answer := ""
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil || r.Method != "POST" || r.URL.Path != "/mapi.php" || r.URL.RawQuery != "" {
			t.Error(r.Method, r.URL, err)
		}
		v := map[string]string{}
		for k, s := range r.MultipartForm.Value {
			v[k] = s[0]
		}
		if v["sign"] != (&Client{cfg: Config{Key: "secret-key"}}).sign(v) || v["money"] != "10.05" || v["clientip"] != "2001:db8::7" || v["out_trade_no"] != "86" || v["key"] != "" || v["type"] != "alipay" {
			t.Error(v)
		}
		io.WriteString(w, answer)
	})
	get := func() (string, error) { return c.Code(context.Background(), "86", "账户充值", 1005, "2001:db8::7") }
	long := "https://qr.alipay.com/" + strings.Repeat("x", maxCode-len("https://qr.alipay.com/"))
	for a, want := range map[string]string{
		`{"code":1,"qrcode":"https://qr.alipay.com/abc","img":"https://img.test/x"}`: "https://qr.alipay.com/abc",
		`{"code":"1","qrcode":"https://QR.alipay.com/abc"}`:                          "https://QR.alipay.com/abc",
		`{"code":1,"qrcode":"` + long + `"}`:                                         long,
		`{"code":1,"qrcode":"` + long + `x"}`:                                        "",
		`{"code":1,"payurl":"https://qr.alipay.com/abc"}`:                            "",
		`{"code":0,"qrcode":"https://qr.alipay.com/abc"}`:                            "",
		`{"code":"error","msg":"no"}`:                                                "",
		`{"code":1,"qrcode":"http://qr.alipay.com/abc"}`:                             "",
		`{"code":1,"qrcode":"https://qr.alipay.com.evil.test/abc"}`:                  "",
		`{"code":1,"qrcode":"https://qr.alipay.com@evil.test/abc"}`:                  "",
		`{"code":1,"qrcode":"https://qr.alipay.com:8443/abc"}`:                       "",
		`{"code":1,"qrcode":"alipays://pay"}`:                                        "",
		`<html>`:                                                                     "",
	} {
		answer = a
		got, err := get()
		if got != want || (err == nil) != (want != "") || err != nil && !errors.Is(err, ErrNoCode) && !errors.Is(err, ErrUnclear) {
			t.Error(a, got, err)
		}
	}
	// The answer comes when nobody waits for it any more.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Code(ctx, "86", "账户充值", 1005, "2001:db8::7"); !errors.Is(err, ErrUnclear) {
		t.Error(err)
	}
}
