package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// proofFixture has an account whose codes come from a website that wants proof.
type proofFixture struct {
	*mailFixture
	mu      sync.Mutex
	status  int
	body    string
	matches string
	asked   []string
	hold    chan struct{} // answers wait for it, if not nil
}

// useWebsites replaces the list, so that no test ever gets to a real one.
func useWebsites(t *testing.T, list ...inbox.Website) {
	was := inbox.Websites
	inbox.Websites = list
	t.Cleanup(func() { inbox.Websites = was })
}

func newProofFixture(t *testing.T) *proofFixture {
	f := &proofFixture{mailFixture: newMailFixture(t, false), status: 200, body: `{"status":"pending"}`, matches: `{"matches":[true]}`}
	pause := inbox.ProofPause
	inbox.ProofPause = 0
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.asked = append(f.asked, string(raw))
		status, body, hold := f.status, f.body, f.hold
		if strings.HasSuffix(r.URL.Path, "/match") {
			status, body = 200, f.matches
		}
		f.mu.Unlock()
		if hold != nil {
			<-hold
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(func() { site.Close(); inbox.ProofPause = pause })
	f.Server.inbox = site.Client()
	useWebsites(t, inbox.Website{ID: "sample", Name: "样例站", Method: inbox.Proof, URL: site.URL})
	f.profile(map[string]any{"mailSource": "sample"}, 200)
	f.base = time.Now()
	f.at(0)
	return f
}

func (f *proofFixture) profile(body map[string]any, want int) map[string]any {
	f.t.Helper()
	return exclusiveRequest(f.t, f.gatewayFixture, "PATCH", "/api/admin/exclusive/"+f.id+"/profile", "admin-session", body, want)
}

func (f *proofFixture) says(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.body = status, body
}

func (f *proofFixture) has(code string, at time.Time) {
	f.says(200, `{"status":"available","code":"`+code+`","received_at":"`+at.UTC().Format(time.RFC3339)+`"}`)
}

func (f *proofFixture) times() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

// row is what the administrator sees: nothing, a customer whose code the server
// still looks for, or one who needs a person.
func (f *proofFixture) row() string {
	f.t.Helper()
	switch list, _ := f.waits(""); {
	case len(list) == 0:
		return "none"
	case len(list) > 1:
		f.t.Fatalf("%+v", list)
	case list[0].Auto:
		return "auto"
	}
	return "asked"
}

func TestCodeFromAProofSite(t *testing.T) {
	f := newProofFixture(t)
	f.has("111111", f.base.Add(-3*time.Minute))
	f.start()
	if !strings.Contains(f.reply, `"mailbox":true`) || strings.Contains(f.reply, "127.0.0.1") || strings.Contains(f.reply, "样例站") {
		t.Fatal(f.reply)
	}
	if code, left := f.ask("waits", true); code != "" || left != mailWaitTime || f.row() != "auto" {
		t.Fatal("the code of an earlier sign-in", code, left, f.row())
	}
	f.at(20 * time.Second)
	f.has("222222", f.base.Add(12*time.Second))
	if code, _ := f.ask("waits", true); code != "222222" || f.row() != "none" {
		t.Fatal(code, f.row())
	}
	// OpenAI did not take it, and then sends the same one again.
	f.at(30 * time.Second)
	if code, _ := f.ask("waits", true); code != "" || f.row() != "auto" {
		t.Fatal("the refused code again", code, f.row())
	}
	f.has("222222", f.base.Add(28*time.Second))
	if code, _ := f.ask("waits", true); code != "" {
		t.Fatal("the refused code from a newer mail", code)
	}
	// Only what it sends when it is asked for another one may be the same again.
	// This mail was there before the computer had the code.
	f.has("222222", f.base.Add(15*time.Second))
	if code, _ := f.ask("waits", true, "resent", 1); code != "" {
		t.Fatal("the refused code after another one was asked for", code)
	}
	f.at(40 * time.Second)
	f.has("222222", f.base.Add(38*time.Second))
	if code, _ := f.ask("waits", true, "resent", 1); code != "222222" {
		t.Fatal("not the one that was sent anew", code)
	}
	if code, _ := f.ask("waits", true, "resent", 1); code != "" {
		t.Fatal("refused twice", code)
	}
	f.at(99 * time.Second)
	if f.ask("waits", true); f.row() != "auto" {
		t.Fatal(f.row())
	}
	f.at(100 * time.Second)
	if _, left := f.ask("waits", true); f.row() != "asked" || left != mailWaitTime-100*time.Second {
		t.Fatal("the wait became longer", f.row(), left)
	}
	// The website is still asked, and may be faster than the administrator.
	f.has("333333", f.base.Add(80*time.Second))
	if code, _ := f.ask("waits", true); code != "333333" {
		t.Fatal(code)
	}

	logs, _, err := f.store.AuditLogsPage(store.HistoryFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(logs)
	for _, secret := range []string{"样例站", "127.0.0.1", "222222", "333333", inbox.ProofOf("one@example.test", "JBSWY3DPEHPK3PXP")} {
		if strings.Contains(string(raw), secret) {
			t.Error("on record:", secret)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, body := range f.asked {
		if strings.Contains(body, "test-only-pass") || strings.Contains(body, "JBSWY3DPEHPK3PXP") || strings.Contains(body, "222222") {
			t.Error("sent", body)
		}
	}
}

func TestAdministratorIsFasterThanTheProofSite(t *testing.T) {
	f := newProofFixture(t)
	f.start()
	f.ask("waits", true)
	if f.row() != "auto" {
		t.Fatal(f.row())
	}
	f.enter("918273", 200)
	if code, _ := f.ask("waits", true); code != "918273" {
		t.Fatal(code)
	}
	// The website has the same mail, and OpenAI has refused its code.
	f.has("918273", f.base.Add(time.Second))
	if code, _ := f.ask("waits", true); code != "" {
		t.Fatal(code)
	}
}

func TestOlderClientLeavesTimeForTheAdministrator(t *testing.T) {
	f := newProofFixture(t)
	f.start()
	if _, left := f.ask(); left != mailWaitOld || f.row() != "auto" {
		t.Fatal(left, f.row())
	}
	f.at(mailWaitOld / 2)
	if _, left := f.ask(); left != mailWaitOld/2 || f.row() != "asked" {
		t.Fatal(left, f.row())
	}
}

func TestProofSiteInTrouble(t *testing.T) {
	f := newProofFixture(t)
	// It may pass by itself.
	f.says(502, "<html>")
	f.start()
	if f.ask("waits", true); f.row() != "auto" {
		t.Fatal(f.row())
	}
	f.has("222222", f.base.Add(5*time.Second))
	if code, _ := f.ask("waits", true); code != "222222" {
		t.Fatal(code)
	}
	// Nothing to wait for.
	f.says(200, "<html>")
	f.start()
	if f.ask("waits", true); f.row() != "asked" {
		t.Fatal(f.row())
	}
	f.says(403, `{"error":"x","retryable":false}`)
	f.start()
	if !strings.Contains(f.reply, `"mailbox":false`) {
		t.Fatal(f.reply)
	}
	n := f.times()
	f.ask("waits", true)
	if f.ask("waits", true); f.row() != "asked" || f.times() != n {
		t.Fatal("asks a website that has nothing", f.row(), f.times()-n)
	}
	// It wants a pause that is longer than the customer should wait for nobody.
	f.says(200, `{"status":"pending"}`)
	f.start()
	f.says(429, "{}")
	if f.ask("waits", true); f.row() != "asked" {
		t.Fatal(f.row())
	}
	n = f.times()
	if f.ask("waits", true); f.times() != n {
		t.Fatal("asked during the pause")
	}
}

func TestProofSiteAndTheAdministrator(t *testing.T) {
	f := newProofFixture(t)
	snap := func() string {
		s, err := f.store.BuildSnapshot("platform", "", func(string) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(s.MailWebsites)
		return fmt.Sprintf("%s %s %t", raw, s.ExclusiveAccounts[0].MailSource, s.ExclusiveAccounts[0].MailGone)
	}
	if got := snap(); got != `[{"id":"sample","name":"样例站","method":"proof"}] sample false` {
		t.Fatal(got)
	}
	own, err := f.store.BuildSnapshot("tenant", f.device.TenantID, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(own); strings.Contains(string(raw), "样例站") || strings.Contains(string(raw), "sample") {
		t.Fatal("a customer sees the channel")
	}
	f.start()
	f.ask("waits", true)
	if list, _ := f.waits(""); len(list) != 1 || list[0].SiteName != "样例站" || strings.Contains(f.reply, "样例站") {
		t.Fatalf("%+v", list)
	}

	check := func(want int) any {
		t.Helper()
		return exclusiveRequest(t, f.gatewayFixture, "POST", "/api/admin/exclusive/"+f.id+"/mail-check", "admin-session", map[string]any{}, want)["matched"]
	}
	if check(200) != true {
		t.Error("not matched")
	}
	f.matches = `{"matches":[false]}`
	if check(200) != false {
		t.Error("matched")
	}
	f.matches = `<html>`
	if check(200) != nil {
		t.Error("knows what the website did not say")
	}

	// Without the website it is up to the administrator, until it is back.
	was := inbox.Websites
	inbox.Websites = nil
	n := f.times()
	f.start()
	if f.ask("waits", true); f.row() != "asked" || f.times() != n || snap() != "null manual true" {
		t.Fatal(f.row(), snap())
	}
	check(409)
	f.profile(map[string]any{"mailSource": "sample"}, 400)
	f.profile(map[string]any{"password": "another-pass"}, 200)
	inbox.Websites = was
	if got := snap(); !strings.HasSuffix(got, "sample false") {
		t.Fatal(got)
	}
	if raw, _ := os.ReadFile(f.dbPath + "-wal"); strings.Contains(string(raw), inbox.ProofOf("one@example.test", "JBSWY3DPEHPK3PXP")) {
		t.Error("the proof is in the database")
	}
}

// A page that was open during the update still sends the field that is gone.
func TestSettingsOfAnOlderPage(t *testing.T) {
	f := newProofFixture(t)
	put := func(body map[string]any, want int) map[string]any {
		t.Helper()
		return exclusiveRequest(t, f.gatewayFixture, "PUT", "/api/admin/client-login", "admin-session", body, want)
	}
	for _, site := range []any{`{"url":"https://codes.example.test/"}`, "", nil} {
		for _, mode := range []string{"off", "on"} {
			if set := put(map[string]any{"mode": mode, "mailSite": site}, 200); set["mode"] != mode || set["mailSite"] != nil {
				t.Fatal(site, set)
			}
		}
	}
	put(map[string]any{"mode": "off", "other": 1}, 400)
}

func (f *proofFixture) holds(on bool) (release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hold = nil; !on {
		return nil
	}
	hold := make(chan struct{})
	f.hold = hold
	return sync.OnceFunc(func() { close(hold) })
}

func (f *proofFixture) until(what string, yes func() bool) {
	f.t.Helper()
	for end := time.Now().Add(10 * time.Second); !yes(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			f.t.Fatal("never", what)
		}
	}
}

func answersWithin(t *testing.T, d time.Duration) {
	was := mailAnswerIn
	mailAnswerIn = d
	t.Cleanup(func() { mailAnswerIn = was })
}

// The website takes too long to say what was there before. When it does, that is
// still from before.
func TestLateAnswerAboutTheTimeBefore(t *testing.T) {
	answersWithin(t, 100*time.Millisecond)
	f := newProofFixture(t)
	f.has("111111", f.base.Add(-20*time.Second)) // just before, so only the comparison tells
	release := f.holds(true)
	defer release()
	f.start()
	if code, _ := f.ask("waits", true); code != "" || f.row() != "auto" || f.times() != 1 {
		t.Fatal("asks once more before it knows", code, f.row(), f.times())
	}
	f.holds(false)
	release()
	f.until("compared", func() bool { return f.latest().seen.Code() == "111111" })
	if code, _ := f.ask("waits", true); code != "" || f.row() != "auto" {
		t.Fatal("an old code", code, f.row())
	}
	f.has("222222", f.base.Add(5*time.Second))
	f.at(10 * time.Second)
	if code, _ := f.ask("waits", true); code != "222222" {
		t.Fatal(code)
	}
}

// It takes so long that the website already has the code of this sign-in.
func TestLateAnswerHasTheNewCode(t *testing.T) {
	answersWithin(t, 100*time.Millisecond)
	for name, c := range map[string]struct {
		sent time.Duration // after the sign-in went on
		want string
	}{"new": {5 * time.Second, "222222"}, "from before": {-5 * time.Second, ""}} {
		f := newProofFixture(t)
		f.has("222222", f.base.Add(c.sent))
		release := f.holds(true)
		f.start()
		f.at(12 * time.Second)
		if code, _ := f.ask("waits", true); code != "" || f.times() != 1 {
			t.Fatal(name, "before the answer", code, f.times())
		}
		f.holds(false)
		release()
		f.until("compared", func() bool { return f.latest().blind || f.latest().seen.Code() != "" })
		if at := f.latest(); at.blind != (c.want != "") {
			t.Fatal(name, "blind", at.blind)
		}
		if code, _ := f.ask("waits", true); code != c.want {
			t.Fatalf("%s: %q", name, code)
		}
		// Handed out once, like any other.
		if code, _ := f.ask("waits", true); code != "" {
			t.Fatalf("%s: again %q", name, code)
		}
	}
}

func (f *proofFixture) latest() signinFlow {
	f.signins.mu.Lock()
	defer f.signins.mu.Unlock()
	return f.signins.open[f.device.ID]
}

// Without a comparison, what is from before the sign-in is never new. The clocks
// may differ, but a wrong code costs a try.
func TestNoComparison(t *testing.T) {
	f := newProofFixture(t)
	again := func() { // as after the server was started anew
		f.signins.end(func(string, signinFlow) bool { return true })
	}
	for name, lose := range map[string]func(){
		"no answer": func() { f.says(502, ""); f.start() },
		"nonsense":  func() { f.says(200, "<html>"); f.start() },
		"restarted": func() { f.says(200, `{"status":"pending"}`); f.start(); again() },
	} {
		f.at(0)
		lose()
		f.has("111111", f.base.Add(-2*time.Second))
		if code, _ := f.ask("waits", true); code != "" {
			t.Error(name, "an old code", code)
		}
		f.has("222222", f.base.Add(2*time.Second))
		if code, _ := f.ask("waits", true); code != "222222" {
			t.Error(name, "a new one", code)
		}
	}
	// With one, the clocks may differ a little.
	f.says(200, `{"status":"pending"}`)
	f.start()
	f.has("333333", f.base.Add(-2*time.Second))
	if code, _ := f.ask("waits", true); code != "333333" {
		t.Error(code)
	}
}

// A second sign-in does not begin with what the website said during the first.
func TestEachSigninLooksAnew(t *testing.T) {
	f := newProofFixture(t)
	f.start()
	inbox.ProofPause = time.Hour
	f.ask("waits", true)
	f.has("111111", f.base.Add(3*time.Second))
	f.at(5 * time.Second)
	n := f.times()
	f.start()
	if f.times() != n+1 || f.latest().seen.Code() != "111111" {
		t.Fatal("an answer from before", f.times()-n, f.latest().seen.Code())
	}
	if code, _ := f.ask("waits", true); code != "" {
		t.Fatal("the code of the first sign-in", code)
	}
}

func TestAdministratorEntersWhileTheProofSiteAnswers(t *testing.T) {
	for _, site := range []string{"222222", ""} {
		f := newProofFixture(t)
		f.start()
		f.ask("waits", true)
		if site != "" {
			f.has(site, f.base.Add(time.Second))
		}
		release, n, got := f.holds(true), f.times(), make(chan string, 1)
		go func() {
			code, _ := f.ask("waits", true)
			got <- code
		}()
		f.until("asked", func() bool { return f.times() > n })
		f.enter("918273", 200)
		f.holds(false)
		release()
		if code := <-got; code != "918273" {
			t.Fatalf("%q instead of what was entered", code)
		}
		// It is used up, and what the website had is another try.
		if code, _ := f.ask("waits", true); code != site {
			t.Fatalf("then %q", code)
		}
	}
}

// Links to a mailbox go on as they did: only the mail and its time count.
func TestSameCodeInANewerMailOfALink(t *testing.T) {
	f := newMailFixture(t, true)
	f.at(20 * time.Second)
	for _, sent := range []time.Duration{10 * time.Second, 15 * time.Second} {
		f.setMail("222222", f.base.Add(sent).UTC().Format(time.RFC3339))
		if code, _ := f.ask("waits", true); code != "222222" {
			t.Fatal(sent, code)
		}
	}
}

// Whoever waits for a slow website must not keep the server from ending.
func TestServerEndsWhileAMailboxIsRead(t *testing.T) {
	f := newProofFixture(t)
	f.start()
	defer f.holds(true)()
	n, done := f.times(), make(chan string, 3)
	go func() { f.ask("waits", true); done <- "code" }()
	f.until("asked", func() bool { return f.times() > n })
	go func() {
		exclusiveRequest(t, f.gatewayFixture, "POST", "/api/admin/exclusive/"+f.id+"/mail-check", "admin-session", map[string]any{}, 200)
		done <- "check"
	}()
	f.until("asked for the account", func() bool { return f.times() > n+1 })
	began := time.Now()
	f.Shutdown()
	for range 2 {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("still waits")
		}
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatal(took)
	}
	if f.latest().mail.seen {
		t.Fatal("bothers the administrator because of this")
	}
}
