package signin

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin/practice"
	"github.com/ninjaz0/oliver-helper-accts/internal/testutil/browser"
)

// practise runs one sign-in on the practice site. It returns what came of it,
// and the steps that the person in front of the window saw.
func practise(t *testing.T, c *browser.Chromium, scene string, mail bool) (*practice.Site, string, []string, []string, error) {
	t.Helper()
	site, err := practice.Start(scene, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(site.Close)
	// OpenAI sends the browser back to this address.
	arrived := make(chan string, 1)
	back := http.NewServeMux()
	back.HandleFunc("/auth/callback", func(w http.ResponseWriter, r *http.Request) { arrived <- r.URL.Query().Get("code") })
	srv := &http.Server{Handler: back}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	redirect := "http://" + l.Addr().String() + "/auth/callback"

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	var steps, notes, asked []string
	link := site.URL + "/oauth/authorize?state=s&redirect_uri=" + url.QueryEscape(redirect)
	window := c.Open(t, link)
	g := &Guide{Window: window, Again: func() { _ = window.Go(ctx, link) }, Rules: RulesOr(nil).On(site.URL), Email: practice.Email, Mail: mail, Mailbox: mail,
		MailCode: func(context.Context, MailAsk) (string, time.Duration, error) { return site.Mail(), 0, nil },
		Secret: func(_ context.Context, field string) (string, time.Duration, error) {
			asked = append(asked, field)
			switch field {
			case "password":
				return practice.Password, 0, nil
			case "code":
				code, left := practice.Code(time.Now())
				return code, left, nil
			}
			return "", 0, errors.New("unknown field")
		},
		Say: func(s Status) {
			steps = append(steps, s.Step)
			if s.Show != ShowCover {
				steps = append(steps, "["+s.Show+"]")
			}
		},
		Log: func(s string) { notes = append(notes, s) }}
	ended := make(chan error, 1)
	go func() { ended <- g.Run(ctx) }()
	select {
	case code := <-arrived:
		cancel()
		<-ended
		return site, code, steps, notes, nil
	case err := <-ended:
		return site, "", steps, notes, err
	}
}

func TestGuideInARealBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	t.Parallel()
	c := browser.Start(t)
	for scene, want := range map[string]struct {
		mail  bool
		steps []string // in this order
		never string
	}{
		"":                                {false, []string{StepEmail, StepUsePassword, StepPassword, StepCode, StepConsent}, "mail"},
		"password-first,en":               {false, []string{StepEmail, StepPassword, StepCode, StepConsent}, "mail"},
		"disabled,split,choose":           {false, []string{StepEmail, StepUsePassword, StepPassword, StepChoose, StepCode, StepConsent}, "mail"},
		"skip,en":                         {false, []string{StepCode, StepSkip, StepConsent}, "mail"},
		"code-once-wrong":                 {false, []string{StepCode, "等下一个两步码", StepCode, StepConsent}, "mail"},
		"human,self":                      {false, []string{StepCheck, StepEmail, StepConsent}, "mail"},
		"human,self,long":                 {false, []string{StepCheck, "[check]", StepHuman, StepEmail, StepConsent}, "mail"},
		"beside,self":                     {false, []string{StepPassword, StepCode, StepConsent}, "mail"},
		"beside,self,long":                {false, []string{StepPassword, "[check]", StepPassword, StepCode, StepConsent}, "mail"},
		"late-box,self":                   {false, []string{StepPassword, StepHuman, "[check]", StepPassword, StepCode, StepConsent}, "mail"},
		"strange,self":                    {false, []string{StepCode, "需要你帮一下", StepConsent}, "mail"},
		"notice":                          {false, []string{StepCode, StepNext, StepConsent}, "mail"},
		"error-once,en":                   {false, []string{StepCode, StepNext, StepConsent}, "mail"},
		"dead":                            {false, []string{"正在重新打开登录页", StepEmail, StepConsent}, "mail"},
		"keys":                            {false, []string{StepPassword, StepCode, StepConsent}, "mail"},
		"password-first,asks":             {false, []string{StepEmail, StepPassword, StepCode, StepConsent}, "mail"},
		"late":                            {false, []string{StepEmail, StepUsePassword, StepPassword, StepCode, StepConsent}, "mail"},
		"dropped":                         {false, []string{StepPassword, "正在重新打开登录页", StepEmail, StepPassword, StepCode, StepConsent}, "mail"},
		"slow":                            {false, []string{StepEmail, StepUsePassword, StepPassword, StepCode, StepConsent}, "mail"},
		"mailbox,refuse-password":         {true, []string{StepPassword, StepUseMail, StepMail, StepCode, StepConsent}, ""},
		"mailbox,no-password":             {true, []string{StepEmail, StepMail, StepCode, StepConsent}, "password"},
		"mailbox,no-password,mail-expire": {true, []string{StepMail, StepResend, StepMail, StepCode, StepConsent}, "password"},
	} {
		t.Run(scene, func(t *testing.T) {
			t.Parallel()
			site, code, steps, notes, err := practise(t, c, scene, want.mail)
			if err != nil || code != "practice-code" {
				t.Fatal(err, steps, notes)
			}
			at := 0
			for _, s := range want.steps {
				i := slices.Index(steps[at:], s)
				if i < 0 {
					t.Fatalf("no %q after %d in %q", s, at, steps)
				}
				at += i + 1
			}
			if (scene == "human,self" || scene == "beside,self") && (slices.Contains(steps, StepHuman) || slices.Contains(steps, "[check]")) {
				t.Fatal("asked for help with a check that passed by itself")
			}
			if n := site.Tries("password"); n > 1 && !strings.Contains(scene, "refuse") && scene != "dropped" {
				t.Fatal("sent the password", n, "times")
			}
			if want.never != "" && site.Tries(want.never) != 0 {
				t.Fatal("sent", want.never)
			}
			for _, n := range notes {
				if strings.Contains(n, "example.test") || strings.Contains(n, practice.Password) {
					t.Fatal("the log names the account", n)
				}
			}
		})
	}
}

func TestGuideGivesUp(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	t.Parallel()
	c := browser.Start(t)
	for scene, fault := range map[string]string{"refuse-password": FaultPassword, "refuse-code": FaultCode, "no-password": FaultMail, "mail-after": FaultMail} {
		t.Run(scene, func(t *testing.T) {
			t.Parallel()
			site, _, steps, _, err := practise(t, c, scene, false)
			var no *Refused
			if !errors.As(err, &no) || no.Fault != fault || no.Note == "" {
				t.Fatal(err, steps)
			}
			// A refused password must not lock the account.
			if n := site.Tries("password"); n > 1 {
				t.Fatal("tried the password", n, "times")
			}
			if n := site.Tries("code"); n > maxTries {
				t.Fatal("tried a code", n, "times")
			}
		})
	}
}

// deaf is a window that never loads anything.
type deaf struct{}

func (deaf) Eval(context.Context, string) (string, string, error) {
	return "", "", errors.New("no page")
}

func TestGuideTrustsOnlyTheWindow(t *testing.T) {
	t.Parallel()
	g := &Guide{Window: deaf{}, Rules: RulesOr(nil), Say: func(Status) {}}
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	if err := g.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	// A page that claims to be OpenAI's is not believed.
	liar := liar{}
	g = &Guide{Window: &liar, Rules: RulesOr(nil), Email: "a@example.test", Say: func(Status) {}}
	ctx, cancel = context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if err := g.Run(ctx); !errors.Is(err, context.DeadlineExceeded) || liar.filled {
		t.Fatal(err, liar.filled)
	}
}

type liar struct{ filled bool }

func (l *liar) Eval(_ context.Context, script string) (string, string, error) {
	if strings.Contains(script, `"do":"fill"`) {
		l.filled = true
	}
	page, _ := json.Marshal(emailPage())
	return string(page), "https://evil.example", nil
}

// scripted shows one page after the other, without a browser.
type scripted struct{ page Page }

func (s *scripted) Eval(context.Context, string) (string, string, error) {
	raw, err := json.Marshal(s.page)
	return string(raw), s.page.origin(), err
}

// screen plays pages against a guide by a clock of its own, one look after the
// other as in Run.
type screen struct {
	t      *testing.T
	g      *Guide
	page   Page
	broken bool // the page cannot be read
	now    time.Time
	said   Status
	shows  []Status
	acts   []string
	no     string // why the page does not do what it is told
	opened int
	secret func(field string) (string, time.Duration, error)
	mail   func(MailAsk) (string, time.Duration, error)
	log    []string
}

func newScreen(t *testing.T) *screen {
	w := &screen{t: t, now: time.Unix(1000, 0)}
	w.secret = func(string) (string, time.Duration, error) { return "secret", time.Minute, nil }
	w.mail = func(MailAsk) (string, time.Duration, error) { return "", 0, nil }
	w.g = &Guide{Window: w, Rules: RulesOr(nil), Email: "a@example.test", clock: func() time.Time { return w.now },
		Say:      func(s Status) { w.said = s; w.shows = append(w.shows, s) },
		Secret:   func(_ context.Context, field string) (string, time.Duration, error) { return w.secret(field) },
		MailCode: func(_ context.Context, ask MailAsk) (string, time.Duration, error) { return w.mail(ask) },
		Again:    func() { w.opened++ },
		Log:      func(s string) { w.log = append(w.log, s) }}
	w.g.begin()
	return w
}

func (w *screen) Eval(_ context.Context, script string) (string, string, error) {
	if w.broken {
		return "", "", errors.New("no page")
	}
	cmd := script[strings.LastIndex(script, "(")+1 : len(script)-1]
	var in struct{ Do, Name, Text, Value string }
	if json.Unmarshal([]byte(cmd), &in) == nil && in.Do != "look" {
		if w.no != "" {
			return `{"ok":false,"why":"` + w.no + `"}`, w.page.origin(), nil
		}
		w.acts = append(w.acts, in.Do+" "+in.Name+in.Text)
		return `{"ok":true}`, w.page.origin(), nil
	}
	raw, err := json.Marshal(w.page)
	return string(raw), w.page.origin(), err
}

// pass lets time go by on a page.
func (w *screen) pass(p Page, d time.Duration) error {
	w.t.Helper()
	w.page = p
	for end := w.now.Add(d); w.now.Before(end); {
		w.now = w.now.Add(lookEvery)
		if err := w.g.turn(w.t.Context()); err != nil {
			return err
		}
	}
	return nil
}

// within says when a page shows something other than what it does now.
func (w *screen) within(p Page, limit time.Duration, show string) time.Duration {
	w.t.Helper()
	w.page = p
	for from := w.now; w.now.Sub(from) < limit; {
		if err := w.pass(p, lookEvery); err != nil {
			w.t.Fatal(err)
		}
		if w.said.Show == show {
			return w.now.Sub(from)
		}
	}
	w.t.Fatalf("after %s still %+v, want %q", limit, w.said, show)
	return 0
}

func (w *screen) stays(p Page, d time.Duration, show string) {
	w.t.Helper()
	n := len(w.shows)
	if err := w.pass(p, d); err != nil {
		w.t.Fatal(err)
	}
	for _, s := range append(w.shows[n:], w.said) {
		if s.Show != show {
			w.t.Fatalf("%+v, want %q all the time", s, show)
		}
	}
}

const site = "https://auth.openai.com"

// checkPage is nothing but a check, filled a form that is ready to be sent.
func checkPage() Page {
	return Page{URL: site + "/log-in", Title: "Just a moment...", State: "complete", Check: true, Open: true, Box: true}
}

func filled(p Page) Page {
	p.Fields = slices.Clone(p.Fields)
	for i := range p.Fields {
		p.Fields[i].Filled = true
	}
	return p
}

func beside(p Page, box bool) Page {
	p.Check, p.Open, p.Box = true, true, box
	return p
}

// The page stays covered, but never when a person has something to do on it.
func TestWhatTheWindowShows(t *testing.T) {
	w := newScreen(t)
	if d := w.within(checkPage(), 20*time.Second, ShowCheck); d < 6*time.Second || d > 9*time.Second || w.said.Note != checkNote || w.said.Ask {
		t.Fatal(d, w.said)
	}
	w.stays(checkPage(), 15*time.Second, ShowCheck)
	if !w.said.Ask {
		t.Fatal("does not come forward", w.said)
	}
	w.within(passwordPage(), 2*time.Second, ShowCover)

	// The person has seen one before, so the next one shows at once.
	if d := w.within(checkPage(), 5*time.Second, ShowCheck); d > 3*time.Second {
		t.Fatal(d)
	}
	// It is taking long: there are other ways.
	w.within(checkPage(), 70*time.Second, ShowPage)

	// Beside a form it gets the same time, unless its box appears late.
	w = newScreen(t)
	w.stays(beside(filled(passwordPage()), true), 5*time.Second, ShowCover)
	w.within(beside(filled(passwordPage()), true), 5*time.Second, ShowCheck)
	w = newScreen(t)
	w.stays(beside(filled(passwordPage()), false), 4*time.Second, ShowCover)
	if d := w.within(beside(filled(passwordPage()), true), 5*time.Second, ShowCheck); d > time.Second || !w.said.Ask {
		t.Fatal(d, w.said)
	}

	// Nobody can fill in a page behind the cover.
	w = newScreen(t)
	strange := Page{URL: site + "/other", State: "complete", Text: "?", Fields: []Field{{Type: "text", Name: "pet"}}}
	w.within(strange, 20*time.Second, ShowPage)
	w.within(passwordPage(), 3*time.Second, ShowCover)
}

// However a page fails to go on, somebody gets to see it.
func TestNoPageStaysCoveredForGood(t *testing.T) {
	grey := filled(passwordPage())
	grey.Buttons = slices.Clone(grey.Buttons)
	for i := range grey.Buttons {
		grey.Buttons[i].Disabled = true
	}
	busy := passwordPage()
	busy.Busy = true
	for name, c := range map[string]struct {
		page Page
		show string
	}{
		"a button that stays grey": {grey, ShowPage},
		"busy from the start":      {busy, ShowPage},
		"loading for ever":         {Page{URL: site + "/log-in", State: "loading", Buttons: []Button{{Tag: "button", Text: "?"}}}, ShowPage},
		"a check while loading":    {Page{URL: site + "/log-in", State: "loading", Check: true}, ShowCheck},
		"a busy check":             {Page{URL: site + "/log-in", State: "complete", Check: true, Busy: true}, ShowCheck},
	} {
		w := newScreen(t)
		w.within(c.page, 35*time.Second, c.show)
		if w.said.Note == "" {
			t.Fatal(name, w.said)
		}
	}
	// Blank pages have nothing to fill in. After two more tries it says so.
	w := newScreen(t)
	w.within(Page{URL: site + "/log-in", State: "complete"}, 80*time.Second, ShowError)
	if w.opened != maxRestarts {
		t.Fatal(w.opened)
	}
	// This network is not wanted here, and there is no box to click.
	w = newScreen(t)
	w.within(Page{URL: site + "/log-in", State: "complete", Title: "Attention Required! | Cloudflare", Heads: []string{"Sorry, you have been blocked"}}, 5*time.Second, ShowError)
}

// Nothing may get in the way of a person who is passing a check.
func TestACheckIsLeftAlone(t *testing.T) {
	w := newScreen(t)
	bare := Page{URL: site + "/log-in", State: "loading", Check: true, Open: true}
	w.within(bare, 10*time.Second, ShowCheck)
	w.stays(bare, 40*time.Second, ShowCheck)
	if w.opened != 0 {
		t.Fatal("opened the page again under the person's hands")
	}

	// One look that fails says nothing about the check.
	w = newScreen(t)
	open := beside(filled(passwordPage()), true)
	w.within(open, 10*time.Second, ShowCheck)
	w.acts = nil
	w.broken = true
	w.stays(open, 5*time.Second, ShowCheck)
	w.broken = false
	w.stays(open, 5*time.Second, ShowCheck)
	if len(w.acts) != 0 {
		t.Fatal("went on by itself", w.acts)
	}

	// It comes forward once, whatever is filled in meanwhile.
	w = newScreen(t)
	n, asked := 0, false
	for i := range 60 {
		p := beside(passwordPage(), i%2 == 0)
		if err := w.pass(p, lookEvery); err != nil {
			t.Fatal(err)
		}
		if w.said.Ask && !asked {
			n++
		}
		asked = w.said.Ask
	}
	if n != 1 {
		t.Fatal("came forward", n, "times")
	}
}

// While it waits for the next code of the authenticator, a check can appear.
func TestWaitingForACodeSeesTheCheck(t *testing.T) {
	w := newScreen(t)
	w.secret = func(string) (string, time.Duration, error) { return "123456", 3 * time.Second, nil }
	at := codePage()
	w.g.flow.passwordSent = true
	w.stays(at, 2*time.Second, ShowCover)
	if w.said.Step != "等下一个两步码" {
		t.Fatal(w.said)
	}
	w.g.wait = w.now.Add(29 * time.Second)
	w.within(beside(at, true), 9*time.Second, ShowCheck)
	// And the person can start again at any time.
	w.g.Retry()
	if err := w.pass(at, lookEvery); err != nil || w.opened != 1 || !w.g.wait.IsZero() {
		t.Fatal(err, w.opened)
	}
}

// A complaint about the check is not one about the password.
func TestACheckNeverBlamesThePassword(t *testing.T) {
	w := newScreen(t)
	w.g.flow.passwordSent, w.g.flow.lastKey, w.g.flow.lastAt = true, StepPassword, w.now
	p := beside(filled(passwordPage()), true)
	p.Alerts = []string{"请先完成验证"}
	if err := w.pass(p, 40*time.Second); err != nil {
		t.Fatal(err)
	}
	p.Check, p.Open, p.Box = false, false, false // passed, and the text still stands there
	w.acts = nil
	if err := w.pass(p, 5*time.Second); err != nil || !slices.Contains(w.acts, "fill current-password") {
		t.Fatal(err, w.acts)
	}
	p.Alerts = []string{"电子邮件地址或密码不正确"}
	var no *Refused
	if err := w.pass(p, 5*time.Second); !errors.As(err, &no) || no.Fault != FaultPassword {
		t.Fatal(err)
	}
	// Before it has passed, nothing is sent.
	w = newScreen(t)
	if err := w.pass(beside(filled(passwordPage()), true), 30*time.Second); err != nil || !slices.Equal(w.acts, []string{"fill current-password"}) {
		t.Fatal(err, w.acts)
	}
	// One that never shows a box may wait for just that.
	w = newScreen(t)
	p = beside(filled(passwordPage()), false)
	if err := w.pass(p, 12*time.Second); err != nil || !slices.Equal(w.acts, []string{"fill current-password", "click 继续"}) {
		t.Fatal(err, w.acts)
	}
	// Then the answer may be about the check, even if that has passed since.
	p.Alerts = []string{"验证失败"}
	p.Check, p.Open = false, false
	if err := w.pass(p, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

// Another try begins with nothing of the last one, except what could lock the
// account.
func TestAnotherTryStartsClean(t *testing.T) {
	w := newScreen(t)
	p := passwordPage()
	p.Born = 1
	w.g.Mail, w.g.flow.Mail = true, true
	if err := w.pass(p, 3*time.Second); err != nil || len(w.acts) == 0 {
		t.Fatal(err, w.acts)
	}
	w.g.mail, w.g.mailSeen = "111111", true
	tries := w.g.flow.fills["password"]
	w.g.restarts = maxRestarts
	w.g.Retry()
	w.acts = nil
	if err := w.pass(beside(p, true), 10*time.Second); err != nil || len(w.acts) != 0 {
		t.Fatal("works on the old page", err, w.acts)
	}
	if w.opened != 1 || w.g.restarts != 1 || w.g.mail != "" || w.g.flow.fills["password"] != tries || tries == 0 || !w.g.check.IsZero() {
		t.Fatal(w.opened, w.g.restarts, w.g.flow.fills)
	}
	p = emailPage()
	p.Born = 2
	if err := w.pass(p, 3*time.Second); err != nil || len(w.acts) == 0 {
		t.Fatal("does not go on", err)
	}
}

func mailPage() Page {
	p := emailCodePage("")
	p.Buttons = append(slices.Clone(p.Buttons), Button{I: 9, Tag: "button", Type: "button", Text: "重新发送电子邮件", Form: -1})
	return p
}

// The server says how long to wait. Nothing starts that time again.
func TestWaitingForAMailCode(t *testing.T) {
	w := newScreen(t)
	w.g.Mail, w.g.flow.Mail = true, true
	end := w.now.Add(10 * time.Minute)
	var asks []MailAsk
	code := ""
	w.mail = func(a MailAsk) (string, time.Duration, error) {
		asks = append(asks, a)
		c := code
		code = ""
		return c, end.Sub(w.now), nil
	}
	w.stays(mailPage(), 3*time.Minute, ShowCover)
	if w.said.Step != StepMailWait || time.UnixMilli(w.said.Until).Sub(end).Abs() > 2*time.Second || len(w.acts) != 0 {
		t.Fatalf("%+v %v", w.said, w.acts)
	}
	n := len(w.shows)
	w.stays(mailPage(), time.Minute, ShowCover)
	if len(w.shows) != n {
		t.Fatal("says the same again and again")
	}
	code = "222222"
	if err := w.pass(mailPage(), 5*time.Second); err != nil || !slices.Contains(w.acts, "fill code") {
		t.Fatal(err, w.acts)
	}
	if err := w.pass(filled(mailPage()), 3*time.Second); err != nil || w.acts[len(w.acts)-1] != "click 继续" {
		t.Fatal(err, w.acts)
	}
	// Too old: another one is sent, once, and what stands in the field is over.
	late := filled(mailPage())
	late.Alerts = []string{"验证码已过期"}
	w.acts, asks = nil, nil
	if err := w.pass(late, 20*time.Second); err != nil || !slices.Equal(w.acts, []string{"click 重新发送电子邮件"}) || asks[len(asks)-1].Resent != 1 {
		t.Fatal(err, w.acts, asks)
	}
	if w.said.Step != StepMailWait || time.UnixMilli(w.said.Until).Sub(end).Abs() > 2*time.Second {
		t.Fatalf("%+v", w.said)
	}
	// Time is up. The account is not to blame.
	var no *Refused
	if err := w.pass(filled(mailPage()), 10*time.Minute); !errors.As(err, &no) || no.Fault != FaultMail || w.now.Sub(end) > 5*time.Second || w.now.Before(end) {
		t.Fatal(err, w.now.Sub(end))
	}
}

// A page that has to be opened again sends another mail as well.
func TestReopenedPageSendsAnotherMail(t *testing.T) {
	w := newScreen(t)
	w.g.Mail, w.g.flow.Mail = true, true
	var last MailAsk
	w.mail = func(a MailAsk) (string, time.Duration, error) { last = a; return "", 0, nil }
	w.stays(mailPage(), 10*time.Second, ShowCover)
	if last.Resent != 0 {
		t.Fatal(last)
	}
	if err := w.pass(emailPage(), 5*time.Second); err != nil {
		t.Fatal(err)
	}
	w.stays(mailPage(), 10*time.Second, ShowCover)
	if last.Resent != 1 {
		t.Fatal(last)
	}
	// A server that does not say how long gets two minutes.
	var no *Refused
	if err := w.pass(mailPage(), 3*time.Minute); !errors.As(err, &no) {
		t.Fatal(err)
	}
}

func TestLogNamesNobody(t *testing.T) {
	w := newScreen(t)
	p := Page{URL: site + "/workspace", State: "complete", Text: "choose a workspace", Buttons: []Button{{Tag: "button", Text: "Personal owner@example.test"}}}
	if err := w.pass(p, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(w.log) == 0 || strings.Contains(strings.Join(w.log, " "), "owner") {
		t.Fatal(w.log)
	}
}

// A person who enters codes is no way around a wrong password: every try would
// send it once more. The server gives the customer another account instead.
func TestWrongPasswordWithoutAMailbox(t *testing.T) {
	for _, mailbox := range []bool{false, true} {
		w := newScreen(t)
		w.g.Mail, w.g.Mailbox = true, mailbox
		w.g.begin()
		w.g.flow.passwordSent = true
		p := realPasswordPage()
		p.Alerts = []string{"Incorrect email address or password"}
		var no *Refused
		err := w.pass(p, 5*time.Second)
		if refused := errors.As(err, &no) && no.Fault == FaultPassword; refused == mailbox || w.g.flow.PasswordRefused != mailbox {
			t.Fatal(mailbox, err, w.acts)
		}
	}
}

// What page.js makes of a page, in a real browser.
func TestLookingAtAPage(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	t.Parallel()
	c := browser.Start(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><body>" + r.URL.Query().Get("body")))
	}))
	t.Cleanup(srv.Close)
	guide := func(body string) *Guide {
		g := &Guide{Window: c.Open(t, srv.URL+"/?body="+url.QueryEscape(body)), Rules: RulesOr(nil).On(srv.URL)}
		for range 50 {
			if p, err := g.look(t.Context()); err == nil && p.State == "complete" {
				return g
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("the page does not load")
		return nil
	}
	check := func(style, answer string) string {
		return `<form><input type=password name=p></form><div style="overflow:hidden;` + style + `"><input type=hidden name=cf-turnstile-response value="` + answer + `"></div>`
	}
	for body, want := range map[string][2]bool{ // open, box
		check("height:65px;width:300px", ""):     {true, true},
		check("height:0;width:300px", ""):        {true, false},
		check("height:65px;width:20px", ""):      {true, false},
		check("display:none", ""):                {true, false},
		check("height:65px;width:300px", "done"): {false, false},
		"<p>nothing</p>":                         {false, false},
	} {
		if p, err := guide(body).look(t.Context()); err != nil || p.Open != want[0] || p.Box != want[1] {
			t.Errorf("%s: %v open %v box %v", body, err, p.Open, p.Box)
		}
	}

	// A key that was pressed after a value was filled in.
	digits := strings.Repeat(`<input name=d maxlength=1>`, 6)
	for body, value := range map[string]string{`<input type=password name=d>`: "se cret-1", `<input name=d>`: "123456", digits: "123456"} {
		g := guide("<form onsubmit='return false'>" + body + "<button>Go</button></form>")
		p, err := g.look(t.Context())
		if err != nil || len(p.Buttons) != 1 {
			t.Fatal(err, p)
		}
		at := map[string]any{"origin": p.origin(), "i": 0, "type": p.Fields[0].Type, "name": "d", "value": value, "do": "fill"}
		if ok, why := g.act(t.Context(), at); !ok {
			t.Fatal(body, why)
		}
		click := map[string]any{"do": "click", "origin": p.origin(), "i": 0, "text": "Go", "holds": at}
		if ok, why := g.act(t.Context(), click); !ok {
			t.Error(body, why)
		}
		if _, _, err = g.Window.Eval(t.Context(), `(() => { const e = Array.from(document.querySelectorAll('input')).at(-1); e.value += '7'; return ''; })()`); err != nil {
			t.Fatal(err)
		}
		if ok, why := g.act(t.Context(), click); ok || why != "typed" {
			t.Error(body, "sends what somebody has typed", ok, why)
		}
	}
}

// Somebody presses a key while the page is covered.
func TestKeysUnderTheCover(t *testing.T) {
	w := newScreen(t)
	w.stays(passwordPage(), 1300*time.Millisecond, ShowCover)
	at := filled(passwordPage())
	w.no = "typed"
	w.stays(at, 1300*time.Millisecond, ShowCover)
	w.no, w.acts = "", nil
	w.stays(at, 3*time.Second, ShowCover)
	if !slices.Equal(w.acts, []string{"fill current-password", "click 继续"}) || w.g.flow.fills["password"] != 1 {
		t.Fatal(w.acts, w.g.flow.fills)
	}

	// A page that changes the value itself does not keep it covered for good.
	w = newScreen(t)
	w.no = ""
	for range 60 {
		w.no = ""
		if w.g.flow.typed != "" && !w.g.flow.stale {
			w.no = "typed"
		}
		if err := w.pass(at, lookEvery); err != nil {
			t.Fatal(err)
		}
	}
	if w.said.Show != ShowPage {
		t.Fatal(w.said)
	}

	// Codes are used once, but this one was not used.
	w = newScreen(t)
	w.g.Mail, w.g.flow.Mail = true, true
	code := "222222"
	w.mail = func(MailAsk) (string, time.Duration, error) { c := code; code = ""; return c, time.Minute, nil }
	w.stays(mailPage(), 1900*time.Millisecond, ShowCover)
	w.no = "typed"
	w.stays(filled(mailPage()), 1300*time.Millisecond, ShowCover)
	w.no, w.acts = "", nil
	w.stays(filled(mailPage()), 3*time.Second, ShowCover)
	if !slices.Equal(w.acts, []string{"fill code", "click 继续"}) {
		t.Fatal(w.acts)
	}
}

// The cover does not hide that nothing happens.
func TestNothingComesOfIt(t *testing.T) {
	// The page does not take the code.
	w := newScreen(t)
	w.g.Mail, w.g.flow.Mail = true, true
	w.mail = func(MailAsk) (string, time.Duration, error) { return "222222", 10 * time.Minute, nil }
	w.no = "disabled"
	w.within(mailPage(), 35*time.Second, ShowPage)

	// This computer does not accept what OpenAI sends the browser back with.
	w = newScreen(t)
	back := Page{URL: "http://localhost:1455/auth/callback", State: "complete", Text: "State mismatch", Born: 7}
	w.stays(back, 25*time.Second, ShowCover)
	if w.said.Step != StepFinish {
		t.Fatal(w.said)
	}
	w.within(back, 10*time.Second, ShowError)
	w.g.Retry()
	w.stays(back, 10*time.Second, ShowCover)
	if w.opened != 1 {
		t.Fatal(w.opened)
	}

	// Without the login data, a check that wants a click still shows.
	w = newScreen(t)
	w.secret = func(string) (string, time.Duration, error) { return "", 0, errors.New("服务器没有回应") }
	w.within(passwordPage(), 40*time.Second, ShowError)
	w.within(beside(passwordPage(), true), 9*time.Second, ShowCheck)

	// Nobody takes away a page that somebody is looking at.
	w = newScreen(t)
	busy := passwordPage()
	busy.Busy = true
	w.within(busy, 35*time.Second, ShowPage)
	w.stays(busy, 100*time.Second, ShowPage)
	w = newScreen(t)
	w.within(checkPage(), 10*time.Second, ShowCheck)
	w.broken = true
	w.stays(checkPage(), 40*time.Second, ShowCheck)
	if w.opened != 0 {
		t.Fatal(w.opened)
	}
}

// The window goes on showing the old page until the new one is there, however
// often somebody starts again.
func TestTheOldPageStaysOver(t *testing.T) {
	w := newScreen(t)
	w.g.Leaving = 1
	w.g.Mail, w.g.flow.Mail = true, true
	w.mail = func(MailAsk) (string, time.Duration, error) { return "222222", time.Minute, nil }
	old := mailPage()
	old.Born = 1
	w.stays(old, 5*time.Second, ShowCover)
	for range 2 {
		w.g.Retry()
		w.stays(old, 5*time.Second, ShowCover)
	}
	if len(w.acts) != 0 || w.g.Showing() != 1 {
		t.Fatal(w.acts, w.g.Showing())
	}
	next := emailPage()
	next.Born = 2
	w.stays(next, 3*time.Second, ShowCover)
	if len(w.acts) == 0 || w.g.Showing() != 2 {
		t.Fatal(w.acts, w.g.Showing())
	}
}

// Another mail makes the codes of older ones useless, also one that somebody is
// just entering.
func TestAnotherMailOnlyWhenACodeWasTooOld(t *testing.T) {
	w := newScreen(t)
	w.g.Mail, w.g.flow.Mail = true, true
	code := ""
	w.mail = func(MailAsk) (string, time.Duration, error) { c := code; code = ""; return c, 10 * time.Minute, nil }
	late := filled(mailPage())
	late.Alerts = []string{"验证码已过期"}
	count := func(act string) (n int) {
		for _, a := range w.acts {
			if a == act {
				n++
			}
		}
		return n
	}
	w.stays(late, 2*time.Minute, ShowCover)
	if len(w.acts) != 0 {
		t.Fatal("before any code", w.acts)
	}
	for n := 1; n <= 2; n++ {
		code = "222222"
		p := late // sent, and the page still says the old thing
		if n == 1 {
			p = filled(mailPage())
		}
		w.stays(p, 8*time.Second, ShowCover)
		if count("click 继续") != n || count("click 重新发送电子邮件") != n-1 {
			t.Fatal(n, w.acts)
		}
		busy := late
		busy.Busy = true
		w.stays(busy, 2*time.Second, ShowCover)
		w.stays(late, 90*time.Second, ShowCover)
		if count("click 重新发送电子邮件") != n {
			t.Fatal(n, w.acts)
		}
	}
	// The third code is the last one, also after a new beginning.
	w.g.restart("", "")
	p := mailPage()
	p.Born = 5
	code = "333333"
	for n := count("fill code"); count("fill code") == n; {
		w.stays(p, lookEvery, ShowCover)
	}
	p = filled(p)
	w.stays(p, 3*time.Second, ShowCover)
	p.Alerts = []string{"代码不正确"}
	var no *Refused
	if err := w.pass(p, 5*time.Second); !errors.As(err, &no) || no.Fault != FaultMail || count("click 继续") != mailTries {
		t.Fatal(err, w.acts)
	}
}

// How often a mail is asked for has a limit of its own.
func TestNotTooManyMails(t *testing.T) {
	f := NewFlow(RulesOr(nil))
	f.Mail = true
	late := filled(mailPage())
	late.Alerts = []string{"验证码已过期"}
	now, n := time.Unix(1000, 0), 0
	for range 20 {
		now = now.Add(time.Second)
		f.mailOut, f.fills["mail"] = true, 0
		if a := f.Next(late, now); a.Step == StepResend {
			f.Did(a, now)
			n++
		}
	}
	if n != maxResends {
		t.Fatal(n)
	}
}

// While it waits for a mail, the page can show a check. And the server can say
// that the time is over, whatever the clock of this computer shows.
func TestWaitingForAMailEndsEarly(t *testing.T) {
	w := newScreen(t)
	w.g.Mail, w.g.flow.Mail = true, true
	left := 10 * time.Minute
	w.mail = func(MailAsk) (string, time.Duration, error) { return "", left, nil }
	w.stays(mailPage(), 20*time.Second, ShowCover)
	w.within(beside(mailPage(), true), 9*time.Second, ShowCheck)
	w.within(mailPage(), 2*time.Second, ShowCover)
	left = 0 // no answer yet
	w.stays(mailPage(), 20*time.Second, ShowCover)
	left = -time.Millisecond
	var no *Refused
	if err := w.pass(mailPage(), 5*time.Second); !errors.As(err, &no) || no.Fault != FaultMail {
		t.Fatal(err)
	}
}

// A hint that stood there before the password was sent is no answer, also if the
// page takes it away while it works and then shows it again.
func TestAHintThatComesBackIsNoAnswer(t *testing.T) {
	hint := passwordPage()
	hint.Alerts = []string{"密码区分大小写"}
	w := newScreen(t)
	w.stays(hint, 1300*time.Millisecond, ShowCover)
	hint = filled(hint)
	w.stays(hint, 1300*time.Millisecond, ShowCover)
	if len(w.acts) != 2 || !w.g.flow.passwordSent {
		t.Fatal(w.acts)
	}
	busy := filled(passwordPage())
	busy.Busy = true
	w.stays(busy, 3*time.Second, ShowCover)
	if err := w.pass(hint, 10*time.Second); err != nil {
		t.Fatal("blames the password", err)
	}
	// This one is an answer.
	hint.Alerts = append(hint.Alerts, "出了点差错")
	var no *Refused
	if err := w.pass(hint, 2*time.Second); !errors.As(err, &no) || no.Fault != FaultPassword {
		t.Fatal(err)
	}
}

// Once the page shows, what somebody types into it stays there, and so does the
// page.
func TestSomebodyFillsItInByHand(t *testing.T) {
	w := newScreen(t)
	grey := filled(passwordPage())
	grey.Buttons = slices.Clone(grey.Buttons)
	for i := range grey.Buttons {
		grey.Buttons[i].Disabled = true
	}
	w.within(grey, 35*time.Second, ShowPage)
	w.no, w.acts = "typed", nil // and the page is content with that
	w.stays(filled(passwordPage()), 10*time.Second, ShowPage)
	w.no = ""
	if w.g.flow.stale {
		t.Fatal("fills it in again")
	}
	w.within(codePage(), 3*time.Second, ShowCover) // sent by hand
	if err := w.pass(codePage(), 2*time.Second); err != nil || !slices.Contains(w.acts, "fill code") {
		t.Fatal(err, w.acts)
	}
}

func TestHiddenCheckPage(t *testing.T) {
	w := newScreen(t)
	w.g.Private = func() bool { return true }
	p := beside(filled(passwordPage()), true)
	p.Hole = Rect{X: 28, Y: 360, W: 455, H: 65}
	w.within(p, 12*time.Second, ShowCheck)
	if w.said.CheckOnly || w.said.Hole != p.Hole {
		t.Fatal("mixed form mistaken for whole-page check")
	}
	p.Fields = nil
	p.Text = "a@example.test"
	w.pass(p, time.Second)
	if w.said.CheckOnly {
		t.Fatal("email on check page")
	}
	p.Text = ""
	p.Sensitive = true
	w.pass(p, time.Second)
	if w.said.CheckOnly {
		t.Fatal("sensitive page")
	}
	p.Sensitive = false
	w.pass(p, time.Second)
	if !w.said.CheckOnly {
		t.Fatal("standalone check blocked")
	}
}

func TestHiddenCheckGeometryInBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	c := browser.Start(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><input id="pwd" type="password" readonly value="test-pass">
<div id="box" style="position:fixed;top:130px;left:22px;width:455px;height:65px;background:#eee">
<input type="hidden" name="cf-turnstile-response"></div>
<p id="owner"></p>`))
	}))
	defer srv.Close()
	tab := c.Open(t, srv.URL+"/")
	g := &Guide{Window: tab, Rules: RulesOr(nil), Private: func() bool { return true }}
	g.check = time.Now().Add(-checkHidden - time.Second)
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	for {
		p, err := g.look(ctx)
		if err == nil && p.State == "complete" && p.Check {
			if !p.Sensitive || p.Hole != (Rect{X: 22, Y: 130, W: 455, H: 65}) {
				t.Fatal("missing check or read-only field", p.Hole)
			}
			break
		}
		if ctx.Err() != nil {
			t.Fatal("page did not load", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	move := func(script string) Page {
		t.Helper()
		if _, _, err := tab.Eval(ctx, script+`;""`); err != nil {
			t.Fatal(err)
		}
		p, err := g.look(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	// A dormant first widget must not block the one a person can click.
	if p := move(`document.body.insertAdjacentHTML('afterbegin','<div style="height:0"><input type="hidden" name="cf-turnstile-response"></div>');document.getElementById("owner").textContent="a@example.test"`); p.Hole.W != 455 {
		t.Fatal("no visible check")
	}
	covered, _, err := tab.Eval(ctx, `(() => {
		window.getSelection().selectAllChildren(document.body);
		return String(getComputedStyle(document.getElementById('pwd')).visibility === 'hidden' &&
		  getComputedStyle(document.getElementById('owner')).visibility === 'hidden' &&
		  !window.getSelection().toString().includes('@') && document.elementFromPoint(100,150).id === 'box');
	})()`)
	if err != nil || covered != "true" {
		t.Fatal("form exposed or check blocked", err)
	}
	if p := move(`document.getElementById('box').style='position:absolute;top:2300px;left:22px;width:455px;height:65px;background:#eee'`); p.Hole.W != 455 {
		t.Fatal("off-screen check is unreachable")
	}
	if p := move(`window.scrollTo(0,0);document.getElementById('box').style.position='fixed';document.getElementById('box').style.top='130px';document.getElementById('pwd').style='position:fixed;top:140px;left:26px'`); p.Hole.W != 0 {
		t.Fatal("overlapping input")
	}
	if p := move(`document.getElementById('pwd').remove();document.getElementById('owner').textContent='x'.repeat(1800)+'a@example.test'`); !p.Sensitive {
		t.Fatal("email past the text preview")
	}
	if p := move(`document.getElementById('owner').remove()`); p.Sensitive || !p.Check {
		t.Fatal("standalone check")
	}
	if p := move(`document.body.innerHTML='<input type="text" readonly value="a@example.test">'`); p.Check || !p.Sensitive {
		t.Fatal("lost sensitivity when only the title identifies a check")
	}
}

func TestVisibleCheckIgnoresGeometry(t *testing.T) {
	w := newScreen(t)
	p := beside(filled(passwordPage()), true)
	p.Hole = Rect{X: 28, Y: 360, W: 455, H: 65}
	w.within(p, 12*time.Second, ShowCheck)
	if w.said.Hole != (Rect{}) || w.said.CheckOnly {
		t.Fatal("ordinary check should not resize the window")
	}
}

// The first page comes again after the password, whatever is tried.
func TestDroppedAgainAndAgain(t *testing.T) {
	w := newScreen(t)
	empty := emailPage
	born := 0.0
	page := func(p Page) Page { p.Born = born; return p }
	for range 2 {
		born++
		for _, p := range []Page{empty(), filled(empty()), passwordPage(), filled(passwordPage())} {
			if err := w.pass(page(p), 2*time.Second); err != nil {
				t.Fatal(err)
			}
		}
		if w.said.Show != ShowCover {
			t.Fatalf("asks too early: %+v", w.said)
		}
		if err := w.pass(page(empty()), 4*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if w.opened != 1 || count(w.acts, "click 继续") != 4 || w.said.Show != ShowPage || !strings.Contains(w.said.Note, "换一个网络") {
		t.Fatalf("opened %d times, %v, %+v", w.opened, w.acts, w.said)
	}
	for _, l := range w.log {
		if strings.Contains(l, "example.test") {
			t.Fatal("the log names the account", l)
		}
	}
}

// dropped signs in up to the first page that comes after the password.
func dropped(w *screen, born float64) {
	w.t.Helper()
	for _, p := range []Page{emailPage(), filled(emailPage()), passwordPage(), filled(passwordPage())} {
		p.Born = born
		if err := w.pass(p, 2*time.Second); err != nil {
			w.t.Fatal(err)
		}
	}
}

// However often a page offers another try, the password goes out twice at most.
func TestThePasswordIsSentTwiceAtMost(t *testing.T) {
	w := newScreen(t)
	dropped(w, 1)
	back := emailPage()
	back.Born = 1
	if err := w.pass(back, 4*time.Second); err != nil || w.opened != 1 {
		t.Fatal(err, w.opened)
	}
	dropped(w, 2)
	if w.g.flow.passwords != 2 {
		t.Fatal(w.acts)
	}
	// The same page offers a retry and keeps what stands in the field.
	p := filled(passwordPage())
	p.Born, p.Text = 2, "出错了"
	p.Buttons = append(p.Buttons, Button{I: 9, Tag: "button", Text: "重试", Form: -1})
	if err := w.pass(p, 2*time.Second); err != nil || w.acts[len(w.acts)-1] != "click 重试" {
		t.Fatal(err, w.acts)
	}
	p = filled(passwordPage())
	p.Born = 2
	if err := w.pass(p, time.Minute); err != nil {
		t.Fatal(err)
	}
	if w.acts[len(w.acts)-1] != "click 重试" || w.said.Show != ShowPage || w.opened != 1 {
		t.Fatalf("%v %+v, opened %d times", w.acts, w.said, w.opened)
	}
}

// A check on the first page is for the person. It is shown, and then goes on there.
func TestDroppedBesideACheck(t *testing.T) {
	w := newScreen(t)
	dropped(w, 1)
	p := beside(emailPage(), true)
	p.Born = 1
	w.within(p, checkHidden+6*time.Second, ShowCheck)
	p = beside(filled(emailPage()), true)
	p.Born = 1
	if err := w.pass(p, 5*time.Second); err != nil || w.opened != 0 {
		t.Fatal(err, "opened", w.opened, w.acts)
	}
	n := len(w.acts)
	p = filled(emailPage())
	p.Born = 1
	if err := w.pass(p, 5*time.Second); err != nil || w.opened != 0 || !slices.Contains(w.acts[n:], "click 继续") {
		t.Fatal(err, "opened", w.opened, w.acts)
	}
}

// Whoever goes back to the first page by hand was not turned away.
func TestSomebodyGoesBackByHand(t *testing.T) {
	w := newScreen(t)
	dropped(w, 1)
	strange := Page{URL: auth + "/something-new", Born: 1, Text: "一个没见过的页面", Buttons: []Button{{Tag: "button", Text: "好"}}}
	w.within(strange, unknownWait+5*time.Second, ShowPage)
	p := emailPage()
	p.Born = 1
	n := len(w.acts)
	if err := w.pass(p, 8*time.Second); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.said.Note, "换一个网络") || !slices.Contains(w.acts[n:], "fill email") || w.opened != 0 {
		t.Fatalf("%+v %v, opened %d times", w.said, w.acts, w.opened)
	}
}

// What the window says after it has given up stays there.
func TestTurnedAwayStaysOnTheScreen(t *testing.T) {
	w := newScreen(t)
	back := emailPage()
	for born := 1.0; born < 3; born++ {
		dropped(w, born)
		back.Born = born
		if err := w.pass(back, 4*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	n := len(w.acts)
	w.stays(back, time.Minute, ShowPage)
	if len(w.acts) != n || !strings.Contains(w.said.Note, "换一个网络") {
		t.Fatalf("%v %+v", w.acts, w.said)
	}
}
