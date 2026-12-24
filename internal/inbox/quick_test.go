package inbox

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var testKey = "qm_" + strings.Repeat("0a", 32)

// quickSite is a website of this kind with one mailbox.
type quickSite struct {
	*httptest.Server
	t       *testing.T
	address string
	mails   []map[string]any
	bodies  map[string]map[string]any
	session string // the cookie that counts now
	status  int    // of the list, if not 0
	wait    string // Retry-After
	calls   []string
}

func newQuickSite(t *testing.T) *quickSite {
	s := &quickSite{t: t, address: "One@example.test", session: "first"}
	s.Server = httptest.NewTLSServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *quickSite) link() string {
	return s.URL + "/quick/#/open/" + testKey + "/one@example.test"
}

func (s *quickSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, ok := strings.CutPrefix(r.URL.Path, "/quick/api")
	if !ok || strings.Contains(r.URL.String()+r.Header.Get("Referer")+r.Header.Get("Cookie"), testKey) {
		s.t.Error("asked for", r.URL)
	}
	s.calls = append(s.calls, path)
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	if path == "/token-auth" {
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || string(body) != `{"token":"`+testKey+`"}` {
			w.WriteHeader(403)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: s.session, Path: "/quick", HttpOnly: true, Secure: true})
		reply(map[string]any{"private_link_expires_at": "2030-01-01T00:00:00Z"})
		return
	}
	if c, err := r.Cookie("session"); err != nil || c.Value != s.session {
		w.WriteHeader(401)
		return
	}
	switch id, one := strings.CutPrefix(path, "/mailboxes/42/emails/"); {
	case path == "/config":
		reply(map[string]any{"authenticated": true, "access_mode": "private_link", "mailbox": map[string]any{"mailbox_id": 42, "full_address": s.address}})
	case r.URL.Query().Get("address") != s.address:
		s.t.Error("asked for the wrong address")
	case one:
		reply(map[string]any{"email": s.bodies[id]})
	case s.status != 0:
		w.Header().Set("Retry-After", s.wait)
		w.WriteHeader(s.status)
	default:
		reply(map[string]any{"data": s.mails})
	}
}

// later lets the pause between two questions pass.
func later(link string) { quickBoxOf(link).next = time.Time{} }

func (s *quickSite) read() (Mail, error) {
	s.t.Helper()
	later(s.link())
	m, err := Read(s.t.Context(), s.Client(), s.link(), "one@example.test")
	if err != nil && (strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), s.URL)) {
		s.t.Error("quotes the link:", err)
	}
	return m, err
}

const openAI = "OpenAI <noreply@tm.openai.com>"

func ago(d time.Duration) string {
	return time.Now().UTC().Add(-d).Format("2006-01-02T15:04:05.000000Z")
}

func TestQuickSite(t *testing.T) {
	s := newQuickSite(t)
	if m, err := s.read(); err != nil || m.Code() != "" {
		t.Fatal("empty mailbox", m, err)
	}
	s.mails = []map[string]any{
		{"id": 1, "subject": "Your ChatGPT code is 111111", "sender": openAI, "received_at": ago(time.Hour)},
		{"id": 2, "subject": "Your code is 222222", "sender": `"noreply@tm.openai.com" <x@openai.com.example.test>`, "received_at": ago(0)},
	}
	start := time.Now()
	before, err := s.read()
	if err != nil || before.Code() != "111111" || before.Since(Mail{}, start) {
		t.Fatal("only an old code", before, err)
	}
	// The one asked for comes without a code in the list, and is not the last.
	s.mails = append(s.mails,
		map[string]any{"id": "c3", "subject": "Your temporary ChatGPT code", "sender": openAI, "received_at": ago(2 * time.Second)},
		map[string]any{"id": "c4", "subject": "New sign-in", "sender": openAI, "received_at": ago(time.Second)})
	s.bodies = map[string]map[string]any{
		"c3": {"subject": "Your temporary ChatGPT code", "body_html": `<head><title>654321</title></head><style>a{color:#123456}</style><p>Enter&nbsp;<b>482913</b></p><a href="https://example.test/777777">x</a>`},
		"c4": {"body_text": "See https://example.test/?id=888888 for more"},
	}
	m, err := s.read()
	if err != nil || m.Code() != "482913" || !m.Since(before, start) || m.Snippet != "" {
		t.Fatal(m, err)
	}
	s.calls = nil
	if _, err = s.read(); err != nil || len(s.calls) != 1 {
		t.Fatal("a mailbox and its mails are opened once", s.calls, err)
	}
}

// OpenAI writes about the new sign-in right after the code, and Apple hides who
// wrote. What was there before the sign-in began does not count.
func TestTheCodeIsNotTheLatestMail(t *testing.T) {
	const relayed = "noreply_at_tm_openai_com_ab12cd34_9f8e7d6c@icloud.com"
	s := newQuickSite(t)
	add := func(id int, code string, d time.Duration) {
		s.mails = append(s.mails, map[string]any{"id": id, "subject": "ChatGPT", "sender": relayed, "received_at": ago(d), "body_text": "OpenAI " + code})
	}
	s.bodies = map[string]map[string]any{"2": {"body_text": "New sign-in"}, "4": {"body_text": "New sign-in"}, "5": {"body_text": "New sign-in"}}
	start := time.Now()
	add(1, "111111", time.Hour)
	add(2, "", 59*time.Minute)
	before, err := s.read()
	if err != nil || before.Code() != "111111" || before.Since(Mail{}, start) {
		t.Fatal(before, err)
	}
	add(4, "", 2*time.Second)
	if m, err := s.read(); err != nil || m.Since(before, start) || m.Since(Mail{}, start) {
		t.Fatal("took an old code after a new mail without one", m, err)
	}
	add(3, "333333", 4*time.Second)
	add(5, "", 0)
	if m, err := s.read(); err != nil || m.Code() != "333333" || !m.Since(before, start) {
		t.Fatal(m, err)
	}
}

func TestQuickSiteAsksForAPause(t *testing.T) {
	s := newQuickSite(t)
	s.mails = []map[string]any{{"id": 1, "subject": "Your ChatGPT code is 482913", "sender": openAI, "received_at": ago(0)}}
	if _, err := s.read(); err != nil {
		t.Fatal(err)
	}
	s.calls = nil
	if m, err := Read(t.Context(), s.Client(), s.link(), "one@example.test"); err != nil || m.Code() != "482913" || len(s.calls) != 0 {
		t.Fatal("asked again at once", m, err, s.calls)
	}
	for wait, want := range map[string]time.Duration{"": quickBusy, "90": 90 * time.Second, "86400": quickBusyMax * time.Second} {
		s.status, s.wait = 429, wait
		if _, err := s.read(); err == nil {
			t.Fatal("no error")
		}
		if left := time.Until(quickBoxOf(s.link()).next); left > want || left < want-10*time.Second {
			t.Errorf("Retry-After %q: %v", wait, left)
		}
	}
	// An old cookie is replaced once, and a dead link is not tried over and over.
	s.status, s.session, s.calls = 0, "second", nil
	if m, err := s.read(); err != nil || m.Code() != "482913" || len(s.calls) != 4 {
		t.Fatal(m, err, s.calls)
	}
	s.status, s.calls = 403, nil
	if _, err := s.read(); err != errQuickClosed || len(s.calls) != 4 {
		t.Fatal(err, s.calls)
	}
}

func TestQuickSiteOfAnotherMailbox(t *testing.T) {
	s := newQuickSite(t)
	if _, err := Read(t.Context(), s.Client(), s.link(), "two@example.test"); err != errOtherMailbox || len(s.calls) != 0 {
		t.Fatal(err, s.calls)
	}
	s.address = "two@example.test"
	if _, err := s.read(); err != errOtherMailbox {
		t.Fatal(err)
	}
}

func TestQuickKeyStaysWithItsHost(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Error("reached another host", r.URL) }))
	defer other.Close()
	for _, status := range []int{302, 307, 308} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.Path, status)
		}))
		hc := srv.Client()
		hc.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true
		if _, err := Read(t.Context(), hc, srv.URL+"/quick/#/open/"+testKey+"/one@example.test", "one@example.test"); err == nil {
			t.Error("followed", status)
		}
		srv.Close()
	}
	if _, err := Read(t.Context(), Client(), other.URL+"/quick/#/open/"+testKey+"/one@example.test", "one@example.test"); err == nil {
		t.Error("read a private address")
	}
}

func TestQuickMailWithoutAKnownTimeIsNotUsed(t *testing.T) {
	s := newQuickSite(t)
	for _, at := range []any{nil, "", "yesterday", 12, time.Now().Add(8 * time.Hour).Format("2006-01-02 15:04:05")} {
		s.mails = []map[string]any{{"id": 1, "subject": "Your ChatGPT code is 482913", "sender": openAI, "received_at": at}}
		if m, err := s.read(); err == nil {
			t.Errorf("%v: %+v", at, m)
		}
	}
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	for _, at := range []string{"2026-12-24T09:59:00Z", "2026-12-24T09:59:00.000000Z", "2026-12-24T17:59:00+08:00", "2026-12-24 17:59:00+0800", "2026-12-24 09:59:00+00",
		"2026-12-24 09:59:00", "2026-12-24T09:59:00.000", "1798106340", "1798106340.0", "1798106340000"} {
		if got := quickTime(at, now); !got.Equal(now.Add(-time.Minute)) {
			t.Errorf("%s: %v", at, got)
		}
	}
}

func TestWhoIsOpenAI(t *testing.T) {
	for sender, want := range map[string][2]bool{
		openAI:                         {true, false},
		"otp@tm1.openai.com":           {true, false},
		"NoReply@OpenAI.com":           {true, false},
		`"a@openai.com" <x@evil.test>`: {},
		"x@notopenai.com":              {},
		"x@openai.com.evil.test":       {},
		"openai.com":                   {},
		"":                             {},
		"OpenAI <noreply_at_tm_openai_com_ab12cd34_9f8e7d6c@icloud.com>":   {false, true},
		"noreply_at_openai_com_ab12cd34@privaterelay.appleid.com":          {false, true},
		"noreply_at_tm_openai_com_ab12cd34@mail.icloud.com":                {},
		"noreply_at_tm_openai_com_ab12cd34@evil.test":                      {},
		"noreply_at_tm_openai_com@icloud.com":                              {},
		"noreply_at_notopenai_com_ab12cd34@icloud.com":                     {},
		"noreply_at_openai_com_evil_test_ab12cd34@icloud.com":              {},
		"a_at_openai_com_b_at_evil_test_ab12cd34@privaterelay.appleid.com": {},
		"openai@icloud.com": {},
	} {
		if direct, relayed := fromOpenAI(sender); direct != want[0] || relayed != want[1] {
			t.Errorf("%s: %v %v", sender, direct, relayed)
		}
	}
	relayed := quickMail{Subject: "Your code is 482913", relayed: true}
	if relayed.code() != "" {
		t.Error("a relayed mail has to name OpenAI")
	}
	if relayed.Text = "OpenAI"; relayed.code() != "482913" {
		t.Error("did not find the code of a relayed mail")
	}
}

func TestQuickLinks(t *testing.T) {
	const site = "https://mail.example.test"
	for link, ok := range map[string]bool{
		site + "/quick/#/open/" + testKey + "/one@example.test":            true,
		" " + site + "/quick/#/open/" + testKey + "/one%40example.test\n":  true,
		"http://mail.example.test/quick/#/open/" + testKey + "/a@b.test":   false,
		"https://u:p@mail.example.test/quick/#/open/" + testKey + "/a@b.c": false,
		site + "/other/#/open/" + testKey + "/one@example.test":            false,
		site + "/quick/?a=b#/open/" + testKey + "/one@example.test":        false,
		site + "/quick/#/open/" + testKey:                                  false,
		site + "/quick/#/open/" + testKey + "/one":                         false,
		site + "/quick/#/open/qm_short/one@example.test":                   false,
		site + "/quick/#/inbox":                                            false,
		site + "/r#x":                                                      false,
	} {
		if _, err := CheckURL(link); (err == nil) != ok {
			t.Errorf("%s: %v", link, err)
		}
	}
}
