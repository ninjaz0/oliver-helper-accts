package signin

import (
	"cmp"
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

//go:embed private.js
var privateLook string

var privateScript = "(function (cmd) { return (" + privateLook + ")(" + pageScript + ", cmd); })"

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
	// Until is when the step ends by itself, in milliseconds by the clock of this
	// computer. The window counts down to it.
	Until int64 `json:"until,omitempty"`
	// Show is what the window shows, see below. Usually its own cover hides the
	// page, which has nothing for the person.
	Show string `json:"show,omitempty"`
	// Hole is the part of the page that shows through the cover, for ShowHole.
	Hole      Rect `json:"hole,omitzero"`
	CheckOnly bool `json:"-"` // the entire page is safe for a human check
}

// Rect is a part of a page, in its own points from the top left of what shows.
type Rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

const (
	ShowCover = ""       // the step, over the page
	ShowCheck = "check"  // the page, for a security check that wants a click
	ShowPage  = "page"   // the page and what it takes to fill it in by hand
	ShowError = "failed" // why it does not go on, over the page
	ShowHole  = "hole"   // the cover with only a check for people showing through
	ShowLate  = "late"   // the wait is over, and only another try helps
	ShowPause = "paused" // this computer may not use an account now, over the page
)

// What the person needs to know when a check wants something.
const (
	checkNote   = "请点一下方框，完成安全验证"
	checkBlind  = "请完成安全验证"
	stalledStep = "需要你帮一下"
)

// StepFinish: OpenAI has agreed, and what is left happens without the page.
const StepFinish = "正在完成登录"

// StepMailWait stands beside the time that is left.
const StepMailWait = "正在等邮箱验证码"

// Refused ends a sign-in that cannot succeed. Fault says why OpenAI does not
// accept the account. It is empty if the account is not to blame.
type Refused struct{ Fault, Note string }

func (r *Refused) Error() string { return r.Note }

// Guide fills in one sign-in.
type Guide struct {
	Window Window
	// Private windows cannot expose the whole form to scroll to a check.
	Private func() bool
	Rules   *Rules
	Email   string
	Mail    bool // codes that OpenAI sends by email can be had
	// Mailbox: they are read automatically, and can stand in for the password.
	Mailbox bool
	// Secret gets the "password", or the current "code" of the authenticator and
	// how long it is valid.
	Secret func(ctx context.Context, field string) (value string, valid time.Duration, err error)
	// MailCode gets a code that OpenAI sent by email, empty until it has arrived,
	// and how much longer to wait for it, if whoever has it says so. Less than
	// nothing means that the time is over.
	MailCode func(ctx context.Context, ask MailAsk) (code string, left time.Duration, err error)
	Say      func(Status)
	// Again opens the sign-in from the start when a page does not move.
	Again func()
	// Log takes the course of the sign-in and the structure of pages that were
	// not recognised, without anything about the account.
	Log func(string)
	// Leaving is the Born of a page that another guide has left. It may still show.
	Leaving float64

	clock    func() time.Time // only in tests
	flow     *Flow
	want     Status // apart from checks and pages that do not move
	said     Status
	logged   map[string]bool
	path     string
	born     float64
	known    time.Time // the latest page that the rules had an answer for
	moved    time.Time // the latest progress that was seen
	arrived  time.Time // since when the browser is back at this computer
	usedCode string
	typed    string    // what was filled in last
	noSecret time.Time // since when the server gives nothing
	wait     time.Time // no other secret before this
	onlyMail time.Time
	restarts int
	retry    atomic.Bool

	mail      string
	mailNext  time.Time
	mailUntil time.Time
	mailTold  bool // the time is not a guess
	mailSeen  bool // a page has asked for a code, so OpenAI has sent one
	mailLeft  bool // and it was left since: the next one sends another
	resent    int

	check     time.Time // since when a check has not passed
	boxless   time.Time // since when it takes no room
	hole      Rect
	checkOnly bool
	box       bool
	asks      bool // it has shown its box since, so it wants a click
	checked   bool // the person had to look at a check before
}

// MailAsk is what the source of an emailed code should know.
type MailAsk struct {
	Refused bool // OpenAI did not accept the password
	Resent  int  // how often OpenAI has sent another one
}

// Retry opens the sign-in from the start because the person wants that. It may
// be called while Run is at work.
func (g *Guide) Retry() { g.retry.Store(true) }

const (
	lookEvery   = 600 * time.Millisecond
	evalLimit   = 5 * time.Second
	silentLimit = 20 * time.Second // without a page that says anything
	// Whatever is wrong with a page, somebody has to see it after this.
	stillLimit  = 30 * time.Second
	finishWait  = 30 * time.Second // for the sign-in after OpenAI has agreed
	mailEvery   = 3 * time.Second
	mailLimit   = 2 * time.Minute // unless the server says how long
	onlyMailFor = 8 * time.Second // the way back to the password may show late
	maxRestarts = 2
	// Nobody can see behind the cover that a check wants a click. By themselves
	// they passed within 3.6 to 4.1 seconds on a Mac, covered or not, and a slow
	// connection takes longer. Sooner than this the window would only flicker.
	checkHidden = 7 * time.Second
	// A check that took no room at first shows its box when it wants a click.
	checkSilent = time.Second
	checkLong   = time.Minute // then other ways are offered as well
	codeMargin  = 4 * time.Second
)

var errLeft = errors.New("the old page still shows")

func (g *Guide) now() time.Time {
	if g.clock != nil {
		return g.clock()
	}
	return time.Now()
}

func (g *Guide) begin() {
	g.flow = NewFlow(g.Rules)
	g.flow.Mail, g.flow.Mailbox = g.Mail, g.Mailbox
	g.logged = map[string]bool{}
	g.known, g.moved = g.now(), g.now()
}

// Run looks at the page again and again and does the next step. It returns when
// the context ends, or with a *Refused.
func (g *Guide) Run(ctx context.Context) error {
	g.begin()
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

func (g *Guide) say(step, note string) { g.show(Status{Step: step, Note: note}) }

func (g *Guide) show(s Status) {
	g.want = s
	g.refresh()
}

// refresh shows what is due by now. The cover gives way to a check that wants
// somebody, and to a page that does not move, whatever else goes on.
func (g *Guide) refresh() {
	s, now := g.want, g.now()
	if s.Show == ShowCover || s.Show == ShowError {
		if c, due := g.checkDue(now); due {
			s, g.checked = c, true
		} else if s.Show == ShowCover && now.Sub(g.moved) > stillLimit {
			s = Status{Step: stalledStep, Note: "请看看这一页，按提示继续", Ask: true, Show: ShowPage}
		}
	}
	if s.Show == ShowPage {
		g.flow.helped = true
	}
	if s != g.said {
		g.said = s
		g.Say(s)
	}
}

// checkDue says what to show about a check that is there for too long.
func (g *Guide) checkDue(now time.Time) (Status, bool) {
	if g.check.IsZero() {
		return Status{}, false
	}
	age, patience := now.Sub(g.check), checkHidden
	if g.checked {
		patience = checkSilent
	}
	if !g.asks && age <= patience {
		return Status{}, false
	}
	s := Status{Step: StepCheck, Note: checkNote, Show: ShowCheck}
	if g.Private != nil && g.Private() {
		s.Hole, s.CheckOnly = g.hole, g.checkOnly
	}
	if !g.box {
		s.Note = checkBlind
	}
	if g.asks || age > checkWait {
		s.Step, s.Ask = StepHuman, true
	}
	if age > checkLong {
		s.Show = ShowPage
	}
	return s, true
}

// watch follows the check on a page. Only a page that was read can end it.
func (g *Guide) watch(p *Page, now time.Time) {
	if !p.Open && !g.flow.human(p) {
		g.check, g.boxless, g.box, g.asks = time.Time{}, time.Time{}, false, false
		return
	}
	if g.check.IsZero() {
		g.check = now
	}
	g.hole = p.Hole
	g.checkOnly = g.flow.human(p) && !p.Sensitive && len(p.Fields) == 0 && !strings.Contains(p.Text+p.Title, "@")
	g.box = p.Box
	switch {
	case !p.Box:
		if g.boxless.IsZero() {
			g.boxless = now
		}
	case !g.boxless.IsZero() && now.Sub(g.boxless) > checkSilent:
		g.asks = true
	}
}

// silent handles a page that says nothing for too long. It leaves a page alone
// that somebody is looking at.
func (g *Guide) silent(now time.Time, path string) {
	if now.Sub(g.known) > silentLimit && g.said.Show != ShowCheck && g.said.Show != ShowPage && !g.restart("页面没有响应", path) {
		g.fail("打不开 OpenAI 的登录页，请检查网络或代理。")
		return
	}
	g.refresh()
}

func (g *Guide) fail(note string) {
	g.show(Status{Step: "没有登录成功", Note: note, Ask: true, Show: ShowError})
}

func (g *Guide) turn(ctx context.Context) error {
	if g.retry.Swap(false) {
		g.restarts = 0
		g.restart("重试", "")
		return nil
	}
	p, err := g.look(ctx)
	now := g.now()
	if err == nil && g.Leaving != 0 && p.Born == g.Leaving {
		err = errLeft
	}
	if err != nil {
		g.silent(now, "")
		return nil
	}
	g.Leaving, g.born = 0, p.Born
	checking := !g.check.IsZero()
	g.watch(&p, now)
	if checking && g.check.IsZero() && g.Private != nil && g.Private() && (g.said.Show == ShowCheck || g.said.Show == ShowPage) {
		// Cover the previous check before a slow field request or any fill.
		g.moved = now
		g.say("正在继续登录", "")
	}
	if p.path() != g.path {
		g.path, g.moved = p.path(), now
	}
	if finishing(p) {
		if g.arrived.IsZero() {
			g.arrived = now
		}
		if g.moved = now; now.Sub(g.arrived) > finishWait {
			g.fail("OpenAI 已经同意，但登录没有完成，请重试。")
		} else {
			g.say(StepFinish, "")
		}
		return nil
	}
	g.arrived = time.Time{}
	a := Action{Step: StepWait}
	if p.State != "loading" || g.flow.human(&p) {
		a = g.flow.Next(p, now)
	}
	if a.Step == StepWait && len(p.Fields)+len(p.Buttons) == 0 && g.check.IsZero() {
		g.silent(now, p.path())
		return nil
	}
	g.known = now
	// What the person does about a check must not be disturbed.
	if _, due := g.checkDue(now); due && (g.asks || p.Box) {
		g.refresh()
		return nil
	}
	if a.Step == StepWait {
		if g.want.Step == StepCheck && g.check.IsZero() {
			g.say("正在继续登录", "") // passed, and the next page is on its way
		}
		g.refresh()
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
		g.say(a.Step, a.Note)
	case StepCheck, StepHuman:
		g.say(StepCheck, "")
	case StepDenied:
		g.log(a.Step, p.path(), describe(p))
		g.fail(a.Note)
	case StepManual:
		// Somebody may be at work on a page that shows.
		if a.Stuck && g.said.Show != ShowPage && g.restart(a.Note+" "+describe(p), p.path()) {
			return nil
		}
		g.log(a.Step, p.path(), a.Note+" "+describe(p))
		if len(p.Fields)+len(p.Buttons) == 0 {
			g.fail("OpenAI 的登录页是空白的，请重试。")
		} else {
			g.show(Status{Step: stalledStep, Note: a.Note, Ask: true, Show: ShowPage})
		}
	}
	switch {
	case a.Step == StepMail:
		if g.mailLeft {
			g.another()
		}
		g.mailSeen = true
	case a.Do != "" && a.Step != StepResend:
		g.mailLeft = g.mailSeen
	}
	switch a.Do {
	case "click":
		g.log(a.Step, p.path(), "")
		// Somebody may be at work on a page that shows, so it is covered only once
		// the form is sent.
		byHand := a.Secret != "" && g.said.Show == ShowPage
		if !byHand {
			g.say(a.Step, "")
		}
		cmd := map[string]any{"do": "click", "origin": p.origin(), "i": a.Button.I, "text": a.Button.Text}
		if a.Secret != "" {
			cmd["holds"] = map[string]any{"i": a.Field.I, "type": a.Field.Type, "name": a.Field.Name, "value": g.typed}
		}
		switch ok, why := g.act(ctx, cmd); {
		case ok:
			g.did(a)
			g.say(a.Step, "")
			if a.Step == StepResend {
				g.another()
			}
		case why == "typed" && !byHand:
			g.flow.Retype()
			switch a.Secret { // it was not used after all
			case "code":
				g.usedCode = ""
			case "mail":
				g.mail = g.typed
			}
		}
	case "fill":
		value, err := g.value(ctx, a, now)
		if err != nil || value == "" {
			return err
		}
		g.log(a.Step, p.path(), "")
		g.say(a.Step, "")
		if ok, _ := g.act(ctx, map[string]any{"do": "fill", "origin": p.origin(), "i": a.Field.I, "type": a.Field.Type, "name": a.Field.Name, "value": value}); ok {
			g.did(a)
			g.typed = value
			switch a.Secret {
			case "code":
				g.usedCode = value
			case "mail":
				// Used once. A page that asks again gets the code of a newer mail.
				g.mail = ""
				if !g.mailTold {
					g.mailUntil = time.Time{}
				}
			}
		}
	}
	return nil
}

func (g *Guide) did(a Action) {
	now := g.now()
	g.flow.Did(a, now)
	g.moved = now
}

// another notes that OpenAI has sent a further mail: codes of older ones are over.
func (g *Guide) another() {
	g.resent++
	g.mail, g.mailLeft, g.mailNext = "", false, time.Time{}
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
	old, now := g.flow, g.now()
	g.flow = NewFlow(g.Rules)
	g.flow.Mail, g.flow.Mailbox, g.flow.PasswordRefused = old.Mail, old.Mailbox, old.PasswordRefused
	g.flow.fills["password"], g.flow.codesRefused = old.fills["password"], old.codesRefused
	g.flow.passwords = old.passwords
	g.flow.fills["mail"], g.flow.resends = old.fills["mail"], old.resends
	// The old page can go on showing for a while. Nothing of it counts any more.
	g.Leaving, g.path, g.arrived = g.Showing(), "", time.Time{}
	g.known, g.moved, g.onlyMail, g.wait, g.noSecret = now, now, time.Time{}, time.Time{}, time.Time{}
	g.check, g.boxless, g.box, g.asks = time.Time{}, time.Time{}, false, false
	g.mail, g.mailLeft = "", g.mailSeen
	g.say("正在重新打开登录页", "")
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
	if now.Before(g.wait) {
		if g.noSecret.IsZero() {
			g.moved = now // it is only a matter of time
		}
		g.refresh()
		return "", nil
	}
	value, valid, err := g.Secret(ctx, a.Secret)
	now = g.now()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		g.wait, g.moved = now.Add(mailEvery), now
		if g.noSecret.IsZero() {
			g.noSecret = now
		}
		if now.Sub(g.noSecret) > stillLimit {
			g.fail(err.Error())
		} else {
			g.say("暂时取不到登录资料", err.Error())
		}
		return "", nil
	}
	g.noSecret = time.Time{}
	if a.Secret == "code" && (value == g.usedCode || valid < codeMargin) {
		g.wait, g.moved = now.Add(valid+200*time.Millisecond), now
		g.say("等下一个两步码", "旧的已经用过或快过期了，最多等 30 秒")
		return "", nil
	}
	return value, nil
}

// mailed waits for a code as long as the server says. Neither a code that was
// refused nor another mail starts the time again.
func (g *Guide) mailed(ctx context.Context, now time.Time) (string, error) {
	if g.mail != "" {
		return g.mail, nil // no progress, if the page does not take it
	}
	g.moved = now
	if g.mailUntil.IsZero() {
		g.mailUntil = now.Add(mailLimit)
	}
	if !now.Before(g.mailUntil) {
		return "", &Refused{FaultMail, "还没收到验证码"}
	}
	note := g.want.Note
	if !now.Before(g.mailNext) {
		code, left, err := g.MailCode(ctx, MailAsk{g.flow.PasswordRefused, g.resent})
		now = g.now()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		g.mailNext, note = now.Add(mailEvery), ""
		if err != nil {
			note = err.Error()
		} else if left > 0 {
			if until := now.Add(left); !g.mailTold || until.Sub(g.mailUntil).Abs() > 1500*time.Millisecond {
				g.mailUntil, g.mailTold = until, true
			}
		}
		if g.mail = code; code != "" {
			return code, nil
		}
		if left < 0 {
			return "", &Refused{FaultMail, "还没收到验证码"}
		}
	} else if g.want.Step != StepMailWait {
		note = ""
	}
	g.show(Status{Step: StepMailWait, Note: note, Until: g.mailUntil.UnixMilli()})
	return "", nil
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
	// compares the origin once more right before it fills anything in. A window
	// that has no page yet has no origin.
	if origin == "" || origin != p.origin() {
		return Page{}, fmt.Errorf("the page changed")
	}
	return p, nil
}

func (g *Guide) act(ctx context.Context, cmd map[string]any) (ok bool, why string) {
	text, _, err := g.eval(ctx, cmd)
	var r struct {
		OK  bool
		Why string
	}
	return err == nil && json.Unmarshal([]byte(text), &r) == nil && r.OK, r.Why
}

func (g *Guide) eval(ctx context.Context, cmd map[string]any) (string, string, error) {
	script := pageScript
	if cmd["do"] == "look" && g.Private != nil && g.Private() {
		script = privateScript
		now := g.now()
		_, due := g.checkDue(now)
		// A previously empty check may ask for a click on this very poll.
		cmd["centreCheck"] = due || !g.boxless.IsZero() && now.Sub(g.boxless) > checkSilent
	}
	raw, err := json.Marshal(cmd)
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, evalLimit)
	defer cancel()
	text, origin, err := g.Window.Eval(ctx, strings.TrimRight(strings.TrimSpace(script), ";")+"("+string(raw)+")")
	if err == nil && text == "" {
		err = errors.New("no answer from the page")
	}
	return text, origin, err
}

// Showing is the Born of the page that was seen last, see Leaving. Only for after
// Run has returned.
func (g *Guide) Showing() float64 { return cmp.Or(g.born, g.Leaving) }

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
	g.Log(Mask(strings.TrimSpace(step + " " + path + " " + detail)))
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
