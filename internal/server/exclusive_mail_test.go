package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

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
	f.signins.shut()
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
