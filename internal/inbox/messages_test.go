package inbox

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

var testToken = strings.Repeat("5e", 32)

// messagesSite is a website of this kind with one address.
type messagesSite struct {
	*httptest.Server
	t      *testing.T
	data   map[string]any
	status int
	to     string // redirects there
	calls  int
}

func newMessagesSite(t *testing.T) *messagesSite {
	s := &messagesSite{t: t, data: map[string]any{"aliasEmail": "one-two.25@icloud.com", "expiresAt": nil, "shareStatus": "active", "notices": []any{}, "emails": []any{}}}
	s.Server = httptest.NewTLSServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *messagesSite) link() string {
	return s.URL + "/messages/one-two.25%40icloud.com?token=" + testToken
}

func (s *messagesSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.calls++
	q := r.URL.Query()
	if r.Method != "GET" || r.URL.Path != "/api/messages" || q.Get("alias_email") != "one-two.25@icloud.com" || q.Get("token") != testToken || q.Get("range") != "3d" || r.Header.Get("Referer") != "" {
		s.t.Error("asked for", r.Method, r.URL)
	}
	if s.to != "" {
		http.Redirect(w, r, s.to, http.StatusFound)
		return
	}
	if s.status != 0 {
		w.WriteHeader(s.status)
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]any{"code": "UNAUTHORIZED"}})
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": s.data, "meta": map[string]any{"requestId": "req_1"}})
}

func (s *messagesSite) read() (Mail, error) {
	s.t.Helper()
	later(s.link())
	m, err := Read(s.t.Context(), s.Client(), s.link(), "One-Two.25@icloud.com")
	if err != nil && (strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "icloud") || strings.Contains(err.Error(), "127.0.0.1")) {
		s.t.Error("quotes the link:", err)
	}
	return m, err
}

// As the website describes it: Apple hides who wrote.
func hmeMail(id int, subject, text string, at time.Duration) map[string]any {
	return map[string]any{"id": id, "fromName": "ChatGPT", "fromAddress": "noreply_at_email_openai_com_z5fz3417ys2m67_63by9998@icloud.com", "subject": subject, "toAddress": "one-two.25@icloud.com",
		"textContent": text, "htmlContent": nil, "receivedAt": ago(at), "createdAt": ago(at), "deletedAt": nil, "hopDelayMs": nil, "verificationCode": nil}
}

func TestMessagesSite(t *testing.T) {
	s := newMessagesSite(t)
	if m, err := s.read(); err != nil || m.Code() != "" {
		t.Fatal("empty mailbox", m, err)
	}
	other := hmeMail(2, "Your OpenAI code is 222222", "", 0)
	other["fromAddress"] = "someone_at_example_test_1a_2b@icloud.com"
	theirs := hmeMail(5, "Your ChatGPT code is 333333", "", 0)
	theirs["toAddress"] = "two@icloud.com"
	s.data["emails"] = []any{theirs, other, hmeMail(1, "Your ChatGPT code is 111111", "", time.Hour)}
	start := time.Now()
	before, err := s.read()
	if err != nil || before.Code() != "111111" || before.Since(Mail{}, start) {
		t.Fatal("only an old code", before, err)
	}
	// What OpenAI writes after the code has none.
	s.data["emails"] = []any{hmeMail(4, "New sign-in to ChatGPT", "See https://example.test/?id=888888", time.Second),
		hmeMail(3, "Your temporary ChatGPT code", "Enter 482913 to continue", 2*time.Second), hmeMail(1, "Your ChatGPT code is 111111", "", time.Hour)}
	m, err := s.read()
	if err != nil || m.Code() != "482913" || !m.Since(before, start) {
		t.Fatal(m, err)
	}
	s.calls = 0
	for range 3 {
		if again, err := Read(t.Context(), s.Client(), s.link(), "one-two.25@icloud.com"); err != nil || again != m {
			t.Fatal(again, err)
		}
	}
	if s.calls != 0 {
		t.Error("asked again without a pause", s.calls)
	}
}

func TestMessagesSiteWithoutNewMail(t *testing.T) {
	for name, change := range map[string]map[string]any{
		"expired": {"shareStatus": "expired", "notices": []any{map[string]any{"level": "info", "message": "x"}}},
		"banned":  {"notices": []any{map[string]any{"level": "error", "message": "x"}}},
	} {
		s := newMessagesSite(t)
		s.data["emails"] = []any{hmeMail(1, "Your ChatGPT code is 111111", "", 0)}
		for k, v := range change {
			s.data[k] = v
		}
		if m, err := s.read(); !errors.Is(err, ErrClosed) || m.Code() != "" {
			t.Error(name, m, err)
		}
	}
	s := newMessagesSite(t)
	s.data["notices"] = []any{map[string]any{"level": "warning", "message": "x"}}
	s.data["emails"] = []any{hmeMail(1, "Your ChatGPT code is 111111", "", 0)}
	if m, err := s.read(); err != nil || m.Code() != "111111" {
		t.Error("a warning", m, err)
	}
}

func TestMessagesSiteSaysNo(t *testing.T) {
	s := newMessagesSite(t)
	s.status = 401
	if _, err := s.read(); !errors.Is(err, ErrClosed) {
		t.Error(err)
	}
	s.status = 502
	if _, err := s.read(); err == nil || errors.Is(err, ErrClosed) {
		t.Error("that may pass", err)
	}
	s.status, s.data["aliasEmail"] = 0, "two@icloud.com"
	if _, err := s.read(); !errors.Is(err, errOtherMailbox) {
		t.Error(err)
	}
	s.data = nil
	if _, err := s.read(); !errors.Is(err, errQuickFormat) {
		t.Error(err)
	}
	undated := hmeMail(1, "Your ChatGPT code is 111111", "", 0)
	undated["receivedAt"] = nil
	s.data = map[string]any{"aliasEmail": "one-two.25@icloud.com", "shareStatus": "active", "emails": []any{undated}}
	if m, err := s.read(); !errors.Is(err, errQuickFormat) {
		t.Error("without a time", m, err)
	}
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the key went to another host") }))
	defer elsewhere.Close()
	s.to = elsewhere.URL
	if _, err := s.read(); err == nil {
		t.Error("a redirect is no answer")
	}
}

func TestMessagesLinks(t *testing.T) {
	const site = "https://mail.example.test"
	for link, ok := range map[string]bool{
		site + "/messages/one%40example.test?token=" + testToken:                true,
		" " + site + "/messages/one@example.test?token=" + testToken + "\n":     true,
		site + "/messages/one%40example.test/?token=" + testToken:               true,
		"http://mail.example.test/messages/one@example.test?token=" + testToken: false,
		"https://u:p@mail.example.test/messages/a@b.test?token=" + testToken:    false,
		site + "/messages/one%40example.test?token=short":                       false,
		site + "/messages/one%40example.test":                                   false,
		site + "/messages/one?token=" + testToken:                               false,
		site + "/messages/a/one@example.test?token=" + testToken:                false,
		site + "/other/one@example.test?token=" + testToken:                     false,
	} {
		if _, is := parseMessages(link); is != ok {
			t.Errorf("%s: %v", link, is)
		}
	}
	link := site + "/messages/one%40example.test?token=" + testToken
	if clean, err := CheckURL(" " + link + "\n"); err != nil || clean != link {
		t.Error(clean, err)
	}
	if CheckOwner(link, "ONE@example.test") != nil || CheckOwner(link, "two@example.test") == nil {
		t.Error("the address in the link has to be the account's")
	}
}

// Any link may be redirected. Where to must not hear of the link.
func TestARedirectDoesNotTellTheLink(t *testing.T) {
	hc := Client()
	var to, from http.Request
	to.URL, _ = url.Parse("https://elsewhere.example.test/")
	to.Header = http.Header{"Referer": {"https://mail.example.test/?key=secret"}}
	if err := hc.CheckRedirect(&to, []*http.Request{&from}); err != nil || to.Header.Get("Referer") != "" {
		t.Error(to.Header, err)
	}
}
