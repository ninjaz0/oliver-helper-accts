package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type mailFixture struct {
	*loginFixture
	id   string
	flow any
	base time.Time
}

func newMailFixture(t *testing.T, inbox bool) *mailFixture {
	f := &mailFixture{loginFixture: newLoginFixture(t), base: time.Now()}
	if err := f.store.SetClientLogin(store.ClientLoginOn, "platform"); err != nil {
		t.Fatal(err)
	}
	if !inbox {
		f.inbox = ""
	}
	f.id = f.sell("plus")
	f.only()
	f.start()
	return f
}

func (f *mailFixture) start() {
	f.t.Helper()
	r := f.agentCall("exclusive/login/start", map[string]any{"id": f.id}, 200)
	if f.flow = r["flow"]; r["mail"] != true {
		f.t.Fatal("this client would give up at once", r)
	}
}

func (f *mailFixture) at(d time.Duration) {
	f.store.SetClock(func() time.Time { return f.base.Add(d) })
}

// ask is what a computer does every few seconds.
func (f *mailFixture) ask(more ...any) (code string, left time.Duration) {
	f.t.Helper()
	body := map[string]any{"id": f.id, "field": "mail", "flow": f.flow}
	for i := 0; i < len(more); i += 2 {
		body[more[i].(string)] = more[i+1]
	}
	r := f.agentCall("exclusive/secret", body, 200)
	return r["value"].(string), time.Duration(r["waitMs"].(float64)) * time.Millisecond
}

func (f *mailFixture) waits(known string) (list []mailWaiting, now string) {
	f.t.Helper()
	r := exclusiveRequest(f.t, f.gatewayFixture, "GET", "/api/admin/mail-codes?known="+url.QueryEscape(known), "admin-session", nil, 200)
	raw, _ := json.Marshal(r["waiting"])
	if err := json.Unmarshal(raw, &list); err != nil {
		f.t.Fatal(err)
	}
	return list, r["known"].(string)
}

func (f *mailFixture) enter(code string, want int) map[string]any {
	f.t.Helper()
	return exclusiveRequest(f.t, f.gatewayFixture, "POST", "/api/admin/mail-codes/"+f.flow.(string), "admin-session", map[string]any{"code": code}, want)
}

func TestAdministratorEntersAMailCode(t *testing.T) {
	f := newMailFixture(t, false)
	if list, _ := f.waits(""); len(list) != 0 {
		t.Fatal("before OpenAI wants a code", list)
	}
	f.enter("123456", 409)
	f.at(0)
	if code, left := f.ask(); code != "" || left != mailWaitOld {
		t.Fatal(code, left)
	}
	list, _ := f.waits("")
	if len(list) != 1 || list[0].Customer != "Gateway" || list[0].Email != "one@example.test" || list[0].Wrong || list[0].OrderID != "" || list[0].Until != f.base.Add(mailWaitOld).UnixMilli() {
		t.Fatalf("%+v", list)
	}
	for _, bad := range []string{"", "12345", "1234567", "12345a", "１２３４５６"} {
		f.enter(bad, 400)
	}
	f.enter("918 273", 200)
	if list, _ = f.waits(""); len(list) != 0 {
		t.Fatal("still asks for what it has", list)
	}
	f.at(6 * time.Second)
	if code, _ := f.ask(); code != "918273" {
		t.Fatal("not handed out", code)
	}
	// It asks again: OpenAI has refused that one.
	f.at(12 * time.Second)
	if code, left := f.ask(); code != "" || left != mailWaitOld {
		t.Fatal("used twice", code, left)
	}
	if list, _ = f.waits(""); len(list) != 1 || !list[0].Wrong {
		t.Fatalf("%+v", list)
	}
	for _, code := range []string{"817263", "716253"} {
		f.enter(code, 200)
		if got, _ := f.ask(); got != code {
			t.Fatal(got)
		}
		f.ask()
	}
	if r := f.enter("615243", 409); !strings.Contains(r["error"].(string), "3 次") {
		t.Fatal(r)
	}

	// Who and when is on record, the codes are nowhere.
	logs, _, err := f.store.AuditLogsPage(store.HistoryFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	entered := 0
	for _, l := range logs {
		if l.Action == "exclusive.mail_enter" {
			entered++
		}
	}
	if entered != 3 {
		t.Fatal("audit", entered)
	}
	for _, suffix := range []string{"", "-wal"} {
		raw, _ := os.ReadFile(f.dbPath + suffix)
		for _, code := range []string{"918273", "817263", "716253", "918 273"} {
			if bytes.Contains(raw, []byte(code)) {
				t.Fatal("a code in the database", suffix)
			}
		}
	}
}

func TestLateMailCodeCostsNothing(t *testing.T) {
	f := newMailFixture(t, false)
	for try := range 4 {
		f.at(time.Duration(try) * 3 * time.Minute)
		if try > 0 {
			f.start()
		}
		f.ask()
		r := f.agentCall("exclusive/login/result", map[string]any{"id": f.id, "flow": f.flow, "fault": "mail"}, 409)
		if !strings.Contains(r["error"].(string), "稍后再点一次") || r["code"] != "mail_late" {
			t.Fatal(r)
		}
		if list, _ := f.waits(""); len(list) != 0 {
			t.Fatal("the sign-in is over", list)
		}
		f.enter("123456", 409)
	}
	card, err := f.store.Exclusive(f.id)
	if err != nil || card.Status != "assigned" || card.Fault != "" || card.LoginNote != "" || card.TenantID != f.device.TenantID {
		t.Fatalf("%+v, %v", card, err)
	}
	// It still can be signed in to.
	f.at(12 * time.Minute)
	f.start()
	f.ask()
	f.enter("123456", 200)
	f.ask()
	login := map[string]any{"id": f.id, "flow": f.flow, "version": 1, "accessToken": f.token("plus", 240*time.Hour), "refreshToken": "device-rt-1"}
	if r := f.agentCall("exclusive/login/result", login, 200); r["ok"] != true {
		t.Fatal(r)
	}
	f.agentCall("exclusive/secret", map[string]any{"id": f.id, "field": "mail", "flow": f.flow}, 409)
}

func TestMailWaitFollowsTheComputer(t *testing.T) {
	f := newMailFixture(t, false)
	// This client leaves the time to the server. Neither a refused code nor a
	// new mail starts it again.
	f.at(0)
	if _, left := f.ask("waits", true, "passwordRefused", true); left != mailWaitTime {
		t.Fatal(left)
	}
	list, _ := f.waits("")
	if len(list) != 1 || !list[0].PasswordRefused || list[0].Resent {
		t.Fatalf("%+v", list)
	}
	f.enter("111222", 200)
	f.at(10 * time.Second)
	if code, _ := f.ask("waits", true, "resent", 1); code != "" {
		t.Fatal("a code of the older mail")
	}
	if list, _ = f.waits(""); len(list) != 1 || !list[0].Resent || list[0].Until != f.base.Add(mailWaitTime).UnixMilli() {
		t.Fatalf("%+v", list)
	}
	f.enter("222333", 200)
	if code, _ := f.ask("waits", true, "resent", 1); code != "222333" {
		t.Fatal(code)
	}
	f.at(20 * time.Second)
	if _, left := f.ask("waits", true, "resent", 1); left != mailWaitTime-20*time.Second {
		t.Fatal(left)
	}
	if list, _ = f.waits(""); len(list) != 1 || list[0].Resent || !list[0].Wrong {
		t.Fatalf("%+v", list)
	}
	// It stops asking: closed, cancelled or offline.
	f.at(20*time.Second + mailSilence + time.Second)
	if list, _ = f.waits(""); len(list) != 0 {
		t.Fatal(list)
	}
	f.enter("333444", 409)
	// Back again, until its time is over.
	f.at(mailWaitTime - time.Second)
	f.ask("waits", true, "resent", 1)
	if list, _ = f.waits(""); len(list) != 1 {
		t.Fatal("came back")
	}
	f.at(mailWaitTime)
	if _, left := f.ask("waits", true, "resent", 1); left != 0 {
		t.Fatal(left)
	}
	if list, _ = f.waits(""); len(list) != 0 {
		t.Fatal(list)
	}
	f.enter("333444", 409)
}

func TestMailboxComesFirst(t *testing.T) {
	f := newMailFixture(t, true)
	f.at(0)
	f.ask()
	if list, _ := f.waits(""); len(list) != 0 {
		t.Fatal("the mail may still arrive", list)
	}
	f.at(mailBoxFirst)
	f.ask()
	if list, _ := f.waits(""); len(list) != 1 {
		t.Fatal("nobody is asked")
	}
	// The mail arrives after all.
	f.setMail("222222", f.base.Add(time.Minute).UTC().Format(time.RFC3339))
	if code, _ := f.ask(); code != "222222" {
		t.Fatal(code)
	}
	if list, _ := f.waits(""); len(list) != 0 {
		t.Fatal(list)
	}
	// A link that does not work is a matter for the administrator at once.
	broken := "not json"
	f.mail.Store(&broken)
	f.ask()
	if list, _ := f.waits(""); len(list) != 1 || list[0].Wrong {
		t.Fatalf("%+v", list)
	}
}

func TestACodeFromBeforeTheSigninWithoutAComparison(t *testing.T) {
	f := newMailFixture(t, true)
	good := *f.mail.Load()
	broken := "not json"
	f.mail.Store(&broken)
	f.start() // the mailbox does not answer
	f.mail.Store(&good)
	f.setMail("111111", time.Now().Add(-20*time.Second).UTC().Format(time.RFC3339))
	if code, _ := f.ask(); code != "" {
		t.Fatal("the code of an earlier sign-in", code)
	}
	// Another server only knows the second in which the sign-in began.
	f.at(0)
	f.start()
	f.signins = signinFlows{}
	f.setMail("111111", f.base.Truncate(time.Second).UTC().Format(time.RFC3339Nano))
	if code, _ := f.ask(); code != "" {
		t.Fatal("the code of an earlier sign-in after a restart", code)
	}
	f.setMail("222222", time.Now().Add(5*time.Second).UTC().Format(time.RFC3339))
	if code, _ := f.ask(); code != "222222" {
		t.Fatal(code)
	}
}

// The time of such a link may count from the first time that it is opened.
func TestAPageWithOneAddressIsOpenedOnlyForACode(t *testing.T) {
	f := newMailFixture(t, false)
	var calls atomic.Int32
	status, mails := 200, ""
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"ok":true,"data":{"aliasEmail":%q,"shareStatus":"active","notices":[],"emails":[%s]}}`, r.URL.Query().Get("alias_email"), mails)
	}))
	t.Cleanup(site.Close)
	f.Server.inbox = site.Client()
	mail := func(code string, at time.Time) string {
		return fmt.Sprintf(`{"id":1,"fromAddress":"noreply@tm.openai.com","subject":"Your ChatGPT code is %s","receivedAt":%q}`, code, at.UTC().Format(time.RFC3339Nano))
	}
	email := f.agentCall("exclusive/login/start", map[string]any{"id": f.id}, 200)["email"].(string)
	link := func(key string) {
		t.Helper()
		exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", map[string]any{"mailSource": "link", "inboxUrl": site.URL + "/messages/" + url.PathEscape(email) + "?token=" + strings.Repeat(key, 32)}, 200)
		f.start()
		if n := calls.Load(); n != 0 {
			t.Fatal("opened before a code was needed", n)
		}
	}
	link("5e")
	mails = mail("111111", time.Now().Add(-20*time.Second))
	if code, _ := f.ask(); code != "" || calls.Load() != 1 {
		t.Fatal(code, calls.Load())
	}
	// It is asked again only after a while, so this is another link.
	calls.Store(0)
	link("6e")
	mails = mail("222222", time.Now().Add(time.Second))
	if code, _ := f.ask(); code != "222222" {
		t.Fatal(code)
	}
	// Once the website says no, this sign-in is for the administrator.
	calls.Store(0)
	link("7e")
	status = 401
	for range 3 {
		if code, _ := f.ask(); code != "" {
			t.Fatal(code)
		}
	}
	if list, _ := f.waits(""); calls.Load() != 1 || len(list) != 1 {
		t.Fatal(calls.Load(), list)
	}
	// Not only because it was asked a moment ago.
	if !f.signins.open[f.device.ID].closed {
		t.Fatal("it would be asked again")
	}
}

func TestPageHearsOfAWaitAtOnce(t *testing.T) {
	f := newMailFixture(t, false)
	_, known := f.waits("")
	type answer struct {
		n    int
		took time.Duration
	}
	got := make(chan answer, 1)
	begun := time.Now()
	go func() {
		list, _ := f.waits(known)
		got <- answer{len(list), time.Since(begun)}
	}()
	select {
	case a := <-got:
		t.Fatal("did not wait", a)
	case <-time.After(300 * time.Millisecond):
	}
	f.ask()
	select {
	case a := <-got:
		if a.n != 1 {
			t.Fatal(a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no news")
	}
	// The end of the server does not wait for the pages.
	_, known = f.waits("")
	go func() { list, _ := f.waits(known); got <- answer{n: len(list)} }()
	time.Sleep(100 * time.Millisecond)
	f.Server.Shutdown()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("holds up the end")
	}
}

func TestOnlyThePlatformEntersMailCodes(t *testing.T) {
	f := newMailFixture(t, false)
	f.ask()
	if err := f.store.CreateSession(f.sessionHash("customer"), "tenant", f.device.TenantID, time.Hour); err != nil {
		t.Fatal(err)
	}
	for _, who := range []struct {
		cookie string
		want   int
	}{{"customer", http.StatusForbidden}, {"", http.StatusUnauthorized}} {
		exclusiveRequest(t, f.gatewayFixture, "GET", "/api/admin/mail-codes", who.cookie, nil, who.want)
		exclusiveRequest(t, f.gatewayFixture, "POST", "/api/admin/mail-codes/"+f.flow.(string), who.cookie, map[string]any{"code": "123456"}, who.want)
	}
	if code, _ := f.ask(); code != "" {
		t.Fatal("took it")
	}
}

// Two computers of one customer sign in to the same account. Each code is for
// one of them.
func TestMailCodeIsForOneSignIn(t *testing.T) {
	f := newMailFixture(t, false)
	other := store.Device{ID: "other", TenantID: f.device.TenantID, Name: "Laptop"}
	box, err := f.store.ExclusiveInbox(f.device.TenantID, f.device.ID, f.id)
	if err != nil {
		t.Fatal(err)
	}
	now := f.store.Now()
	f.signins.set(other.ID, signinFlow{id: "sgn_other", card: f.id, device: other.Name, start: now})
	f.ask()
	if _, ok := f.signins.ask(other.ID, "sgn_other", box, mailAsk{}, now); !ok {
		t.Fatal("no second sign-in")
	}
	f.signins.needPerson(other.ID, "sgn_other")
	list, _ := f.waits("")
	if len(list) != 2 || list[0].Device == list[1].Device || list[0].Device == "" {
		t.Fatalf("%+v", list)
	}
	f.enter("918273", 200)
	if g, _ := f.signins.ask(other.ID, "sgn_other", box, mailAsk{}, now); g.mail.code != "" {
		t.Fatal("went to the other computer")
	}
	// Neither another name nor another card gets it.
	f.agentCall("exclusive/secret", map[string]any{"id": f.id, "field": "mail", "flow": "sgn_other"}, 409)
	wrong := box
	wrong.Card = "exc_other"
	if _, ok := f.signins.ask(f.device.ID, f.flow.(string), wrong, mailAsk{}, now); ok {
		t.Fatal("not for this card")
	}
	if code, _ := f.ask(); code != "918273" {
		t.Fatal(code)
	}
	// One that nobody comes for does not stay.
	f.ask()
	f.enter("817263", 200)
	f.signins.forget(f.flow.(string), "817263")
	if code, _ := f.ask(); code != "" {
		t.Fatal("still there")
	}
	// Whatever ends the account's service ends its sign-ins.
	exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", map[string]any{"password": "test-only-new"}, 200)
	if list, _ = f.waits(""); len(list) != 0 {
		t.Fatalf("%+v", list)
	}
}

// The server was started again while OpenAI's page waits for a code.
func TestMailWaitOutlivesTheServer(t *testing.T) {
	f := newMailFixture(t, false)
	f.ask()
	f.signins.end(func(string, signinFlow) bool { return true })
	if list, _ := f.waits(""); len(list) != 0 {
		t.Fatal(list)
	}
	f.ask()
	f.enter("918273", 200)
	if code, _ := f.ask(); code != "918273" {
		t.Fatal(code)
	}
	// One that has ended does not come back.
	f.agentCall("exclusive/login/result", map[string]any{"id": f.id, "flow": f.flow, "fault": "mail"}, 409)
	f.agentCall("exclusive/secret", map[string]any{"id": f.id, "field": "mail", "flow": f.flow}, 409)
}

func TestAdministratorSeesWhoMissedACode(t *testing.T) {
	f := newMailFixture(t, false)
	missed := func(want int) []any {
		t.Helper()
		list, _ := exclusiveRequest(t, f.gatewayFixture, "GET", "/api/state", "admin-session", nil, 200)["mailMissed"].([]any)
		if len(list) != want {
			t.Fatal(list)
		}
		return list
	}
	missed(0)
	f.ask()
	missed(0) // it still waits
	f.enter("918273", 200)
	missed(0)
	swap := func(code string) {
		t.Helper()
		r := exclusiveRequest(t, f.gatewayFixture, "POST", "/api/admin/shop/orders/ord_none/reissue", "admin-session", map[string]any{"cardId": f.id, "unused": true}, 409)
		if r["code"] != code {
			t.Fatal(r)
		}
	}
	swap("code_given")
	f.ask()
	missed(0) // the page is at work with it
	swap("code_given")
	f.at(mailUse + 5*time.Second)
	missed(1) // nothing came of that
	f.at(time.Minute)
	missed(0)
	f.ask()
	f.agentCall("exclusive/login/result", map[string]any{"id": f.id, "flow": f.flow, "fault": "mail"}, 409)
	if m := missed(1)[0].(map[string]any); m["cardId"] != f.id || m["customer"] != "Gateway" || m["device"] != f.device.Name || m["at"] == "" {
		t.Fatal(m)
	}
	f.at(4 * 24 * time.Hour)
	if old, err := f.store.MailsMissed(); err != nil || len(old) != 0 {
		t.Fatal(old, err)
	}
	f.at(time.Minute)
	missed(1)
	f.start()
	login := map[string]any{"id": f.id, "flow": f.flow, "version": 1, "accessToken": f.token("plus", 240*time.Hour), "refreshToken": "device-rt-1"}
	f.agentCall("exclusive/login/result", login, 200)
	missed(0)
}

// The code was only the way around a password that OpenAI refuses.
func TestRefusedPasswordIsReported(t *testing.T) {
	f := newMailFixture(t, false)
	f.ask("passwordRefused", true, "waits", true)
	r := f.agentCall("exclusive/login/result", map[string]any{"id": f.id, "flow": f.flow, "fault": "mail", "passwordRefused": true}, 200)
	if r["fault"] != "password" {
		t.Fatal(r)
	}
	if card, err := f.store.Exclusive(f.id); err != nil || card.Fault != "password" {
		t.Fatal(card.Fault, err)
	}
}

// A website for the codes is for the administrator to open. The server leaves it
// alone, and no computer hears of it.
func TestWebsiteForTheCodes(t *testing.T) {
	f := newMailFixture(t, false)
	const site = "https://codes.example.test/"
	exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", map[string]any{"mailSource": "site", "inboxUrl": site}, 200)
	f.start()
	if strings.Contains(f.reply, "codes.example") || !strings.Contains(f.reply, `"mailbox":false`) {
		t.Fatal(f.reply)
	}
	f.ask()
	if list, _ := f.waits(""); strings.Contains(f.reply, "codes.example") || len(list) != 1 || list[0].Site != site {
		t.Fatal(f.reply, list)
	}
}

// What the website needs goes to one computer, while that waits for a code, and
// only as much as the website asks for.
func TestMailVisit(t *testing.T) {
	f := newMailFixture(t, false)
	site := inbox.Website{ID: "second", Name: "样例二站", Method: inbox.Visit, Rules: mailsite.Site{URL: "https://codes.example.test/", Email: "#e", Password: "#p", Submit: "#s", Code: "#c"}}
	useWebsites(t, site)
	visit := func(want int) string {
		t.Helper()
		v, _ := f.agentCallRaw("exclusive/secret", map[string]any{"id": f.id, "field": "visit", "flow": f.flow}, want)["value"].(string)
		return v
	}
	wants := func(more ...any) bool {
		t.Helper()
		f.ask(append([]any{"waits", true, "visit", "able"}, more...)...)
		return strings.Contains(f.reply, `"visit":true`)
	}
	// An account of another channel.
	if wants() {
		t.Fatal("not for this account")
	}
	visit(409)
	exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", map[string]any{"mailSource": "second"}, 200)
	f.at(0)
	f.start()
	visit(409) // OpenAI's page does not wait for a code yet
	if !wants() || strings.Contains(f.reply, "codes.example") {
		t.Fatal(f.reply)
	}
	if list, _ := f.waits(""); len(list) != 0 {
		t.Fatal("asks the administrator at once", list)
	}
	v := visit(200)
	if !strings.Contains(v, "test-only-pass") || !strings.Contains(v, "one@example.test") || strings.Contains(v, "JBSWY3DPEHPK3PXP") || strings.Contains(v, `"secret"`) {
		t.Fatal("not what the website asks for")
	}
	// Another website wants the key as well.
	site.Rules.Secret = "#k"
	inbox.Websites = []inbox.Website{site}
	if v = visit(200); !strings.Contains(v, "JBSWY3DPEHPK3PXP") {
		t.Fatal("no key")
	}
	visit(200)
	visit(409) // often enough
	f.agentCall("exclusive/secret", map[string]any{"id": f.id, "field": "visit", "flow": "sgn_other"}, 409)

	// It did not work out: now the administrator is asked, with the way there.
	f.start()
	if !wants() {
		t.Fatal(f.reply)
	}
	f.ask("waits", true, "visit", "failed")
	if list, _ := f.waits(""); len(list) != 1 || list[0].Site != "https://codes.example.test/" || list[0].SiteName != "样例二站" || strings.Contains(f.reply, "样例二站") {
		t.Fatalf("%+v", list)
	}
	// So it is when a computer takes too long, and for clients that cannot do it.
	f.start()
	wants()
	f.at(mailVisitFirst)
	if wants() {
		t.Fatal("waits for ever")
	}
	if list, _ := f.waits(""); len(list) != 1 {
		t.Fatal(list)
	}
	f.start()
	f.ask()
	if list, _ := f.waits(""); len(list) != 1 {
		t.Fatal("an old client", list)
	}
	raw, _ := os.ReadFile(f.dbPath + "-wal")
	if bytes.Contains(raw, []byte("JBSWY3DPEHPK3PXP")) || bytes.Contains(raw, []byte("test-only-pass")) {
		t.Fatal("in the database")
	}
}

// A computer that has found a code on the website does not say so. It just stops
// asking, and is at work with the code.
func TestCodeFromTheWebsiteIsAtWork(t *testing.T) {
	f := newMailFixture(t, false)
	useWebsites(t, inbox.Website{ID: "second", Name: "样例二站", Method: inbox.Visit, Rules: mailsite.Site{URL: "https://codes.example.test/", Email: "#e", Submit: "#s", Code: "#c"}})
	exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", map[string]any{"mailSource": "second"}, 200)
	f.start()
	missed := func() int {
		t.Helper()
		r := exclusiveRequest(t, f.gatewayFixture, "GET", "/api/state", "admin-session", nil, 200)
		list, _ := r["mailMissed"].([]any)
		return len(list)
	}
	swap := func(code string) {
		t.Helper()
		r := exclusiveRequest(t, f.gatewayFixture, "POST", "/api/admin/shop/orders/ord_none/reissue", "admin-session", map[string]any{"cardId": f.id, "unused": true}, map[string]int{"code_given": 409, "": 404}[code])
		if got, _ := r["code"].(string); code != "" && got != code {
			t.Fatal(r)
		}
	}
	f.at(0)
	f.ask("waits", true, "visit", "able")
	f.at(170 * time.Second) // the second visit: OpenAI has refused the first code
	f.ask("waits", true, "visit", "able")
	f.agentCallRaw("exclusive/secret", map[string]any{"id": f.id, "field": "visit", "flow": f.flow}, 200)
	f.at(mailVisitFirst) // so the administrator is asked as well
	f.ask("waits", true, "visit", "able")
	if list, _ := f.waits(""); len(list) != 1 {
		t.Fatal(list)
	}
	f.at(mailVisitFirst + mailSilence + time.Second) // it has the code by now
	if n := missed(); n != 0 {
		t.Fatal("shown as missed", n)
	}
	swap("code_given")
	// It says that nothing came of it, and then that it has given up.
	f.ask("waits", true, "visit", "failed")
	swap("")
	f.at(mailVisitFirst + 3*mailSilence)
	if n := missed(); n != 1 {
		t.Fatal("not shown as missed", n)
	}
}

// Saving an account's data without a change does not end a sign-in.
func TestSavingNothingEndsNothing(t *testing.T) {
	f := newMailFixture(t, false)
	f.ask()
	save := func(body map[string]any, waiting int) {
		t.Helper()
		exclusiveRequest(t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", body, 200)
		if list, _ := f.waits(""); len(list) != waiting {
			t.Fatal(body, list)
		}
	}
	save(map[string]any{}, 1)
	save(map[string]any{"mailSource": "manual"}, 1)
	save(map[string]any{"password": "test-only-new"}, 0)
}

// A computer that may not use an account gets no code either. That this one then
// gives up says nothing about the account.
func TestNoMailCodeWhilePaused(t *testing.T) {
	f := newMailFixture(t, false)
	f.ask()
	f.enter("918273", 200)
	db, err := sql.Open("sqlite", f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`INSERT INTO ip_holds(device_id,tenant_id,rule,country,place,score,mark,held_at,checked_at) VALUES(?,?,'score','','',41,'m',1,1)`, f.device.ID, f.device.TenantID); err != nil {
		t.Fatal(err)
	}
	if r := f.agentCall("exclusive/secret", map[string]any{"id": f.id, "field": "mail", "flow": f.flow}, 409); r["code"] != "ip_paused" || strings.Contains(f.reply, "918273") {
		t.Fatal(r)
	}
	if r := f.agentCall("exclusive/login/result", map[string]any{"id": f.id, "flow": f.flow, "fault": "mail", "passwordRefused": true}, 409); r["code"] != "mail_late" {
		t.Fatal(r)
	}
	if card, err := f.store.Exclusive(f.id); err != nil || card.Fault != "" || card.TenantID != f.device.TenantID {
		t.Fatal(card, err)
	}
}
