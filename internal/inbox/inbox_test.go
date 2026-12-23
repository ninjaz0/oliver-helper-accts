package inbox

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCodeInAMail(t *testing.T) {
	for _, c := range []struct {
		m    Mail
		want string
	}{
		{Mail{Digits: "482913", Subject: "Your ChatGPT code is 111111"}, "482913"},
		{Mail{Subject: "Your ChatGPT code is 482913"}, "482913"},
		{Mail{Subject: "你的 ChatGPT 代码为 482913"}, "482913"},
		{Mail{Subject: "Your temporary code", Snippet: "Enter this temporary verification code to continue: 482913 If you did not"}, "482913"},
		{Mail{Subject: "验证码：482913。"}, "482913"},
		{Mail{Digits: "abc", Subject: "Invoice 2026-12-2231 total 1234567, card 4829131"}, ""},
		{Mail{Subject: "Your temporary ChatGPT login code", Snippet: "body { color: #353740; background: #202123 }"}, ""},
		{Mail{}, ""},
	} {
		if got := c.m.Code(); got != c.want {
			t.Errorf("%+v: %q, want %q", c.m, got, c.want)
		}
	}
}

func TestOnlyANewCodeCounts(t *testing.T) {
	start := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return start.Add(d).Format(time.RFC3339Nano) }
	old := Mail{Digits: "111111", SentAt: at(-time.Hour)}
	for name, c := range map[string]struct {
		m    Mail
		want bool
	}{
		"nothing yet":      {Mail{}, false},
		"the old one":      {old, false},
		"another old one":  {Mail{Digits: "222222", SentAt: at(-5 * time.Minute)}, false},
		"new":              {Mail{Digits: "333333", SentAt: at(8 * time.Second)}, true},
		"clock behind":     {Mail{Digits: "333333", SentAt: at(-20 * time.Second)}, true},
		"same digits, new": {Mail{Digits: "111111", SentAt: at(9 * time.Second)}, true},
		"without a time":   {Mail{Digits: "444444"}, true},
	} {
		if got := c.m.Since(old, start); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestReadNeverQuotesTheLink(t *testing.T) {
	body, status := `{"data":{"address":"A@example.test","subject":"","snippet":"","sent_at":null,"code":null,"links":[],"alias_state":"active"}}`, 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status); w.Write([]byte(body)) }))
	defer srv.Close()
	link := srv.URL + "/private-key"
	m, err := Read(t.Context(), srv.Client(), link, "a@example.test")
	if err != nil || m.Address != "A@example.test" || m.Code() != "" {
		t.Fatal(m, err)
	}
	if _, err = Read(t.Context(), srv.Client(), link, "other@example.test"); err == nil || !strings.Contains(err.Error(), "另一个邮箱") {
		t.Fatal("took a mail from another mailbox", err)
	}
	for _, c := range []struct {
		body   string
		status int
	}{{"<html>", 200}, {`{"error":"gone"}`, 200}, {"{}", 404}} {
		body, status = c.body, c.status
		if _, err = Read(t.Context(), srv.Client(), link, "a@example.test"); err == nil || strings.Contains(err.Error(), "private-key") {
			t.Errorf("%+v: %v", c, err)
		}
	}
	srv.Close()
	if _, err = Read(t.Context(), srv.Client(), link, "a@example.test"); err == nil || strings.Contains(err.Error(), "private-key") {
		t.Error(err)
	}
}

func TestLinksStayPublic(t *testing.T) {
	for link, ok := range map[string]bool{"https://a.example.test/x?k=1": true, " https://a.example.test/x ": true, "http://a.example.test/x": false,
		"a.example.test": false, "https://u:p@a.example.test/": false, "https:///x": false, "file:///etc/passwd": false} {
		if _, err := CheckURL(link); (err == nil) != ok {
			t.Errorf("%s: %v", link, err)
		}
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("reached a private address") }))
	defer srv.Close()
	for _, link := range []string{srv.URL, "https://169.254.169.254/latest", "https://10.0.0.1/", "https://[::1]:1/", "https://100.64.0.1/"} {
		if _, err := Read(t.Context(), Client(), link, "a@example.test"); err == nil {
			t.Error("read", link)
		}
	}
}
