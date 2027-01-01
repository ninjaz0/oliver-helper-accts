package inbox

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Others give the link of a page that shows one address of iCloud:
//
//	https://…/messages/one%40example.test?token=…
//
// The page asks its website, which describes this at /docs:
//
//	GET /api/messages?alias_email=…&token=…&range=3d → {"ok":true,"data":{"aliasEmail":"…","shareStatus":"active",
//	  "notices":[{"level":"error","message":"…"}],
//	  "emails":[{"id":…,"fromAddress":"…","subject":"…","textContent":"…","htmlContent":"…","receivedAt":"…"}]}}
//
// How long such a link gets new mail may count from the first time that somebody
// opens it. So nothing here asks before a sign-in needs a code.

var messagesKey = regexp.MustCompile(`^[0-9A-Fa-f]{64}$`)

// It still answers with the mail from before, but there will be no new one.
var errMessagesOver error = linkOver("取信链接已过期，或不再接收新邮件")

// linkOver is an ErrClosed in other words.
type linkOver string

func (e linkOver) Error() string        { return string(e) }
func (e linkOver) Is(target error) bool { return target == ErrClosed }

func parseMessages(raw string) (quickLink, bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return quickLink{}, false
	}
	email, ok := strings.CutPrefix(u.Path, "/messages/")
	key := u.Query().Get("token")
	if !ok || strings.Contains(email, "/") || !strings.Contains(email, "@") || !messagesKey.MatchString(key) {
		return quickLink{}, false
	}
	return quickLink{link: u.String(), api: "https://" + u.Host + "/api", key: key, email: email, latest: latestMessage}, true
}

func latestMessage(_ *quickBox, ctx context.Context, hc *http.Client, q quickLink) (Mail, error) {
	var out struct {
		OK   bool
		Data *struct {
			AliasEmail, ShareStatus loose
			Notices                 []struct{ Level loose }
			Emails                  []struct{ ID, FromAddress, Subject, TextContent, HTMLContent, ReceivedAt loose }
		}
	}
	query := url.Values{"alias_email": {q.email}, "token": {q.key}, "range": {"3d"}}
	if err := q.call(ctx, hc, nil, "/messages?"+query.Encode(), nil, &out, quickListMax); err != nil {
		return Mail{}, err
	}
	d := out.Data
	switch {
	case !out.OK || d == nil || d.AliasEmail == "":
		return Mail{}, errQuickFormat
	case !sameAddress(string(d.AliasEmail), q.email):
		return Mail{}, errOtherMailbox
	case d.ShareStatus == "expired":
		return Mail{}, errMessagesOver
	}
	for _, n := range d.Notices {
		if n.Level == "error" {
			return Mail{}, errMessagesOver
		}
	}
	list := make([]quickMail, len(d.Emails))
	for i, m := range d.Emails {
		list[i] = quickMail{ID: m.ID, Subject: m.Subject, Sender: m.FromAddress, ReceivedAt: m.ReceivedAt, Text: m.TextContent, HTML: m.HTMLContent}
	}
	mails, undated := openAIMails(list)
	for _, m := range mails {
		if code := m.code(); code != "" {
			return Mail{Address: q.email, Subject: string(m.Subject), SentAt: m.sentAt(), Digits: code}, nil
		}
	}
	return withoutCode(q.email, mails, undated)
}
