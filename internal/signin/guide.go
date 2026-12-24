package signin

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

//go:embed page.js
var pageScript string

// Window shows OpenAI's pages. Its pages must not be able to reach the program
// in any way.
type Window interface {
	// Eval runs a script on the page that is showing and returns the text it
	// evaluates to, with the origin of the page as the window knows it.
	Eval(ctx context.Context, script string) (text, origin string, err error)
}

// Status tells the person in front of the window what is going on.
type Status struct {
	Step string `json:"step"`
	Note string `json:"note,omitempty"`
	Ask  bool   `json:"ask,omitempty"` // the person has to do something
	// Show is what the window shows, see below. Usually its own cover hides the
	// page, which has nothing for the person.
	Show string `json:"show,omitempty"`
}

const (
	ShowCover = ""       // the step, over the page
	ShowCheck = "check"  // the page, for a security check that wants a click
	ShowPage  = "page"   // the page and what it takes to fill it in by hand
	ShowError = "failed" // why it does not go on, over the page
)

// checkNote is all that the person needs to know when a check wants a click.
const checkNote = "请点一下方框，完成安全验证"

// Refused ends a sign-in that cannot succeed. Fault says why OpenAI does not
// accept the account. It is empty if the account is not to blame.
type Refused struct{ Fault, Note string }

func (r *Refused) Error() string { return r.Note }

// Guide fills in one sign-in.
type Guide struct {
	Window Window
	Rules  *Rules
	Email  string
	Mail   bool // codes that OpenAI sends by email can be read
	// Secret gets the "password", the current "code" of the authenticator and how
	// long it is valid, or a code from the "mail", empty until it has arrived.
	// refused says that OpenAI did not accept the password.
	Secret func(ctx context.Context, field string, refused bool) (value string, valid time.Duration, err error)
	Say    func(Status)
	// Again opens the sign-in from the start when a page does not move.
	Again func()
	// Log takes the course of the sign-in and the structure of pages that were
	// not recognised, without anything about the account.
	Log func(string)

	flow      *Flow
	said      Status
	logged    map[string]bool
	known     time.Time // the latest page that the rules had an answer for
	usedCode  string
	mail      string
	mailSince time.Time
	mailNext  time.Time
	onlyMail  time.Time
	wait      time.Time
	restarts  int
	checking  time.Time // since when a check beside a form has no answer
	boxless   time.Time // since when a check takes no room
	asks      bool      // it has shown its box since, so it wants a click
	retry     atomic.Bool
}

// Retry opens the sign-in from the start because the person wants that. It may
// be called while Run is at work.
func (g *Guide) Retry() { g.retry.Store(true) }

const (
	lookEvery   = 600 * time.Millisecond
	evalLimit   = 5 * time.Second
	silentLimit = 20 * time.Second // without a page that says anything
	mailEvery   = 3 * time.Second
	mailLimit   = 2 * time.Minute
	onlyMailFor = 8 * time.Second // the way back to the password may show late
	maxRestarts = 2
	// Nobody can see behind the cover that a check wants a click. By themselves
	// they passed within 3.6 to 4.1 seconds on a Mac, covered or not, and a slow
	// connection takes longer. Sooner than this the window would only flicker.
	checkHidden = 7 * time.Second
	// A check that took no room at first shows its box when it wants a click.
	checkSilent = time.Second
	codeMargin  = 4 * time.Second
)

// Run looks at the page again and again and does the next step. It returns when
// the context ends, or with a *Refused.
func (g *Guide) Run(ctx context.Context) error {
	g.flow = NewFlow(g.Rules)
	g.flow.Mail = g.Mail
	g.logged = map[string]bool{}
	g.known = time.Now()
	tick := time.NewTicker(lookEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		if err := g.turn(ctx); err != nil {
			return err
		}
	}
}

func (g *Guide) say(step, note string, ask bool) { g.show(step, note, ask, ShowCover) }

func (g *Guide) show(step, note string, ask bool, show string) {
	// A check beside the form is the person's business, whatever else goes on.
	if show == ShowCover && !g.checking.IsZero() && time.Since(g.checking) > checkHidden {
		step, note, show = StepCheck, checkNote, ShowCheck
	}
	if s := (Status{step, note, ask, show}); s != g.said {
		g.said = s
		g.Say(s)
	}
}

func (g *Guide) turn(ctx context.Context) error {
	if time.Now().Before(g.wait) {
		return nil
	}
	if g.retry.Swap(false) {
		g.restarts = 0
		g.restart("重试", "")
		return nil
	}
	p, err := g.look(ctx)
	now := time.Now()
	if err != nil || !p.Open {
		g.checking = time.Time{}
	} else if g.checking.IsZero() {
		g.checking = now
	}
	switch {
	case err != nil || !p.Open:
		g.boxless, g.asks = time.Time{}, false
	case !p.Box:
		if g.boxless.IsZero() {
			g.boxless = now
		}
	case !g.boxless.IsZero() && now.Sub(g.boxless) > checkSilent:
		g.asks = true
	}
	if err == nil && finishing(p) {
		g.say("正在完成登录", "", false)
		return nil
	}
	var a Action
	if err == nil && p.State != "loading" {
		a = g.flow.Next(p, now)
	} else {
		a.Step = StepWait
	}
	if a.Step != StepWait || len(p.Fields)+len(p.Buttons) > 0 {
		g.known = now
	} else if now.Sub(g.known) > silentLimit {
		if g.restart("页面没有响应", p.path()) {
			return nil
		}
		g.show("没有登录成功", "打不开 OpenAI 的登录页，请检查网络或代理。", true, ShowError)
	}
	if g.asks {
		g.known = now
		g.show(StepHuman, checkNote, true, ShowCheck)
		return nil
	}
	if a.Step == StepWait {
		if !g.checking.IsZero() && now.Sub(g.checking) > checkHidden {
			step, ask := StepCheck, now.Sub(g.checking) > checkWait
			if ask {
				step = StepHuman
			}
			g.show(step, checkNote, ask, ShowCheck)
		} else if err == nil && g.said.Show == ShowCheck && !p.Check {
			g.say("正在继续登录", "", false) // passed, and the next page is on its way
		}
		return nil
	}
	if a.Step != StepEmailCode {
		g.onlyMail = time.Time{}
	}
	switch a.Step {
	case StepFailed:
		g.log(a.Step, p.path(), a.Note+" "+describe(p))
		return &Refused{a.Fault, a.Note}
	case StepEmailCode:
		if g.onlyMail.IsZero() {
			g.onlyMail = now
		} else if now.Sub(g.onlyMail) > onlyMailFor {
			g.log(a.Step, p.path(), describe(p))
			return &Refused{FaultMail, a.Note}
		}
		g.say(a.Step, a.Note, false)
	case StepCheck:
		if a.Seen > checkHidden {
			g.show(a.Step, checkNote, false, ShowCheck)
		} else {
			g.say(a.Step, "", false)
		}
	case StepHuman, StepManual:
		if a.Stuck && g.restart(a.Note, p.path()) {
			return nil
		}
		g.log(a.Step, p.path(), a.Note+" "+describe(p))
		if a.Step == StepHuman {
			g.show(a.Step, checkNote, true, ShowCheck)
		} else {
			g.show("需要你帮一下", a.Note, true, ShowPage)
		}
	}
	switch a.Do {
	case "click":
		g.log(a.Step, p.path(), "")
		g.say(a.Step, "", false)
		if g.act(ctx, map[string]any{"do": "click", "origin": p.origin(), "i": a.Button.I, "text": a.Button.Text}) {
			g.flow.Did(a, time.Now())
		}
	case "fill":
		value, err := g.value(ctx, a, now)
		if err != nil || value == "" {
			return err
		}
		g.log(a.Step, p.path(), "")
		g.say(a.Step, "", false)
		if g.act(ctx, map[string]any{"do": "fill", "origin": p.origin(), "i": a.Field.I, "type": a.Field.Type, "name": a.Field.Name, "value": value}) {
			g.flow.Did(a, time.Now())
			switch a.Secret {
			case "code":
				g.usedCode = value
			case "mail":
				// Used once. A page that asks again gets the code of a newer mail.
				g.mail, g.mailSince = "", time.Time{}
			}
		}
	}
	return nil
}

// restart opens the sign-in once more, before anybody has to help. What was tried
// already still counts, so that no password is sent over and over.
func (g *Guide) restart(why, path string) bool {
	if g.Again == nil || g.restarts >= maxRestarts {
		return false
	}
	g.restarts++
	g.logged = map[string]bool{}
	g.log("重新打开登录页", path, why)
	g.say("正在重新打开登录页", "", false)
	old := g.flow
	g.flow = NewFlow(g.Rules)
	g.flow.Mail, g.flow.PasswordRefused = old.Mail, old.PasswordRefused
	g.flow.fills["password"], g.flow.clicks[StepCode] = old.fills["password"], old.clicks[StepCode]
	g.known, g.mailSince, g.onlyMail = time.Now(), time.Time{}, time.Time{}
	g.Again()
	return true
}

// value gets what a field needs. It is empty while there is nothing to fill in.
func (g *Guide) value(ctx context.Context, a Action, now time.Time) (string, error) {
	switch a.Secret {
	case "email":
		return g.Email, nil
	case "mail":
		return g.mailed(ctx, now)
	}
	value, valid, err := g.Secret(ctx, a.Secret, false)
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err != nil:
		g.say("暂时取不到登录资料", err.Error(), false)
		g.wait = now.Add(mailEvery)
	case a.Secret == "code" && (value == g.usedCode || valid < codeMargin):
		g.say("等下一个两步码", "旧的已经用过或快过期了，最多等 30 秒", false)
		g.wait = now.Add(valid + 200*time.Millisecond)
	default:
		return value, nil
	}
	return "", nil
}

func (g *Guide) mailed(ctx context.Context, now time.Time) (string, error) {
	if g.mailSince.IsZero() {
		g.mailSince = now
	}
	if g.mail != "" || now.Before(g.mailNext) {
		return g.mail, nil
	}
	if now.Sub(g.mailSince) > mailLimit {
		return "", &Refused{FaultMail, "2 分钟内没有收到邮箱验证码"}
	}
	g.mailNext = now.Add(mailEvery)
	value, _, err := g.Secret(ctx, "mail", g.flow.PasswordRefused)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	note := "正在从邮箱读取，最多等 2 分钟"
	if err != nil {
		note = err.Error()
	}
	if g.mail = value; value == "" {
		g.say("等邮箱验证码", note, false)
	}
	return value, nil
}

func (g *Guide) look(ctx context.Context) (Page, error) {
	var p Page
	text, origin, err := g.eval(ctx, map[string]any{"do": "look"})
	if err != nil {
		return p, err
	}
	if err = json.Unmarshal([]byte(text), &p); err != nil {
		return p, err
	}
	// The window's own word about the page beats what the page says. The script
	// compares the origin once more right before it fills anything in.
	if origin != p.origin() {
		return Page{}, fmt.Errorf("the page changed")
	}
	return p, nil
}

func (g *Guide) act(ctx context.Context, cmd map[string]any) bool {
	text, _, err := g.eval(ctx, cmd)
	var r struct{ OK bool }
	return err == nil && json.Unmarshal([]byte(text), &r) == nil && r.OK
}

func (g *Guide) eval(ctx context.Context, cmd map[string]any) (string, string, error) {
	raw, err := json.Marshal(cmd)
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, evalLimit)
	defer cancel()
	text, origin, err := g.Window.Eval(ctx, strings.TrimRight(strings.TrimSpace(pageScript), ";")+"("+string(raw)+")")
	if err == nil && text == "" {
		err = errors.New("no answer from the page")
	}
	return text, origin, err
}

// finishing: OpenAI has agreed and sent the browser back to this computer.
func finishing(p Page) bool {
	u, err := url.Parse(p.URL)
	return err == nil && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1") &&
		(strings.HasPrefix(u.Path, "/auth/callback") || strings.HasPrefix(u.Path, "/success"))
}

func (g *Guide) log(step, path, detail string) {
	key := step + " " + path
	if g.Log == nil || g.logged[key] {
		return
	}
	g.logged[key] = true
	g.Log(strings.TrimSpace(step + " " + Mask(path) + " " + detail))
}

var (
	mailPattern  = regexp.MustCompile(`[\p{L}\p{N}._%+*-]+@[\p{L}\p{N}.*-]+`)
	digitPattern = regexp.MustCompile(`\d{4,}`)
	longPattern  = regexp.MustCompile(`[A-Za-z0-9_-]{32,}`)
)

// Mask takes addresses, codes and tokens out of a text.
func Mask(s string) string {
	s = mailPattern.ReplaceAllString(s, "***@***")
	s = longPattern.ReplaceAllString(s, "…")
	return digitPattern.ReplaceAllString(s, "#")
}

// describe gives the structure of a page, to improve the rules.
func describe(p Page) string {
	var b strings.Builder
	fmt.Fprintf(&b, "标题「%s」", p.Title)
	if len(p.Heads) > 0 {
		fmt.Fprintf(&b, " 大标题「%s」", strings.Join(p.Heads, " / "))
	}
	for _, f := range p.Fields {
		fmt.Fprintf(&b, " 输入框[%s %s %s %d %s]", f.Type, f.Name, f.AC, f.Max, f.Label)
	}
	for _, x := range p.Buttons {
		if x.Text != "" {
			fmt.Fprintf(&b, " 按钮[%s %s %s %s %s]", x.Tag, x.Name, x.Value, x.Path, x.Text)
		}
	}
	if len(p.Alerts) > 0 {
		fmt.Fprintf(&b, " 提示「%s」", strings.Join(p.Alerts, " / "))
	}
	return Mask(b.String())
}
