// Package mailsite looks for the code that OpenAI has sent by email on a website
// that has the mail of an account. The website may want to know that a person is
// there. That is up to the person in front of the window: this package only says
// where the check is, so that nothing else of the page has to show, and goes on
// once it has passed.
package mailsite

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

//go:embed page.js
var pageScript string

//go:embed private.js
var privateVisit string

var coveredScript = "(function (cmd) { return (" + privateVisit + ")(" + pageScript + ", cmd); })"

// Site says where the website is and how to use it, as CSS selectors. Which ones
// there are is in inbox.Websites. What it does not name never gets to the
// website, nor to a computer.
type Site struct {
	URL      string `json:"url"`
	Email    string `json:"email,omitempty"`
	Password string `json:"password,omitempty"`
	Secret   string `json:"secret,omitempty"` // the key of the two-step codes
	// Line takes all three at once, as email----password----key.
	Line    string `json:"line,omitempty"`
	OTP     string `json:"otp,omitempty"` // or just the current one
	Submit  string `json:"submit"`
	Refresh string `json:"refresh,omitempty"`
	Code    string `json:"code"` // the latest mail, or its code
	// Time is when that mail came. Without it, the code of an earlier sign-in may
	// be taken for the new one.
	Time string `json:"time,omitempty"`
}

// NeedsPassword and NeedsSecret say what a visit takes besides the address.
func (s Site) NeedsPassword() bool { return s.Password != "" || s.Line != "" }
func (s Site) NeedsSecret() bool   { return s.Secret != "" || s.Line != "" }

// Job is what a computer needs for one visit.
type Job struct {
	HideInfo bool   `json:"hideInfo,omitempty"`
	Site     Site   `json:"site"`
	Email    string `json:"email"`
	Password string `json:"password,omitempty"`
	Secret   string `json:"secret,omitempty"`
}

func (Job) String() string   { return "[REDACTED Job]" }
func (Job) GoString() string { return "[REDACTED Job]" }

// ParseSite checks rules. Tests do so for each website.
func ParseSite(raw []byte) (s Site, err error) {
	if len(raw) > 8<<10 {
		return s, errors.New("取件网站的设置不能超过 8 KB")
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err = d.Decode(&s); err != nil || d.More() {
		return s, errors.New("取件网站的设置不是有效的 JSON，或者有不认识的项")
	}
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return s, errors.New("取件网站的 url 应该是 https:// 开头的完整地址，不带账号")
	}
	for _, f := range []struct {
		name, value string
		must        bool
	}{{"email", s.Email, s.Line == ""}, {"password", s.Password, false}, {"secret", s.Secret, false}, {"line", s.Line, false}, {"otp", s.OTP, false}, {"submit", s.Submit, true}, {"refresh", s.Refresh, false},
		{"code", s.Code, true}, {"time", s.Time, false}} {
		if f.must && strings.TrimSpace(f.value) == "" {
			return s, fmt.Errorf("取件网站的设置缺少 %s", f.name)
		}
		if len(f.value) > 300 || strings.IndexFunc(f.value, unicode.IsControl) >= 0 {
			return s, fmt.Errorf("取件网站的 %s 太长，或者有换行", f.name)
		}
	}
	return s, nil
}

// origin is the address as a browser names it.
func (s Site) origin() string {
	u, err := url.Parse(s.URL)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Host)
	if u.Scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	}
	return u.Scheme + "://" + host
}

// Page is what page.js reports.
type Page struct {
	URL     string   `json:"url"`
	State   string   `json:"state"`
	Born    float64  `json:"born"`
	Visible string   `json:"visible"`
	Check   *Check   `json:"check"`
	Other   bool     `json:"other"`
	Fields  []string `json:"fields"`
	Empty   []string `json:"empty"`
	Submit  bool     `json:"submit"`
	Refresh bool     `json:"refresh"`
	Text    string   `json:"text"`
	Time    string   `json:"time"`
}

// Check is Cloudflare's check for people.
type Check struct {
	Passed bool        `json:"passed"`
	Hole   signin.Rect `json:"hole"`  // empty while it takes no room
	Whole  bool        `json:"whole"` // all of it is in the part of the page that shows
}

func do(ctx context.Context, w signin.Window, private bool, cmd map[string]any, out any) (origin string, err error) {
	raw, err := json.Marshal(cmd)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	script := pageScript
	if private {
		script = coveredScript
	}
	text, origin, err := w.Eval(ctx, strings.TrimRight(strings.TrimSpace(script), ";")+"("+string(raw)+")")
	if err != nil {
		return "", err
	}
	if text == "" {
		return "", errors.New("no answer from the page")
	}
	return origin, json.Unmarshal([]byte(text), out)
}

// Look describes the page that is showing. origin is the window's own word.
func Look(ctx context.Context, w signin.Window, s Site) (p Page, origin string, err error) {
	origin, err = do(ctx, w, false, map[string]any{"do": "look", "site": s}, &p)
	return p, origin, err
}

// Centre scrolls to the check.
func Centre(ctx context.Context, w signin.Window) error {
	_, err := do(ctx, w, false, map[string]any{"do": "centre"}, &struct{}{})
	return err
}

// Visitor gets one code.
type Visitor struct {
	Window signin.Window
	Job    Job
	// OTP gets the current two-step code, if the website wants that.
	OTP func(context.Context) (string, error)
	// Used has codes that OpenAI did not take. The website may still show them.
	Used []string
	// Since is when the sign-in began. Older mails are not about it.
	Since time.Time
	// Until is when the sign-in stops waiting, for the countdown.
	Until time.Time
	Say   func(signin.Status)

	clock     func() time.Time // only in tests
	begun     time.Time
	known     time.Time // the latest page that had something for us
	check     time.Time // since when a check has not passed
	asked     time.Time // since when the person sees it
	pressed   time.Time
	presses   int
	refreshed time.Time
	said      signin.Status
	filled    bool // set before sending any value, even if the website never answers
}

const (
	lookEvery   = 400 * time.Millisecond
	visitLimit  = 150 * time.Second
	silentLimit = 20 * time.Second // for a page that is not what the rules say
	// The check passes by itself within some four seconds if it does not want a
	// click. Then nobody has to see it.
	checkPatience = 5 * time.Second
	askLimit      = 75 * time.Second // for the person
	answerLimit   = 15 * time.Second // from the button to the code
	refreshEvery  = 8 * time.Second
	maxPresses    = 3
	// The clocks of this computer and of the mail server differ a little.
	clockApart = 90 * time.Second
	// A mail from further ahead is told by the clock of another time zone, or in a
	// way that mailTime does not know. Then nothing is known about it.
	zoneApart = 20 * time.Minute
)

// Why a visit came to nothing. None of it is for the person: the administrator
// takes over.
var (
	errOther   = errors.New("网站用的是别的验证，不支持")
	errChanged = errors.New("网页和设置里写的对不上，可能改版了")
	errNobody  = errors.New("没有人点验证")
	errNoCode  = errors.New("网站上没有新的验证码")
)

var sixDigits = regexp.MustCompile(`(?:^|\D)(\d{6})(?:$|\D)`)

var dayAndTime = regexp.MustCompile(`(?:(\d{4})\D)?(\d{1,2})\D(\d{1,2})\D{1,3}(\d{1,2}):(\d{2})(?::(\d{2}))?`)

// mailTime reads the time that a website shows, which leaves out the year and
// perhaps the seconds.
func mailTime(text string, now time.Time) (time.Time, bool) {
	m := dayAndTime.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}, false
	}
	n := make([]int, 7)
	for i := 1; i < 7; i++ {
		n[i], _ = strconv.Atoi(m[i])
	}
	if m[1] == "" {
		n[1] = now.Year()
	}
	if m[6] == "" {
		n[6] = 59
	}
	at := time.Date(n[1], time.Month(n[2]), n[3], n[4], n[5], n[6], 0, now.Location())
	if m[1] == "" && at.Sub(now) > 24*time.Hour {
		at = at.AddDate(-1, 0, 0) // from before New Year
	}
	return at, true
}

// fresh says whether a mail is about this sign-in. One that does not say when it
// came is not trusted: a wrong code costs one of a few tries.
func (v *Visitor) fresh(p Page) bool {
	if v.Job.Site.Time == "" {
		return true
	}
	at, ok := mailTime(p.Time, v.now())
	return ok && at.After(v.Since.Add(-clockApart)) && at.Before(v.now().Add(zoneApart))
}

func (v *Visitor) now() time.Time {
	if v.clock != nil {
		return v.clock()
	}
	return time.Now()
}

// Run returns the code, or why there is none.
func (v *Visitor) Run(ctx context.Context) (string, error) {
	v.begin()
	defer v.cover()
	tick := time.NewTicker(lookEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-tick.C:
		}
		if code, err := v.turn(ctx); code != "" || err != nil {
			return code, err
		}
	}
}

func (v *Visitor) begin() {
	v.begun, v.known = v.now(), v.now()
	v.cover()
}

func (v *Visitor) say(s signin.Status) {
	if s != v.said {
		v.said = s
		v.Say(s)
	}
}

func (v *Visitor) cover() {
	v.asked = time.Time{}
	v.say(signin.Status{Step: signin.StepMailWait, Until: v.Until.UnixMilli()})
}

func (v *Visitor) turn(ctx context.Context) (code string, err error) {
	var p Page
	origin, err := do(ctx, v.Window, v.Job.HideInfo && !v.filled, map[string]any{"do": "look", "site": v.Job.Site}, &p)
	open := v.said.Show == signin.ShowHole
	if v.Job.HideInfo && open {
		defer func() {
			if err != nil || code != "" {
				v.cover()
			}
		}()
	}
	now := v.now()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if now.Sub(v.begun) > visitLimit {
		return "", errNoCode
	}
	if !v.asked.IsZero() && now.Sub(v.asked) > askLimit {
		return "", errNobody
	}
	// Only the website itself gets anything.
	if err != nil || origin != v.Job.Site.origin() {
		if v.Job.HideInfo && !open && !v.filled && (err != nil || origin == "" || origin == "null") {
			return "", nil // still opening, bounded by visitLimit
		}
		if v.Job.HideInfo && open || now.Sub(v.known) > silentLimit {
			return "", errChanged
		}
		return "", nil
	}
	if p.Other {
		return "", errOther
	}
	if m := sixDigits.FindStringSubmatch(p.Text); m != nil && !slices.Contains(v.Used, m[1]) && v.fresh(p) {
		return m[1], nil
	}
	if len(p.Fields) > 0 || p.Check != nil || p.Submit || p.Refresh || p.Text != "" {
		v.known = now
	} else if (!v.Job.HideInfo || v.filled) && now.Sub(v.known) > silentLimit {
		return "", errChanged
	}
	waiting := !v.pressed.IsZero() && now.Sub(v.pressed) < answerLimit
	// With hidden details the check and the filled form must never coexist
	// on screen. Give the native cover a full turn before sending a value.
	if v.Job.HideInfo && !waiting {
		if open {
			// Some sites remove the check as soon as it passes. In that
			// case close the hole and wait for submit to become enabled.
			switch {
			case p.Check == nil:
				v.cover()
				if len(p.Empty) == 0 || len(p.Fields) != len(p.Empty) {
					return "", errChanged
				}
				return "", nil
			case p.Check.Passed:
				v.cover()
				return "", nil
			case !p.Check.Whole || p.Check.Hole != v.said.Hole:
				return "", errChanged
			}
		}
		if p.Check != nil && !p.Check.Passed {
			return "", v.person(ctx, p.Check, now)
		}
		// A deferred script can disable an initially enabled button.
		if !v.filled && (p.State != "complete" || p.Check == nil && !p.Submit) {
			return "", nil
		}
	}
	if !waiting {
		if filled, err := v.fill(ctx, p); filled || err != nil {
			return "", err
		}
	}
	// A box that has done its work may ask again. That matters only if the button
	// has to be pressed once more.
	if !v.Job.HideInfo && p.Check != nil && !p.Check.Passed && !waiting {
		return "", v.person(ctx, p.Check, now)
	}
	v.check = time.Time{}
	v.cover()
	switch {
	case waiting:
	case !v.pressed.IsZero() && p.Refresh:
		if now.Sub(v.refreshed) > refreshEvery && v.act(ctx, "click", "refresh", "") {
			v.refreshed = now
		}
	case v.presses >= maxPresses:
		return "", errNoCode
	case p.Submit && len(p.Empty) == 0 && v.act(ctx, "click", "submit", ""):
		v.pressed, v.presses = now, v.presses+1
	}
	return "", nil
}

// person waits for the check, and shows it if it does not pass by itself.
func (v *Visitor) person(ctx context.Context, c *Check, now time.Time) error {
	if v.check.IsZero() {
		v.check = now
	}
	if now.Sub(v.check) <= checkPatience {
		return nil
	}
	if v.Job.HideInfo && (v.filled || c.Hole.H > 160) {
		return errOther
	}
	if c.Hole.W == 0 {
		if !v.Job.HideInfo && now.Sub(v.check) > silentLimit {
			return errOther
		}
		return nil
	}
	if !c.Whole {
		_ = Centre(ctx, v.Window)
		return nil
	}
	if v.asked.IsZero() {
		v.asked = now
	}
	v.say(signin.Status{Step: "完成邮箱验证", Note: "点一下，完成邮箱验证", Ask: true, Show: signin.ShowHole, Hole: c.Hole})
	return nil
}

// fill puts in what the website asks for, one field at a time.
func (v *Visitor) fill(ctx context.Context, p Page) (bool, error) {
	for _, name := range p.Empty {
		value := map[string]string{"email": v.Job.Email, "password": v.Job.Password, "secret": v.Job.Secret}[name]
		if name == "line" && v.Job.Password != "" && v.Job.Secret != "" {
			value = strings.Join([]string{v.Job.Email, v.Job.Password, v.Job.Secret}, "----")
		}
		if name == "otp" {
			if v.OTP == nil {
				return false, errChanged
			}
			if p.Check != nil && !p.Check.Passed {
				continue // it would be too old once somebody has clicked
			}
			var err error
			if value, err = v.OTP(ctx); err != nil {
				return true, nil // the next look tries again
			}
		}
		if value == "" {
			return false, errChanged
		}
		v.filled = true
		if !v.act(ctx, "fill", name, value) && v.Job.HideInfo {
			return false, errChanged
		}
		return true, nil
	}
	return false, nil
}

func (v *Visitor) act(ctx context.Context, what, name, value string) bool {
	var r struct{ OK bool }
	_, err := do(ctx, v.Window, v.Job.HideInfo, map[string]any{"do": what, "name": name, "value": value, "site": v.Job.Site, "origin": v.Job.Site.origin()}, &r)
	return err == nil && r.OK
}
