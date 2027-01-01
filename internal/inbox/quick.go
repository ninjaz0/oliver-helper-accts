package inbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Some sellers give the link of a web page instead:
//
//	https://…/quick/#/open/qm_…/one@example.test
//
// The page exchanges the key after the # for a cookie and shows the mailbox:
//
//	POST /quick/api/token-auth {"token":"qm_…"}
//	GET  /quick/api/config → {"authenticated":true,"access_mode":"private_link","mailbox":{"mailbox_id":…,"full_address":"…"}}
//	GET  /quick/api/mailboxes/{id}/emails?address=… → {"data":[{"id":…,"subject":"…","sender":"…","received_at":"…"}]}
//	GET  /quick/api/mailboxes/{id}/emails/{id}?address=… → {"email":{…,"body_text":"…","body_html":"…"}}
//
// The key is only ever in the body of the first request, and these requests
// follow no redirect, so it does not get to another host.

const (
	// The page itself asks every 10 seconds, a computer that waits for a code
	// more often than this.
	quickPause = 5 * time.Second
	// If the website asks for a pause, but does not say how long.
	quickBusy    = 30 * time.Second
	quickBusyMax = 600 // seconds
	// How long the cookie of a mailbox is kept that nobody asks for.
	quickIdle = 10 * time.Minute
	// How many mails from OpenAI are looked at. The newest may not be the code.
	quickMails = 5
	// A list has the text of every mail in it.
	quickListMax = 8 << 20
	quickMailMax = 1 << 20
)

var (
	quickOpen = regexp.MustCompile(`^/open/(qm_[A-Za-z0-9_-]{32,128})/([^/]+)$`)

	errOtherMailbox = errors.New("取信链接对应的是另一个邮箱")
	errQuickFormat  = errors.New("取信网站的格式和预期不同")
	errQuickClosed  = errors.New("取信链接打不开这个邮箱，可能已经失效")
)

type quickLink struct {
	link, api, key, email string
	latest                func(*quickBox, context.Context, *http.Client, quickLink) (Mail, error)
}

// parsePage knows the links that are for a person's browser.
func parsePage(raw string) (quickLink, bool) {
	if q, ok := parseQuick(raw); ok {
		return q, true
	}
	return parseMessages(raw)
}

func parseQuick(raw string) (quickLink, bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "/quick/" || u.RawQuery != "" {
		return quickLink{}, false
	}
	found := quickOpen.FindStringSubmatch(u.EscapedFragment())
	if found == nil {
		return quickLink{}, false
	}
	email, err := url.PathUnescape(found[2])
	if err != nil || !strings.Contains(email, "@") {
		return quickLink{}, false
	}
	return quickLink{link: u.String(), api: "https://" + u.Host + "/quick/api", key: found[1], email: email, latest: (*quickBox).latest}, true
}

// CheckOwner refuses a link that says itself that it is for another mailbox.
func CheckOwner(link, address string) error {
	if q, ok := parsePage(link); ok && !sameAddress(q.email, address) {
		return errOtherMailbox
	}
	return nil
}

func sameAddress(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// quickBox is a mailbox that was opened, for as long as somebody waits for its
// mail. Opening it anew for each question could look like an attack.
type quickBox struct {
	turn chan struct{} // held while asking
	used time.Time     // guarded by quickMu

	jar         http.CookieJar // nil until the key was accepted
	id, address string
	codes       map[string]string // of the mails that were opened
	next        time.Time         // until then the last answer has to do
	mail        Mail
	err         error
}

var (
	quickMu    sync.Mutex
	quickBoxes = map[[sha256.Size]byte]*quickBox{}
)

func quickBoxOf(link string) *quickBox {
	quickMu.Lock()
	defer quickMu.Unlock()
	now := time.Now()
	for k, b := range quickBoxes {
		if now.Sub(b.used) > quickIdle {
			delete(quickBoxes, k)
		}
	}
	k := sha256.Sum256([]byte(link))
	b := quickBoxes[k]
	if b == nil {
		b = &quickBox{turn: make(chan struct{}, 1)}
		quickBoxes[k] = b
	}
	b.used = now
	return b
}

// read returns the latest mail from OpenAI that has a code, or else the latest
// one from OpenAI.
func (q quickLink) read(ctx context.Context, hc *http.Client, address string) (Mail, error) {
	if !sameAddress(q.email, address) {
		return Mail{}, errOtherMailbox
	}
	b := quickBoxOf(q.link)
	select {
	case b.turn <- struct{}{}:
		defer func() { <-b.turn }()
	case <-ctx.Done():
		return Mail{}, errors.New("连不上取信接口")
	}
	if time.Now().Before(b.next) {
		return b.mail, b.err
	}
	had := b.jar != nil
	m, err := q.latest(b, ctx, hc, q)
	var status quickStatus
	if had && errors.As(err, &status) && status.refused() {
		m, err = q.latest(b, ctx, hc, q) // the cookie was too old
	}
	if err != nil && ctx.Err() != nil {
		return Mail{}, err // says nothing about the website
	}
	pause := quickPause
	if errors.As(err, &status) {
		if status.refused() {
			err = errQuickClosed
		}
		pause = max(pause, status.pause)
	}
	b.next, b.mail, b.err = time.Now().Add(pause), m, err
	return m, err
}

func (b *quickBox) latest(ctx context.Context, hc *http.Client, q quickLink) (m Mail, err error) {
	defer func() {
		var status quickStatus
		if errors.As(err, &status) && status.refused() {
			b.jar = nil
		}
	}()
	if b.jar == nil {
		if err = b.open(ctx, hc, q); err != nil {
			return Mail{}, err
		}
	}
	path, query := "/mailboxes/"+url.PathEscape(b.id)+"/emails", "?address="+url.QueryEscape(b.address)
	var list struct{ Data []quickMail }
	if err = q.call(ctx, hc, b.jar, path+query, nil, &list, quickListMax); err != nil {
		return Mail{}, err
	}
	mails, undated := openAIMails(list.Data)
	opened := map[string]string{}
	defer func() { b.codes = opened }()
	for _, m := range mails {
		code, id := m.code(), string(m.ID)
		if code == "" && id != "" {
			known := false
			if code, known = b.codes[id]; !known {
				var full struct{ Email *quickMail }
				if err = q.call(ctx, hc, b.jar, path+"/"+url.PathEscape(id)+query, nil, &full, quickMailMax); err != nil {
					return Mail{}, err
				}
				if full.Email == nil {
					return Mail{}, errQuickFormat
				}
				full.Email.relayed = m.relayed
				code = full.Email.code()
			}
			opened[id] = code
		}
		if code != "" {
			return Mail{Address: b.address, Subject: string(m.Subject), SentAt: m.sentAt(), Digits: code}, nil
		}
	}
	return withoutCode(b.address, mails, undated)
}

// openAIMails keeps the latest mails from OpenAI, the newest first. undated
// says that there are more, without a time.
func openAIMails(list []quickMail) (mails []quickMail, undated bool) {
	for _, m := range list {
		var direct bool
		if direct, m.relayed = fromOpenAI(string(m.Sender)); !direct && !m.relayed {
			continue
		}
		// Without its time, an old code could pass for the one just asked for.
		if m.at = quickTime(string(m.ReceivedAt), time.Now()); m.at.IsZero() {
			undated = true
			continue
		}
		mails = append(mails, m)
	}
	slices.SortStableFunc(mails, func(a, b quickMail) int { return b.at.Compare(a.at) })
	return mails[:min(len(mails), quickMails)], undated
}

// withoutCode is the answer if none of the mails has one.
func withoutCode(address string, mails []quickMail, undated bool) (Mail, error) {
	if undated {
		return Mail{}, errQuickFormat
	}
	if len(mails) > 0 {
		// Without its subject, in which Mail.Code would look for one again.
		return Mail{Address: address, SentAt: mails[0].sentAt()}, nil
	}
	return Mail{Address: address}, nil
}

func (b *quickBox) open(ctx context.Context, hc *http.Client, q quickLink) error {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	if err = q.call(ctx, hc, jar, "/token-auth", map[string]string{"token": q.key}, &struct{}{}, quickMailMax); err != nil {
		return err
	}
	var is struct {
		Authenticated bool
		Mailbox       *struct {
			ID      loose `json:"mailbox_id"`
			Address loose `json:"full_address"`
		}
	}
	if err = q.call(ctx, hc, jar, "/config", nil, &is, quickMailMax); err != nil {
		return err
	}
	switch {
	case !is.Authenticated:
		return errQuickClosed
	case is.Mailbox == nil || is.Mailbox.ID == "" || is.Mailbox.Address == "":
		return errQuickFormat
	case !sameAddress(string(is.Mailbox.Address), q.email):
		return errOtherMailbox
	}
	b.jar, b.id, b.address = jar, string(is.Mailbox.ID), string(is.Mailbox.Address)
	return nil
}

// quickStatus is an answer other than 200.
type quickStatus struct {
	code  int
	pause time.Duration
}

func (s quickStatus) Error() string { return fmt.Sprintf("取信接口返回 %d", s.code) }
func (s quickStatus) refused() bool {
	return s.code == http.StatusUnauthorized || s.code == http.StatusForbidden
}

// call never returns an error that quotes the address or what was sent.
func (q quickLink) call(ctx context.Context, hc *http.Client, jar http.CookieJar, path string, body, out any, limit int64) error {
	method, sent := http.MethodGet, io.Reader(nil)
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return errQuickFormat
		}
		method, sent = http.MethodPost, bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, q.api+path, sent)
	if err != nil {
		return errors.New("取信链接无效")
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c := *hc
	c.Jar = jar
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Do(req)
	if err != nil {
		return errors.New("连不上取信接口")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		status := quickStatus{code: res.StatusCode}
		if secs, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && secs > 0 {
			status.pause = time.Duration(min(secs, quickBusyMax)) * time.Second
		} else if res.StatusCode == http.StatusTooManyRequests {
			status.pause = quickBusy
		}
		return status
	}
	if json.NewDecoder(io.LimitReader(res.Body, limit)).Decode(out) != nil {
		return errQuickFormat
	}
	return nil
}

// loose takes a number for a string too.
type loose string

func (l *loose) UnmarshalJSON(raw []byte) error {
	*l = ""
	if raw[0] == '"' {
		var s string
		err := json.Unmarshal(raw, &s)
		*l = loose(s)
		return err
	}
	if raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9' {
		*l = loose(raw)
	}
	return nil
}

type quickMail struct {
	ID         loose
	Subject    loose
	Sender     loose
	ReceivedAt loose `json:"received_at"`
	Text       loose `json:"body_text"`
	HTML       loose `json:"body_html"`
	at         time.Time
	relayed    bool
}

func (m quickMail) sentAt() string { return m.at.UTC().Format(time.RFC3339Nano) }

var (
	// What is not closed goes on to the end. Otherwise a mail with many of them
	// would be read to its end for each one, which takes hours.
	notText = regexp.MustCompile(`(?is)<style\b.*?(?:</style>|$)|<script\b.*?(?:</script>|$)|<head\b.*?(?:</head>|<body\b|$)|<!--.*?(?:-->|$)|<[^>]*>`)
	webLink = regexp.MustCompile(`(?i)https?://\S+`)

	saysOpenAI = regexp.MustCompile(`(?i)openai|chatgpt`)
	// noreply@tm.openai.com becomes noreply_at_tm_openai_com_ and one or two
	// random parts, it is not known which. With more it is another domain that
	// only looks like it.
	relayName = regexp.MustCompile(`^.+_at_([a-z0-9-]+_)*openai_com(_[a-z0-9]+){1,2}$`)
)

func (m quickMail) code() string {
	texts := []string{string(m.Subject), string(m.Text), string(m.HTML)}
	for i, text := range texts {
		texts[i] = text[:min(len(text), quickMailMax)] // in a list it can be longer
	}
	texts[2] = html.UnescapeString(notText.ReplaceAllString(texts[2], " "))
	if m.relayed && !slices.ContainsFunc(texts, saysOpenAI.MatchString) {
		return ""
	}
	for _, text := range texts {
		if c := (Mail{Snippet: webLink.ReplaceAllString(text, " ")}).Code(); c != "" {
			return c
		}
	}
	return ""
}

// fromOpenAI wants the address itself to be OpenAI's, not the name before it.
// The codes come from subdomains. An address that hides another one at Apple
// also hides who wrote to it. As anybody could have an address there that looks
// the same, such a mail has to name OpenAI as well.
func fromOpenAI(sender string) (direct, relayed bool) {
	address := strings.TrimSpace(sender)
	if a, err := mail.ParseAddress(address); err == nil {
		address = a.Address
	} else if at := strings.LastIndexByte(address, '<'); at >= 0 {
		address = strings.TrimSuffix(address[at+1:], ">")
	}
	at := strings.LastIndexByte(address, '@')
	if at < 1 {
		return false, false
	}
	name, domain := strings.ToLower(address[:at]), strings.ToLower(address[at+1:])
	return domain == "openai.com" || strings.HasSuffix(domain, ".openai.com"),
		(domain == "icloud.com" || domain == "privaterelay.appleid.com") && relayName.MatchString(name)
}

// quickTime reads the ways in which the website may write a time, and is zero
// for others. Without a zone it should be UTC. A time ahead of the clock is in
// another one, and then an old mail could look new.
func quickTime(s string, now time.Time) time.Time {
	if t := anyTime(s); !t.After(now.Add(2 * time.Minute)) {
		return t
	}
	return time.Time{}
}

func anyTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		switch {
		case n >= 1e9 && n < 1e10:
			return time.UnixMilli(int64(n * 1000))
		case n >= 1e12 && n < 1e13:
			return time.UnixMilli(int64(n))
		}
		return time.Time{}
	}
	s = strings.Replace(s, " ", "T", 1)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999Z0700", "2006-01-02T15:04:05.999999999Z07", "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}
