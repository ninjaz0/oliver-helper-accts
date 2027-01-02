// Package signin fills in the sign-in to a ChatGPT account on the computer of
// the person who uses it. A window shows OpenAI's pages, and this package decides
// what to fill in or press on them. It never answers a security check: those are
// left to the person in front of the window.
package signin

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

//go:embed rules.json
var builtinRules []byte

// Rules recognise OpenAI's sign-in pages. They are data, so that a changed page
// needs no new program. Where they apply is not part of them.
type Rules struct {
	re          map[string]*regexp.Regexp
	more        []pressRule
	fill, click []string // sites
}

// pressRule names a button to press on a page that is recognised by its path or
// its text. With such rules a new page needs neither a new program nor somebody
// who presses the button.
type pressRule struct{ page, press *regexp.Regexp }

const maxRules = 32 << 10

// The only sites that ever receive a password or a code, and those where the
// program presses anything. Rules cannot change this.
var (
	fillSites  = []string{"https://auth.openai.com"}
	clickSites = []string{"https://auth.openai.com", "https://chatgpt.com"}
)

var ruleNames = []string{"submit", "usePassword", "notUsePassword", "useCode", "useCodeValue", "passwordPath", "neverValue", "authenticatorChoice", "authenticatorPage", "authenticatorPath",
	"emailCodePage", "emailCodePath", "consentPath", "consentPage", "skip", "never", "wrongPassword", "blocked", "tooMany", "humanTitle"}

// laterRules came after the first version. Rules without them get these.
var laterRules = map[string]string{
	"denied":      `sorry, you have been blocked|you are unable to access|attention required`,
	"expiredCode": `(code|passcode).{0,40}expired|expired.{0,20}(code|passcode)|(验证码|代码|驗證碼|代碼).{0,12}(过期|過期|失效|逾期)`,
	"resend":      `^(re-?send|send (it |the code |a new code |code |email )?again|send (a )?new code)|重新(发送|發送|寄送|傳送)|再次(发送|發送|傳送)|重发|重發`,
}

// ParseRules checks rules completely, so that a window never works with half of
// them.
func ParseRules(raw []byte) (*Rules, error) {
	if len(raw) > maxRules {
		return nil, fmt.Errorf("页面规则不能超过 %d KB", maxRules>>10)
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, fmt.Errorf("页面规则不是有效的 JSON：%w", err)
	}
	r := &Rules{re: map[string]*regexp.Regexp{}, fill: fillSites, click: clickSites}
	for _, name := range ruleNames {
		var text string
		if all[name] == nil || json.Unmarshal(all[name], &text) != nil {
			return nil, fmt.Errorf("页面规则缺少 %s，或者它不是文字", name)
		}
		re, err := compileRule(name, text)
		if err != nil {
			return nil, err
		}
		r.re[name] = re
	}
	for name, text := range laterRules {
		if all[name] != nil && json.Unmarshal(all[name], &text) != nil {
			return nil, fmt.Errorf("页面规则的 %s 不是文字", name)
		}
		re, err := compileRule(name, text)
		if err != nil {
			return nil, err
		}
		r.re[name] = re
	}
	var more []struct{ Page, Press string }
	if all["press"] != nil && json.Unmarshal(all["press"], &more) != nil {
		return nil, errors.New("页面规则的 press 应该是一组 {\"page\": …, \"press\": …}")
	}
	for i, m := range more {
		page, err := compileRule(fmt.Sprintf("press 第 %d 条的 page", i+1), m.Page)
		if err != nil {
			return nil, err
		}
		press, err := compileRule(fmt.Sprintf("press 第 %d 条的 press", i+1), m.Press)
		if err != nil {
			return nil, err
		}
		r.more = append(r.more, pressRule{page, press})
	}
	return r, nil
}

func compileRule(name, text string) (*regexp.Regexp, error) {
	if text = strings.TrimSpace(text); text == "" {
		return nil, fmt.Errorf("页面规则的 %s 是空的", name)
	}
	re, err := regexp.Compile("(?i)" + text)
	if err != nil {
		return nil, fmt.Errorf("页面规则的 %s 无效：%w", name, err)
	}
	if re.MatchString("") {
		return nil, fmt.Errorf("页面规则的 %s 会匹配所有页面", name)
	}
	return re, nil
}

// BuiltinRules are the ones this version was tested with.
func BuiltinRules() []byte { return slices.Clone(builtinRules) }

// RulesOr returns the given rules, or the built-in ones if they are unusable.
func RulesOr(raw []byte) *Rules {
	if len(raw) > 0 {
		if r, err := ParseRules(raw); err == nil {
			return r
		}
	}
	r, err := ParseRules(builtinRules)
	if err != nil {
		panic(err)
	}
	return r
}

// On returns the same rules for another site. Only for practice pages in tests.
func (r *Rules) On(site string) *Rules {
	return &Rules{re: r.re, more: r.more, fill: []string{site}, click: []string{site}}
}

func (r *Rules) is(name, text string) bool { return r.re[name].MatchString(text) }

// Page is what page.js reports.
type Page struct {
	URL       string   `json:"url"`
	Title     string   `json:"title"`
	Lang      string   `json:"lang"`
	State     string   `json:"state"`
	Agent     string   `json:"agent"`
	Text      string   `json:"text"`
	Heads     []string `json:"heads"`
	Alerts    []string `json:"alerts"`
	Check     bool     `json:"check"`
	Open      bool     `json:"open"` // a check on the page has not passed yet
	Hole      Rect     `json:"hole"`
	Sensitive bool     `json:"sensitive"`
	Box       bool     `json:"box"`   // and it takes room on the page
	Busy      bool     `json:"busy"`  // the page is sending something
	Marks     string   `json:"marks"` // what Busy was judged by
	Born      float64  `json:"born"`  // when the page was loaded, no two are the same
	Fields    []Field  `json:"fields"`
	Buttons   []Button `json:"buttons"`
}

type Field struct {
	I      int    `json:"i"`
	Type   string `json:"type"`
	Name   string `json:"name"`
	ID     string `json:"id"`
	AC     string `json:"ac"`
	Mode   string `json:"mode"`
	Label  string `json:"label"`
	Max    int    `json:"max"`
	Filled bool   `json:"filled"`
	Off    bool   `json:"disabled"`
	Form   int    `json:"form"`
}

type Button struct {
	I        int    `json:"i"`
	Tag      string `json:"tag"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Value    string `json:"value"` // of a submit button, the same in every language
	Path     string `json:"path"`  // where a link of the same site leads
	Text     string `json:"text"`
	Disabled bool   `json:"disabled"`
	Form     int    `json:"form"`
}

func (p *Page) origin() string {
	u, err := url.Parse(p.URL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (p *Page) path() string {
	u, err := url.Parse(p.URL)
	if err != nil {
		return ""
	}
	return u.Path
}

var (
	emailName = regexp.MustCompile(`(?i)^(email|e-mail|username|login|identifier|user)`)
	codeName  = regexp.MustCompile(`(?i)(^|[-_])(code|otp|totp|one-time)`)
)

func (f Field) kind() string {
	ac := strings.ToLower(f.AC)
	switch {
	case f.Type == "password":
		return "password"
	case strings.Contains(ac, "one-time-code"), codeName.MatchString(f.Name), codeName.MatchString(f.ID),
		(f.Mode == "numeric" || f.Type == "tel") && f.Max >= 1 && f.Max <= 8:
		return "code"
	case f.Type == "email", strings.Contains(ac, "email"), strings.Contains(ac, "username"), emailName.MatchString(f.Name), emailName.MatchString(f.ID):
		return "email"
	}
	return ""
}

func (p *Page) field(kind string) *Field {
	for i := range p.Fields {
		if p.Fields[i].kind() == kind {
			return &p.Fields[i]
		}
	}
	return nil
}

// Steps of a sign-in. People see these names while it runs.
const (
	StepEmail       = "填写邮箱"
	StepUsePassword = "改用密码登录"
	StepPassword    = "填写密码"
	StepCode        = "填写两步码"
	StepUseMail     = "改用邮箱验证码"
	StepMail        = "填写邮箱验证码"
	StepResend      = "重新发送邮箱验证码"
	StepChoose      = "选择验证器"
	StepConsent     = "确认授权"
	StepSkip        = "跳过提示页"
	StepNext        = "继续下一步"
	StepCheck       = "OpenAI 正在检查浏览器"
	StepHuman       = "等你完成安全验证"
	StepDenied      = "OpenAI 拒绝访问"
	StepEmailCode   = "要求邮箱验证码"
	StepManual      = "没认出的页面"
	StepWait        = "等待页面"
	StepFailed      = "登录失败"
)

// Why an account cannot be signed in to. Everything else that goes wrong is not
// the account's fault.
const (
	FaultPassword = "password" // OpenAI refuses the password
	FaultCode     = "code"     // OpenAI refuses the authenticator code
	FaultBlocked  = "blocked"  // OpenAI has closed the account
	FaultMissing  = "missing"  // OpenAI does not know the address
	FaultMail     = "mail"     // only a code sent by email helps, and none can be read
	FaultPlan     = "plan"     // the subscription is not the one that was sold
)

// Action is what to do next. Do is "", "fill" or "click".
type Action struct {
	Step   string
	Fault  string // set on StepFailed if the account is the reason
	Do     string
	Field  Field
	Secret string // which value to fill, or to send: email, password, code or mail
	Button Button
	Note   string
	Seen   time.Duration // how long a security check is there already
	// Stuck: the page does not move. Opening the sign-in once more may help.
	Stuck bool

	key    string   // what Did counts, Step if empty
	open   bool     // a check beside the form has not passed
	alerts []string // what the page said when its form was sent
}

// Flow walks one sign-in. It only looks at descriptions of pages, so it can be
// tested without a browser. The caller reports every action it carried out.
type Flow struct {
	rules *Rules
	// Mail says that codes sent by email can be had, if need be from a person.
	// With a Mailbox they are read automatically, which makes them the way out
	// when the password does not work. MailFirst takes them before the password.
	Mail, Mailbox, MailFirst bool

	// PasswordRefused says that the emailed code had to stand in for it.
	PasswordRefused bool

	passwordSent bool
	mailSent     bool
	fills        map[string]int // how often a value was submitted
	clicks       map[string]int
	quiet        time.Time // no action before this
	lastKey      string    // the latest click, to notice a page that does not move
	lastAt       time.Time
	unknown      time.Time
	busy         time.Time // since when the page is busy
	check        time.Time // since when a security check shows
	open         time.Time // since when one beside a form has not passed
	stale        bool      // what the field holds is no good any more
	sentOpen     bool      // the latest form went off before the check beside it passed
	doubt        string    // a complaint that may be about the check
	resends      int
	mailOut      bool // a code was sent off since the latest mail was asked for
	codeOut      bool // OpenAI may still refuse the latest code of the authenticator
	codesRefused int
	path         string
	born         float64
	typed        string // which value this page has got from here
	retyped      int
	waiting      string  // which value was filled in and not sent yet
	sentBorn     float64 // the page that the latest form was sent from
	emptied      int
	passwords    int  // how often a password was sent, over all tries
	checked      bool // this page has or had a check for people
	turned       bool // this page is the first one again, and OpenAI has sent us there
	helped       bool // somebody could act on a page since the latest password
	// What the page said already when its form was sent the last time is no answer
	// to that. A complaint about an earlier try, true here, may be the answer again
	// once the page has had time to work on it. Anything else never is.
	old   map[string]bool
	heard string // what is an answer
}

// NewFlow starts one sign-in.
func NewFlow(r *Rules) *Flow {
	return &Flow{rules: r, fills: map[string]int{}, clicks: map[string]int{}}
}

const (
	settle      = 900 * time.Millisecond // let the page's own scripts take over a new form
	stuckAfter  = 25 * time.Second       // a page that is not busy and still did not move
	busyLimit   = 90 * time.Second       // over a slow connection OpenAI takes 20 seconds per step
	unknownWait = 12 * time.Second
	checkWait   = 15 * time.Second // most security checks pass by themselves
	maxTries    = 2
	mailTries   = 3               // each of them comes from a mail of its own
	emailTries  = 4               // the address, as long as nobody complains about it
	maxEmptied  = 5               // times that a page empties a field before the form was sent
	reloadWait  = 2 * time.Second // more for each time that a page was loaded once more
	maxResends  = 3
	answerIn    = 6 * time.Second // from a page that never was busy
	// A check without a box can wait for the form to be sent.
	checkFirst = 7 * time.Second
)

func failed(fault, note string) Action { return Action{Step: StepFailed, Fault: fault, Note: note} }

// submitButton finds the button that sends the form of a field.
func (f *Flow) submitButton(p *Page, form int) *Button {
	var best *Button
	for i := range p.Buttons {
		b := &p.Buttons[i]
		if b.Tag == "a" || f.never(b) {
			continue
		}
		wording := f.rules.is("submit", b.Text)
		same := form >= 0 && b.Form == form
		if same && b.Type == "submit" && wording {
			return b
		}
		if best == nil && (same && (b.Type == "submit" || wording) || form < 0 && wording) {
			best = b
		}
	}
	return best
}

// never lists what a sign-in must not press: other ways in, sending mail again.
func (f *Flow) never(b *Button) bool {
	return f.rules.is("never", b.Text) || b.Value != "" && f.rules.is("neverValue", b.Value)
}

// toPassword and toCode find the way from one page to the other. Links and
// button values are the same in every language, the wording is the reserve.
func (f *Flow) toPassword(p *Page) *Button {
	for i := range p.Buttons {
		if b := &p.Buttons[i]; b.Path != "" && !b.Disabled && f.rules.is("passwordPath", b.Path) {
			return b
		}
	}
	return f.find(p, "usePassword", "notUsePassword")
}

func (f *Flow) toCode(p *Page) *Button {
	for i := range p.Buttons {
		if b := &p.Buttons[i]; b.Tag != "a" && b.Value != "" && !b.Disabled && f.rules.is("useCodeValue", b.Value) {
			return b
		}
	}
	return f.find(p, "useCode", "never")
}

func (f *Flow) find(p *Page, rule, except string) *Button {
	for i := range p.Buttons {
		b := &p.Buttons[i]
		if b.Text != "" && !b.Disabled && f.rules.is(rule, b.Text) && (except == "" || !f.rules.is(except, b.Text)) {
			return b
		}
	}
	return nil
}

// human reports a page that is nothing but a security check.
func (f *Flow) human(p *Page) bool {
	form := p.field("password") != nil || p.field("code") != nil || p.field("email") != nil
	return !f.denied(p) && (f.rules.is("humanTitle", p.Title) || p.Check && !form)
}

// denied reports a page that turns this network away. There is nothing to pass.
func (f *Flow) denied(p *Page) bool {
	return !p.Check && !p.Open && f.rules.is("denied", p.Title+" "+strings.Join(p.Heads, " "))
}

// Next decides what to do on a page.
func (f *Flow) Next(p Page, now time.Time) Action {
	r := f.rules
	if f.path != p.path() || f.born != p.Born {
		// A new page gets its own time to be recognised, and to wake up: a press
		// that comes before its scripts have taken over is lost.
		f.path, f.born, f.unknown, f.typed = p.path(), p.Born, time.Time{}, ""
		f.checked, f.turned = false, false
		awake := now.Add(settle)
		if p.field("email") != nil && p.field("password") == nil && p.field("code") == nil {
			// It was sent, and the page starts over: the press came too early.
			awake = awake.Add(time.Duration(f.clicks[StepEmail]) * reloadWait)
		}
		if awake.After(f.quiet) {
			f.quiet = awake
		}
	}
	if now.Before(f.quiet) {
		return Action{Step: StepWait}
	}
	if f.denied(&p) {
		return Action{Step: StepDenied, Note: "OpenAI 拒绝了现在的网络，请换一个网络或代理再试。"}
	}
	if f.human(&p) {
		f.unknown = time.Time{}
		if f.check.IsZero() {
			f.check = now
		}
		if now.Sub(f.check) < checkWait {
			return Action{Step: StepCheck, Seen: now.Sub(f.check)}
		}
		return Action{Step: StepHuman}
	}
	f.check = time.Time{}
	if !p.Open {
		f.open = time.Time{}
	} else if f.open.IsZero() {
		f.open = now
	}
	f.checked = f.checked || p.Open
	f.listen(&p, now)
	// Another click would cancel the request that is under way.
	if !p.Busy {
		f.busy = time.Time{}
	} else {
		if f.busy.IsZero() {
			f.busy = now
		}
		if now.Sub(f.busy) < busyLimit {
			f.unknown = time.Time{}
			return Action{Step: StepWait}
		}
		return Action{Step: StepManual, Note: "OpenAI 一直没有响应，请检查网络，或在窗口里手动重试", Stuck: true}
	}
	password, code, email := p.field("password"), p.field("code"), p.field("email")
	if !slices.Contains(r.click, p.origin()) && !slices.Contains(r.fill, p.origin()) {
		a := f.lost(now, "页面不在 OpenAI 的登录域名下")
		a.Stuck = a.Step == StepManual
		return a
	}
	all, problems := strings.TrimSpace(strings.Join(p.Alerts, " ")), f.heard
	if problems != "" && (p.Open || f.sentOpen) {
		f.doubt = problems
	} else if all == "" || problems != "" && problems != f.doubt {
		f.doubt = ""
	}
	plain := problems != "" && problems != f.doubt
	if code != nil && plain && f.codeOut {
		f.codesRefused, f.codeOut = f.codesRefused+1, false
	}
	switch {
	case r.is("blocked", all+" "+strings.Join(p.Heads, " ")):
		return failed(FaultBlocked, "OpenAI 提示账号已停用")
	case r.is("tooMany", all):
		return failed("", "OpenAI 提示尝试次数过多，请过一会儿再试")
	case code != nil && plain && f.codesRefused >= maxTries:
		return failed(FaultCode, "OpenAI 没有接受两步码")
	}

	for i, m := range r.more {
		if m.page.MatchString(p.path() + " " + p.Text) {
			if b := pressable(&p, func(b *Button) bool { return m.press.MatchString(b.Text) }); b != nil {
				return f.press(StepNext, fmt.Sprintf("%s %d %s", StepNext, i, p.path()), b, now)
			}
		}
	}

	switch {
	case password != nil:
		if strings.Contains(password.AC, "new-password") {
			return failed(FaultMissing, "这个邮箱还没有注册 OpenAI 账号")
		}
		// Whatever the page says after the password was sent, in any language,
		// is about the password, unless it may be about a check beside it. To blame
		// a good account would cost its owner that account.
		wrong := f.passwordSent && (r.is("wrongPassword", problems) || plain)
		if f.Mail && (f.MailFirst || wrong && f.Mailbox) {
			if b := f.toCode(&p); b != nil {
				f.PasswordRefused = f.PasswordRefused || wrong
				return f.click(StepUseMail, b, now)
			}
		}
		if wrong {
			return failed(FaultPassword, "OpenAI 没有接受密码")
		}
		return f.form(&p, StepPassword, "password", password, now)
	case code != nil:
		app := r.is("authenticatorPage", p.Text) || r.is("authenticatorPath", p.path())
		usePassword := f.toPassword(&p)
		mail := r.is("emailCodePath", p.path()) || usePassword != nil || r.is("emailCodePage", p.Text)
		if !r.is("emailCodePath", p.path()) && (app || (f.passwordSent || f.mailSent) && !mail) {
			return f.form(&p, StepCode, "code", code, now)
		}
		// The page wants the code that was sent by email.
		if usePassword != nil && !f.passwordSent && !(f.Mail && f.MailFirst) {
			return f.click(StepUsePassword, usePassword, now)
		}
		if f.Mail {
			if f.mailOut && r.is("expiredCode", problems) && f.resends < maxResends {
				if b := f.find(&p, "resend", ""); b != nil {
					return Action{Step: StepResend, Do: "click", Button: *b}
				}
			}
			return f.form(&p, StepMail, "mail", code, now)
		}
		f.unknown = time.Time{}
		return Action{Step: StepEmailCode, Note: "OpenAI 要求邮箱验证码，页面上没有改用密码的选项"}
	case email != nil:
		// A check here is for the person, and goes on from here once it has passed.
		// Whoever could act on a page may have gone back by hand.
		if f.turned || (f.passwordSent || f.mailSent || f.codeOut) && !f.checked && !f.helped {
			// OpenAI has dropped this sign-in without saying why. The same one ends
			// here again, so it takes a new one. That sends the password once more.
			f.turned = true
			return Action{Step: StepManual, Note: "OpenAI 又回到了第一步。请换一个网络或代理再试，或点「改用浏览器」", Stuck: max(f.passwords, f.fills["password"]) < maxTries && f.fills["mail"] < mailTries}
		}
		return f.form(&p, StepEmail, "email", email, now)
	}

	if b := f.toPassword(&p); b != nil && !f.passwordSent && !f.mailSent {
		return f.click(StepUsePassword, b, now)
	}
	if r.is("consentPath", p.path()) || r.is("consentPage", p.Text) {
		if b := f.submitButton(&p, -1); b != nil {
			return f.click(StepConsent, b, now)
		}
	}
	if b := f.find(&p, "authenticatorChoice", "never"); b != nil && (f.passwordSent || f.mailSent) {
		return f.click(StepChoose, b, now)
	}
	if b := f.find(&p, "skip", ""); b != nil {
		return f.click(StepSkip, b, now)
	}
	// Nothing to fill in, and one way on: a notice that only wants to be read.
	if len(p.Fields) == 0 {
		if b := pressable(&p, func(b *Button) bool { return b.Tag != "a" && !f.never(b) && r.is("submit", b.Text) }); b != nil {
			return f.press(StepNext, StepNext+" "+p.path(), b, now)
		}
	}
	a := f.lost(now, "请填好这一页，再点「继续」")
	a.Stuck = a.Step == StepManual && len(p.Fields)+len(p.Buttons) == 0
	return a
}

// listen tells the answer to what was sent from what the page has said before.
func (f *Flow) listen(p *Page, now time.Time) {
	worked := p.Busy || now.Sub(f.lastAt) > answerIn
	for text, complaint := range f.old {
		if complaint && (worked || !slices.Contains(p.Alerts, text)) {
			delete(f.old, text)
		}
	}
	var heard []string
	for _, text := range p.Alerts {
		if _, before := f.old[text]; !before {
			heard = append(heard, text)
		}
	}
	f.heard = strings.TrimSpace(strings.Join(heard, " "))
}

// pressable returns the only button of a kind, unless it is disabled.
func pressable(p *Page, kind func(*Button) bool) (only *Button) {
	for i := range p.Buttons {
		if b := &p.Buttons[i]; kind(b) {
			if only != nil {
				return nil
			}
			only = b
		}
	}
	if only == nil || only.Disabled {
		return nil
	}
	return only
}

// lost gives a page some time before asking the user to help.
func (f *Flow) lost(now time.Time, note string) Action {
	if f.unknown.IsZero() {
		f.unknown = now
	}
	if now.Sub(f.unknown) < unknownWait {
		return Action{Step: StepWait}
	}
	return Action{Step: StepManual, Note: note}
}

// form fills one field, and submits its form once the page shows the value.
func (f *Flow) form(p *Page, step, secret string, at *Field, now time.Time) Action {
	if !slices.Contains(f.rules.fill, p.origin()) {
		return Action{Step: StepManual, Note: "这个页面不是 OpenAI 的登录页，不会自动填写"}
	}
	// The form was sent and still shows: the page is working on it, unless it
	// says that the value was wrong.
	refused := f.heard != "" && !p.Open
	anew := secret == "email" && f.born != f.sentBorn // loaded once more
	if f.lastKey == step && !anew && now.Sub(f.lastAt) < stuckAfter && !refused {
		f.unknown = time.Time{}
		return Action{Step: StepWait}
	}
	// Scripts that take over late empty the address. It was never sent, so nobody
	// has refused it.
	if secret == "email" && !at.Filled && f.waiting == secret && !f.stale && f.emptied < maxEmptied {
		f.waiting, f.unknown = "", time.Time{}
		f.fills[secret]--
		f.emptied++
		f.quiet = now.Add(time.Duration(f.emptied) * settle)
		return Action{Step: StepWait}
	}
	// Whatever else stands in the field may be what somebody has typed by mistake.
	if !at.Filled || f.lastKey == step || f.stale || f.typed != secret {
		f.unknown = time.Time{}
		limit := maxTries
		if secret == "mail" {
			limit = mailTries
		} else if secret == "email" && f.heard == "" {
			limit = emailTries // the page was only loaded once more
		}
		if f.fills[secret] >= limit && secret == "mail" {
			return failed(FaultMail, "验证码没有通过") // the person has none to enter by hand
		} else if f.fills[secret] >= limit {
			return Action{Step: StepManual, Note: "自动填写了 " + fmt.Sprint(limit) + " 次都没有通过，请在登录窗口里手动完成"}
		}
		return Action{Step: step, Do: "fill", Field: *at, Secret: secret}
	}
	// Sent before the check has passed, the form would come back with a complaint.
	if p.Open && (p.Box || now.Sub(f.open) < checkFirst) {
		f.unknown = time.Time{}
		return Action{Step: StepWait}
	}
	b := f.submitButton(p, at.Form)
	if b == nil || b.Disabled {
		return f.lost(now, "请看看这一页还缺什么，再点「继续」")
	}
	f.unknown = time.Time{}
	// Another try that the page offers can leave the password in its field.
	if secret == "password" && f.passwords >= maxTries {
		return Action{Step: StepManual, Note: "密码提交了 " + fmt.Sprint(maxTries) + " 次都没有通过，请在登录窗口里手动完成"}
	}
	return Action{Step: step, Do: "click", Button: *b, Field: *at, Secret: secret, open: p.Open, alerts: p.Alerts}
}

func (f *Flow) click(step string, b *Button, now time.Time) Action {
	return f.press(step, step, b, now)
}

// press counts under key, for steps that several pages have.
func (f *Flow) press(step, key string, b *Button, now time.Time) Action {
	f.unknown = time.Time{}
	if f.lastKey == key && now.Sub(f.lastAt) < stuckAfter {
		return Action{Step: StepWait}
	}
	if f.clicks[key] >= maxTries+1 {
		return Action{Step: StepManual, Note: "点了「" + b.Text + "」没有反应，请手动完成这一步", Stuck: true}
	}
	return Action{Step: step, Do: "click", Button: *b, key: key}
}

// Did records an action that the page confirmed.
func (f *Flow) Did(a Action, now time.Time) {
	f.quiet = now.Add(settle)
	if a.Do == "fill" {
		f.fills[a.Secret]++
		f.lastKey, f.stale, f.typed, f.waiting = "", false, a.Secret, a.Secret // the submit follows
		return
	}
	if a.Step == StepResend {
		f.resends, f.stale, f.mailOut = f.resends+1, true, false
	}
	f.sentOpen = a.open
	key := cmp.Or(a.key, a.Step)
	if a.Secret != "" {
		f.waiting, f.sentBorn = "", f.born
		old := map[string]bool{}
		for _, text := range a.alerts {
			known, before := f.old[text]
			old[text] = before && known || !before && f.clicks[key] > 0
		}
		f.old = old
	}
	if a.Secret == "password" {
		f.passwords, f.helped = f.passwords+1, false
	}
	f.codeOut = f.codeOut || a.Step == StepCode
	f.mailOut = f.mailOut || a.Step == StepMail
	f.clicks[key]++
	f.lastKey, f.lastAt = key, now
	f.passwordSent = f.passwordSent || a.Step == StepPassword
	f.mailSent = f.mailSent || a.Step == StepMail
}

// Retype is for a field that no longer holds what was filled in: somebody has
// typed as well. It was not sent, so it does not count, unless the page itself
// changes it every time.
func (f *Flow) Retype() {
	if f.stale = true; f.retyped < 3 && f.fills[f.typed] > 0 {
		f.retyped++
		f.fills[f.typed]--
	}
}
