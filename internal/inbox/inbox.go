// Package inbox reads the latest mail of an account's mailbox from the link
// that some account sellers provide:
//
//	GET https://… → {"data":{"address":"…","subject":"…","snippet":"…","sent_at":"…","code":"123456",…}}
//
// Whoever has the link sees every mail that arrives later, password resets
// included. So it stays on the server, and no error names it.
package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Mail is the latest message of the mailbox.
type Mail struct {
	Address string `json:"address"`
	Subject string `json:"subject"`
	Snippet string `json:"snippet"`
	SentAt  string `json:"sent_at"`
	Digits  string `json:"code"`
}

// Six digits that are not part of a longer number, amount, date or colour.
var sixDigits = regexp.MustCompile(`(?:^|[^\d.,/#A-Za-z-])(\d{6})(?:$|[^\d/A-Za-z-])`)

// Code prefers what the service recognised, then the subject, then the text.
// The text is cut short and usually ends before OpenAI names the code.
func (m Mail) Code() string {
	if c := strings.TrimSpace(m.Digits); len(c) == 6 && strings.Trim(c, "0123456789") == "" {
		return c
	}
	for _, text := range []string{m.Subject, m.Snippet} {
		if found := sixDigits.FindStringSubmatch(text); found != nil {
			return found[1]
		}
	}
	return ""
}

// Sent is zero without a time.
func (m Mail) Sent() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, m.SentAt)
	return t
}

// Since tells a code that a sign-in asked for from an older one. before is the
// latest mail when the sign-in began. The clocks of the mail service and this
// server may differ a little.
func (m Mail) Since(before Mail, start time.Time) bool {
	if m.Code() == "" || m.Code() == before.Code() && m.SentAt == before.SentAt {
		return false
	}
	at := m.Sent()
	return at.IsZero() || at.After(start.Add(-time.Minute))
}

// CheckURL accepts the link as the administrator enters it.
func CheckURL(raw string) (string, error) {
	if q, ok := parsePage(raw); ok {
		return q.link, nil
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(raw) > 2048 {
		return "", errors.New("地址应该以 https:// 开头，并且是完整的")
	}
	return u.String(), nil
}

var errPrivate = errors.New("private address")

// Client reaches public addresses only. The administrator enters the link, but
// it comes from a seller and must not lead into the server's own network.
func Client() *http.Client {
	d := net.Dialer{Timeout: 8 * time.Second, ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
		at, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if ip := at.Addr().Unmap(); !ip.IsGlobalUnicast() || ip.IsPrivate() || sharedSpace.Contains(ip) {
			return errPrivate
		}
		return nil
	}}
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 8 * time.Second, ForceAttemptHTTP2: true,
			MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 3 || r.URL.Scheme != "https" {
				return http.ErrUseLastResponse
			}
			r.Header.Del("Referer") // it is the link, key and all
			return nil
		},
	}
}

var sharedSpace = netip.MustParsePrefix("100.64.0.0/10")

// Read returns the latest mail. An empty mailbox is a Mail without a code.
func Read(ctx context.Context, hc *http.Client, link, address string) (Mail, error) {
	if q, ok := parsePage(link); ok {
		return q.read(ctx, hc, address)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return Mail{}, errors.New("取信链接无效")
	}
	req.Header.Set("Accept", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return Mail{}, errors.New("连不上取信接口") // the error would quote the link
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Mail{}, fmt.Errorf("取信接口返回 %d", res.StatusCode)
	}
	var out struct{ Data *Mail }
	if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&out) != nil || out.Data == nil {
		return Mail{}, errors.New("取信接口的格式和预期不同")
	}
	if out.Data.Address != "" && !strings.EqualFold(strings.TrimSpace(out.Data.Address), strings.TrimSpace(address)) {
		return Mail{}, errors.New("取信链接对应的是另一个邮箱")
	}
	return *out.Data, nil
}
