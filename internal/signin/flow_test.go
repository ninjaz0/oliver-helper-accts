package signin

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"
)

func testRules(t *testing.T) *Rules {
	t.Helper()
	return RulesOr(nil)
}

const auth = "https://auth.openai.com"

func emailPage() Page {
	return Page{URL: auth + "/log-in", Text: "欢迎回来 电子邮件地址 继续 还没有帐户？请注册 或 继续使用 Google 登录",
		Fields:  []Field{{Type: "email", Name: "email", AC: "email", Max: -1, Form: 0}},
		Buttons: []Button{{I: 0, Tag: "button", Type: "submit", Text: "继续", Form: 0}, {I: 1, Tag: "a", Text: "注册", Form: -1}, {I: 2, Tag: "button", Type: "submit", Text: "继续使用 Google 登录", Form: 1}, {I: 3, Tag: "button", Type: "button", Text: "使用手机继续", Form: -1}}}
}
func emailCodePage(option string) Page {
	p := Page{URL: auth + "/email-verification", Text: "检查您的收件箱 输入我们刚刚向 a@b.com 发送的验证码 代码 继续 重新发送电子邮件 " + option,
		Fields:  []Field{{Type: "text", Name: "code", AC: "one-time-code", Mode: "numeric", Max: 6, Form: 0}},
		Buttons: []Button{{I: 0, Tag: "button", Type: "submit", Text: "继续", Form: 0}, {I: 1, Tag: "button", Type: "button", Text: "重新发送电子邮件", Form: -1}}}
	if option != "" {
		p.Buttons = append(p.Buttons, Button{I: 2, Tag: "a", Text: option, Form: -1})
	}
	return p
}
func passwordPage() Page {
	return Page{URL: auth + "/log-in/password", Text: "输入密码 a@b.com 编辑 密码 忘记了密码？ 继续",
		Fields:  []Field{{Type: "password", Name: "current-password", AC: "current-password", Max: -1, Form: 0}},
		Buttons: []Button{{I: 0, Tag: "a", Text: "忘记了密码？", Form: -1}, {I: 1, Tag: "button", Type: "button", Text: "显示密码", Form: 0}, {I: 2, Tag: "button", Type: "submit", Text: "继续", Form: 0}}}
}
func codePage() Page {
	return Page{URL: auth + "/mfa-challenge/x", Text: "验证您的身份 查看您首选的一次性密码应用程序以获取代码 身份验证器 一次性代码 继续 尝试其他方法",
		Fields:  []Field{{Type: "text", Name: "code", AC: "one-time-code", Max: 6, Form: 0}},
		Buttons: []Button{{I: 0, Tag: "button", Type: "submit", Text: "继续", Form: 0}, {I: 1, Tag: "button", Type: "button", Text: "尝试其他方法", Form: -1}}}
}
func consentPage() Page {
	return Page{URL: auth + "/sign-in-with-chatgpt/codex/consent", Text: "使用 ChatGPT 登录 Codex 继续 取消",
		Buttons: []Button{{I: 0, Tag: "button", Type: "button", Text: "取消", Form: -1}, {I: 1, Tag: "button", Type: "submit", Text: "继续", Form: -1}}}
}

// walk plays pages against a flow as a real sign-in would, one second apart.
type walk struct {
	t   *testing.T
	f   *Flow
	now time.Time
}

func newWalk(t *testing.T) *walk { return &walk{t, NewFlow(testRules(t)), time.Unix(1000, 0)} }

// next looks at a page. A new page is seen twice, because its scripts may not
// have taken over yet.
func (w *walk) next(p Page) Action {
	w.t.Helper()
	if w.f.path != p.path() {
		w.now = w.now.Add(time.Second)
		if a := w.f.Next(p, w.now); a.Step != StepWait {
			w.t.Fatalf("did not wait for %s: %+v", p.URL, a)
		}
	}
	w.now = w.now.Add(time.Second)
	return w.f.Next(p, w.now)
}

func (w *walk) want(p Page, step, do, detail string) Action {
	w.t.Helper()
	a := w.next(p)
	got := a.Secret
	if a.Do == "click" {
		got = a.Button.Text
	}
	if a.Step != step || a.Do != do || got != detail {
		w.t.Fatalf("on %s: got %q %q %q (%s), want %q %q %q", p.URL, a.Step, a.Do, got, a.Note, step, do, detail)
	}
	if a.Do != "" {
		w.f.Did(a, w.now)
	}
	return a
}
func (w *walk) form(p Page, step, secret string) {
	w.t.Helper()
	w.want(p, step, "fill", secret)
	for i := range p.Fields {
		p.Fields[i].Filled = true
	}
	w.want(p, step, "click", "继续")
}

func TestWholeSignIn(t *testing.T) {
	w := newWalk(t)
	check := Page{URL: auth + "/log-in", Title: "Just a moment...", Check: true}
	// Nobody is asked to help with a check that passes by itself.
	w.want(check, StepCheck, "", "")
	w.now = w.now.Add(checkWait)
	w.want(check, StepHuman, "", "")
	w.form(emailPage(), StepEmail, "email")
	// The next check gets its own time.
	w.want(check, StepCheck, "", "")
	w.want(emailCodePage("使用密码登录"), StepUsePassword, "click", "使用密码登录")
	w.form(passwordPage(), StepPassword, "password")
	w.form(codePage(), StepCode, "code")
	w.want(consentPage(), StepConsent, "click", "继续")
}

func TestEnglishWordings(t *testing.T) {
	for _, option := range []string{"Continue with password", "Log in with a password", "Use password instead", "Enter your password", "用密码登录", "使用密碼登入"} {
		w := newWalk(t)
		w.form(emailPage(), StepEmail, "email")
		w.want(emailCodePage(option), StepUsePassword, "click", option)
	}
	r := testRules(t)
	for _, no := range []string{"Forgot password?", "忘记了密码？", "Reset password", "Continue with Google"} {
		if r.is("usePassword", no) && !r.is("notUsePassword", no) {
			t.Errorf("%q is not a way to sign in with the password", no)
		}
	}
}

// The code of the authenticator must never go into a page that asks for the
// one sent by email.
func TestEmailCodeIsLeftToTheUser(t *testing.T) {
	w := newWalk(t)
	w.form(emailPage(), StepEmail, "email")
	w.want(emailCodePage(""), StepEmailCode, "", "")
	w = newWalk(t)
	w.form(emailPage(), StepEmail, "email")
	w.want(emailCodePage("用密码登录"), StepUsePassword, "click", "用密码登录")
	w.form(passwordPage(), StepPassword, "password")
	w.want(emailCodePage(""), StepEmailCode, "", "")
}

func TestRefusedValues(t *testing.T) {
	w := newWalk(t)
	w.form(passwordPage(), StepPassword, "password")
	p := passwordPage()
	p.Alerts = []string{"电子邮件地址或密码不正确"}
	if a := w.want(p, StepFailed, "", ""); a.Fault != FaultPassword {
		t.Fatalf("%+v", a)
	}

	w = newWalk(t)
	w.f.passwordSent = true
	w.form(codePage(), StepCode, "code")
	p = codePage()
	p.Alerts = []string{"代码不正确"}
	w.form(p, StepCode, "code") // once more with the next code
	// That the page still says it is no answer to the new one, until it has worked
	// on that.
	w.want(p, StepWait, "", "")
	p.Busy = true
	w.want(p, StepWait, "", "")
	p.Busy = false
	if a := w.want(p, StepFailed, "", ""); a.Fault != FaultCode {
		t.Fatalf("%+v", a)
	}

	// What stands there from the start is not about the password.
	w = newWalk(t)
	p = passwordPage()
	p.Alerts = []string{"我们更新了使用条款"}
	w.form(p, StepPassword, "password")
	w.want(p, StepWait, "", "")
	p.Busy = true
	w.want(p, StepWait, "", "")
	p.Busy = false
	w.want(p, StepWait, "", "")
	p.Alerts = append(p.Alerts, "密码不正确")
	if a := w.want(p, StepFailed, "", ""); a.Fault != FaultPassword {
		t.Fatalf("%+v", a)
	}

	// Neither of these says anything about the account's own data.
	w = newWalk(t)
	p = emailPage()
	p.Alerts = []string{"Too many attempts, try again later"}
	if a := w.want(p, StepFailed, "", ""); a.Fault != "" {
		t.Fatalf("%+v", a)
	}
	w = newWalk(t)
	p = emailPage()
	p.Heads = []string{"Your account has been deactivated"}
	if a := w.want(p, StepFailed, "", ""); a.Fault != FaultBlocked {
		t.Fatalf("%+v", a)
	}

	w = newWalk(t)
	p = passwordPage()
	p.Fields[0].AC = "new-password"
	w.want(p, StepFailed, "", "")
}

func TestStaysOffOtherSites(t *testing.T) {
	w := newWalk(t)
	p := passwordPage()
	p.URL = "https://auth.openai.com.example.net/log-in/password"
	for range 20 {
		if a := w.next(p); a.Do != "" {
			t.Fatalf("acted on a foreign page: %+v", a)
		}
	}
	p.URL = "https://chatgpt.com/log-in/password"
	if a := w.next(p); a.Do != "" {
		t.Fatalf("filled a password outside the sign-in site: %+v", a)
	}
}

// A page that does not react must not be clicked over and over.
func TestGivesUpOnAStuckPage(t *testing.T) {
	w := newWalk(t)
	clicks, manual := 0, false
	for range 80 {
		a := w.next(emailCodePage("用密码登录"))
		if a.Do == "click" {
			clicks++
			w.f.Did(a, w.now)
		}
		manual = manual || a.Step == StepManual
	}
	if clicks > maxTries+1 || !manual {
		t.Fatalf("%d clicks, asked for help: %v", clicks, manual)
	}
	w = newWalk(t)
	fills := 0
	for range 120 {
		p := passwordPage()
		a := w.next(p)
		if a.Do == "fill" {
			fills++
			w.f.Did(a, w.now)
		}
	}
	if fills > maxTries {
		t.Fatalf("filled the password %d times", fills)
	}
}

func TestUnknownPageAsksForHelpLater(t *testing.T) {
	w := newWalk(t)
	p := Page{URL: auth + "/something-new", Text: "一个没见过的页面", Buttons: []Button{{Tag: "button", Text: "好"}}}
	if a := w.next(p); a.Step != StepWait {
		t.Fatalf("no patience: %+v", a)
	}
	w.now = w.now.Add(unknownWait)
	if a := w.next(p); a.Step != StepManual {
		t.Fatalf("no call for help: %+v", a)
	}
	w.form(emailPage(), StepEmail, "email") // and it goes on by itself
}

// OpenAI needed twenty seconds for a step over a slow connection. A second
// click in the meantime cancels the first one, and the page never moves.
func TestABusyPageIsLeftAlone(t *testing.T) {
	w := newWalk(t)
	w.f.Mail, w.f.MailFirst = true, true
	w.want(realPasswordPage(), StepUseMail, "click", "Log in with a one-time code")
	busy := realPasswordPage()
	busy.Busy = true
	for range 60 {
		if a := w.next(busy); a.Step != StepWait {
			t.Fatalf("after %s: %+v", w.now.Sub(w.f.lastAt), a)
		}
	}
	w.form(emailCodePage(""), StepMail, "mail")
	w.next(busy)
	w.now = w.now.Add(busyLimit)
	if a := w.next(busy); a.Step != StepManual {
		t.Fatalf("waits for ever: %+v", a)
	}
}

// A page in a language the wordings do not cover.
func TestAnyLanguage(t *testing.T) {
	password := Page{URL: auth + "/log-in/password", Text: "Geben Sie Ihr Passwort ein", Fields: []Field{{Type: "password", Name: "current-password", AC: "current-password webauthn"}},
		Buttons: []Button{{I: 0, Tag: "button", Type: "submit", Name: "intent", Value: "validate", Text: "Weiter"}, {I: 1, Tag: "a", Path: "/create-account", Text: "Registrieren"}, {I: 2, Tag: "button", Type: "submit", Name: "intent", Value: "passwordless_login_send_otp", Text: "Mit Einmalcode anmelden"}}}
	inbox := Page{URL: auth + "/email-verification", Text: "Posteingang", Fields: []Field{{Type: "text", Name: "code", AC: "one-time-code", Max: 6}},
		Buttons: []Button{{I: 0, Tag: "button", Type: "submit", Name: "intent", Value: "validate", Text: "Weiter"}, {I: 1, Tag: "button", Type: "submit", Name: "intent", Value: "resend", Text: "Erneut senden"}, {I: 2, Tag: "a", Path: "/log-in/password", Text: "Mit Passwort fortfahren"}}}
	app := Page{URL: auth + "/mfa-challenge/x", Text: "App", Fields: inbox.Fields, Buttons: inbox.Buttons[:1]}
	form := func(w *walk, p Page, step, secret string) {
		t.Helper()
		w.want(p, step, "fill", secret)
		p.Fields = []Field{p.Fields[0]}
		p.Fields[0].Filled = true
		w.want(p, step, "click", "Weiter")
	}
	w := newWalk(t)
	form(w, password, StepPassword, "password")
	form(w, app, StepCode, "code")

	w = newWalk(t)
	w.want(inbox, StepUsePassword, "click", "Mit Passwort fortfahren")

	w = newWalk(t)
	w.f.Mail, w.f.Mailbox = true, true
	form(w, password, StepPassword, "password")
	wrong := password
	wrong.Alerts = []string{"Falsche E-Mail-Adresse oder falsches Passwort"}
	w.want(wrong, StepUseMail, "click", "Mit Einmalcode anmelden")
	form(w, inbox, StepMail, "mail")
	form(w, app, StepCode, "code")

	w = newWalk(t)
	form(w, password, StepPassword, "password")
	w.want(wrong, StepFailed, "", "")
}

// The real password page offers the code by email as a second submit button.
func realPasswordPage() Page {
	p := passwordPage()
	p.Text = "Enter your password Email address Password Forgot password? Continue Don't have an account? Sign up OR Log in with a one-time code"
	p.Fields[0].AC = "current-password webauthn"
	p.Buttons = []Button{{I: 0, Tag: "a", Text: "Edit", Form: 0}, {I: 1, Tag: "button", Type: "button", Text: "Show password", Form: 0}, {I: 2, Tag: "a", Text: "Forgot password?", Form: 0},
		{I: 3, Tag: "button", Type: "submit", Text: "继续", Form: 0}, {I: 4, Tag: "a", Text: "Sign up", Form: 0}, {I: 5, Tag: "button", Type: "submit", Text: "Log in with a one-time code", Form: 0}}
	return p
}

func TestMailIsTheWayOut(t *testing.T) {
	w := newWalk(t) // a working password comes first
	w.f.Mail, w.f.Mailbox = true, true
	w.form(emailPage(), StepEmail, "email")
	w.form(realPasswordPage(), StepPassword, "password")
	w.form(codePage(), StepCode, "code")

	w = newWalk(t) // a wrong password
	w.f.Mail, w.f.Mailbox = true, true
	w.form(realPasswordPage(), StepPassword, "password")
	p := realPasswordPage()
	p.Alerts = []string{"Incorrect email address or password"}
	w.want(p, StepUseMail, "click", "Log in with a one-time code")
	if !w.f.PasswordRefused {
		t.Fatal("nobody would learn that the password is wrong")
	}
	w.form(emailCodePage(""), StepMail, "mail")
	w.form(codePage(), StepCode, "code")

	w = newWalk(t) // no way to use the password
	w.f.Mail, w.f.Mailbox = true, true
	w.form(emailPage(), StepEmail, "email")
	w.form(emailCodePage(""), StepMail, "mail")
	w.form(codePage(), StepCode, "code")

	w = newWalk(t) // the password is offered, so it is used
	w.f.Mail, w.f.Mailbox = true, true
	w.want(emailCodePage("使用密码登录"), StepUsePassword, "click", "使用密码登录")

	w = newWalk(t) // asked for after the password as well
	w.f.Mail, w.f.Mailbox = true, true
	w.form(realPasswordPage(), StepPassword, "password")
	w.form(emailCodePage(""), StepMail, "mail")

	w = newWalk(t) // mail on purpose
	w.f.Mail, w.f.MailFirst = true, true
	w.want(realPasswordPage(), StepUseMail, "click", "Log in with a one-time code")
	w.form(emailCodePage("使用密码登录"), StepMail, "mail")
	w.form(codePage(), StepCode, "code")
}

func TestWordingsForTheMailCode(t *testing.T) {
	r := testRules(t)
	for _, yes := range []string{"Log in with a one-time code", "Continue with email code", "使用一次性验证码登录", "使用一次性代码登录", "使用一次性验证码登录", "用邮箱验证码登录", "验证码登录"} {
		if !r.is("useCode", yes) {
			t.Errorf("missed %q", yes)
		}
	}
	for _, no := range []string{"Can’t find the code?", "Resend email", "重新发送电子邮件", "找不到验证码？", "Continue", "Log in with a password", "使用密码登录"} {
		if r.is("useCode", no) {
			t.Errorf("took %q for the mail code", no)
		}
	}
}

func TestRulesAreCheckedAsAWhole(t *testing.T) {
	var all map[string]any
	if err := json.Unmarshal(BuiltinRules(), &all); err != nil {
		t.Fatal(err)
	}
	with := func(name string, value any) []byte {
		m := maps.Clone(all)
		m[name] = value
		raw, _ := json.Marshal(m)
		return raw
	}
	if _, err := ParseRules(BuiltinRules()); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{
		"no json": []byte("<html>"), "missing": with("submit", " "), "broken": with("submit", "("), "matches anything": with("never", "a*"),
		"too long": with("submit", strings.Repeat("a", maxRules)), "a list": with("submit", []string{"a"}),
		"press without a page": with("press", []map[string]string{{"press": "ok"}}), "press anywhere": with("press", []map[string]string{{"page": "a*", "press": "ok"}}), "press as text": with("press", "ok"),
	} {
		if _, err := ParseRules(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if !RulesOr(raw).is("submit", "Continue") {
			t.Errorf("%s: no fallback", name)
		}
	}
	if r := RulesOr(with("submit", "^weiter$")); !r.is("submit", "Weiter") || r.is("submit", "Continue") {
		t.Error("new rules are not used")
	}
	delete(all, "press")
	if r := RulesOr(with("submit", "^weiter$")); !r.is("submit", "Weiter") || len(r.more) != 0 {
		t.Error("press is not optional")
	}
}

// Pages between the steps must not need anybody.
func TestNoticesAreClickedAway(t *testing.T) {
	button := func(texts ...string) (out []Button) {
		for i, s := range texts {
			out = append(out, Button{I: i, Tag: "button", Type: "button", Text: s, Form: -1})
		}
		return out
	}
	w := newWalk(t)
	w.f.passwordSent = true
	w.want(Page{URL: auth + "/news", Text: "What is new", Buttons: button("Continue")}, StepNext, "click", "Continue")
	w.want(Page{URL: auth + "/more-news", Text: "More of it", Buttons: button("继续", "取消")}, StepNext, "click", "继续")
	w.want(Page{URL: auth + "/error", Text: "Oops, an error occurred!", Buttons: button("Try again", "Help")}, StepNext, "click", "Try again")
	w.want(Page{URL: auth + "/workspace", Text: "Choose a workspace", Buttons: button("Acme Inc.", "Personal account")}, StepNext, "click", "Personal account")

	// Not where somebody has to decide, or where nothing says what it does.
	for name, p := range map[string]Page{
		"two ways":     {URL: auth + "/a", Buttons: button("Continue", "Next")},
		"another way":  {URL: auth + "/b", Buttons: button("Continue with Google")},
		"terms of use": {URL: auth + "/c", Text: "We changed our terms", Buttons: button("I agree")},
		"a question":   {URL: auth + "/d", Fields: []Field{{Type: "text", Name: "birthday"}}, Buttons: button("Continue")},
		"disabled":     {URL: auth + "/e", Buttons: []Button{{Tag: "button", Text: "Continue", Disabled: true}}},
	} {
		w := newWalk(t)
		for range 20 {
			if a := w.next(p); a.Do != "" {
				t.Errorf("%s: pressed %q", name, a.Button.Text)
			}
		}
	}

	// A notice that does not go away is worth a fresh start.
	w = newWalk(t)
	p := Page{URL: auth + "/news", Buttons: button("Continue")}
	for range 200 {
		a := w.next(p)
		if a.Do != "" {
			w.f.Did(a, w.now)
		}
		if a.Step == StepManual {
			if !a.Stuck {
				t.Fatalf("%+v", a)
			}
			return
		}
	}
	t.Fatal("presses for ever")
}

// Only what was filled in from here is sent.
func TestSomebodyElseHasFilledItIn(t *testing.T) {
	w := newWalk(t)
	p := passwordPage()
	p.Fields[0].Filled = true
	w.want(p, StepPassword, "fill", "password")
	w.want(p, StepPassword, "click", "继续")
	p.Born = 2 // the same page anew
	w.f.Next(p, w.now)
	w.now = w.now.Add(stuckAfter)
	w.want(p, StepPassword, "fill", "password")
}

// play walks through pages like a person's browser: after each thing that was sent
// comes another page. It returns what was done, in order.
func play(w *walk, page func(a Action) Page, limit time.Duration) (done []string, last Action) {
	p := page(Action{})
	for end := w.now.Add(limit); w.now.Before(end); {
		w.now = w.now.Add(lookEvery)
		last = w.f.Next(p, w.now)
		switch {
		case last.Step == StepManual || last.Step == StepFailed:
			return done, last
		case last.Do != "":
			w.f.Did(last, w.now)
			done = append(done, last.Do+" "+last.Secret)
			p = page(last)
		}
	}
	return done, last
}

func count(list []string, what string) (n int) {
	for _, s := range list {
		if s == what {
			n++
		}
	}
	return n
}

// A page whose scripts take over late empties what was filled in before. Nobody has
// refused it, it was never sent.
func TestAFieldThatIsEmptiedWasNotRefused(t *testing.T) {
	w := newWalk(t)
	started, at := w.now, emailPage
	done, last := play(w, func(a Action) Page {
		if a.Do == "click" {
			at = passwordPage
		}
		p := at()
		p.Fields[0].Filled = a.Do == "fill" && w.now.Sub(started) > 6*time.Second
		return p
	}, 20*time.Second)
	if count(done, "click email") != 1 || count(done, "click password") != 1 || last.Step == StepManual {
		t.Fatal(done, last.Note)
	}
}

// A button that is pressed too early loads the page once more.
func TestAPageThatLoadsAgainGetsMoreTime(t *testing.T) {
	w := newWalk(t)
	born, came := 1.0, w.now
	at := emailPage
	done, last := play(w, func(a Action) Page {
		if a.Do == "click" && a.Secret == "email" {
			if w.now.Sub(came) > 6*time.Second {
				at = passwordPage
			}
			born, came = born+1, w.now
		}
		p := at()
		p.Born, p.Fields[0].Filled = born, a.Do == "fill"
		return p
	}, 25*time.Second)
	if count(done, "click password") != 1 || last.Step == StepManual {
		t.Fatal(done, last.Note)
	}
}

// OpenAI takes the password and then shows the first page again, without a word. The
// same sign-in does not get any further, another one may.
func TestBackAtTheStart(t *testing.T) {
	w := newWalk(t)
	full := false
	at := emailPage
	done, last := play(w, func(a Action) Page {
		if full = a.Do == "fill"; a.Do == "click" {
			at = map[string]func() Page{"email": passwordPage, "password": emailPage}[a.Secret]
		}
		p := at()
		p.Fields[0].Filled = full
		return p
	}, 2*time.Minute)
	if last.Step != StepManual || !last.Stuck || count(done, "click password") != 1 {
		t.Fatal(done, last.Note, last.Stuck)
	}
}

// Only the first page gets more time, not another one that shows the address.
func TestACodePageWithTheAddressIsNotHeldUp(t *testing.T) {
	w := newWalk(t)
	w.form(emailPage(), StepEmail, "email")
	p := emailCodePage("使用密码登录")
	p.Fields = append(p.Fields, emailPage().Fields[0])
	came := w.now
	for w.now.Sub(came) < 2400*time.Millisecond {
		w.now = w.now.Add(lookEvery)
		if a := w.f.Next(p, w.now); a.Step == StepUsePassword {
			return
		}
	}
	t.Fatal("held up")
}
