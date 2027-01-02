package mailsite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin/practice"
	"github.com/ninjaz0/oliver-helper-accts/internal/testutil/browser"
)

var rules = Site{URL: "https://codes.example.test/", Email: "#email", Password: "#password", Secret: "#secret", Submit: "#go", Code: "#mail"}

func TestSiteIsChecked(t *testing.T) {
	good, _ := json.Marshal(rules)
	if s, err := ParseSite(good); err != nil || s != rules || s.origin() != "https://codes.example.test" {
		t.Fatal(s, err)
	}
	for link, want := range map[string]string{"https://Codes.Example.test:443/Mail": "https://codes.example.test", "https://codes.example.test:8443/": "https://codes.example.test:8443", "http://127.0.0.1:443/": "http://127.0.0.1:443"} {
		if got := (Site{URL: link}).origin(); got != want {
			t.Fatal(link, got)
		}
	}
	for _, bad := range []string{"", "[]", `{"url":"https://codes.example.test/"}`, strings.Replace(string(good), "https", "http", 1), strings.Replace(string(good), "https://", "https://a:b@", 1),
		strings.Replace(string(good), `"code"`, `"kode"`, 1), strings.Replace(string(good), "#go", "", 1), string(good) + "{}"} {
		if _, err := ParseSite([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// screen plays the website by a clock of its own.
type screen struct {
	t      *testing.T
	v      *Visitor
	now    time.Time
	page   Page
	origin string
	acts   []string
	shows  []signin.Status
}

func newScreen(t *testing.T) *screen {
	w := &screen{t: t, now: time.Unix(1000, 0), origin: "https://codes.example.test"}
	w.page = Page{State: "complete", Fields: []string{"email", "password", "secret"}, Empty: []string{"email", "password", "secret"}, Submit: true}
	w.v = &Visitor{Window: w, Job: Job{Site: rules, Email: "a@example.test", Password: "test-pass", Secret: "test-key"}, Until: w.now.Add(10 * time.Minute),
		clock: func() time.Time { return w.now }, Say: func(s signin.Status) { w.shows = append(w.shows, s) }}
	w.v.begin()
	return w
}

func (w *screen) Eval(_ context.Context, script string) (string, string, error) {
	var cmd struct{ Do, Name, Value, Origin string }
	if err := json.Unmarshal([]byte(script[strings.LastIndex(script, "})(")+3:len(script)-1]), &cmd); err != nil {
		w.t.Fatal(err)
	}
	if cmd.Do == "look" {
		raw, _ := json.Marshal(w.page)
		return string(raw), w.origin, nil
	}
	w.acts = append(w.acts, strings.TrimSpace(cmd.Do+" "+cmd.Name+" "+cmd.Value))
	if cmd.Do == "fill" {
		w.page.Empty = slices.DeleteFunc(slices.Clone(w.page.Empty), func(n string) bool { return n == cmd.Name })
	}
	return `{"ok":true}`, w.origin, nil
}

func (w *screen) pass(d time.Duration) (string, error) {
	for end := w.now.Add(d); w.now.Before(end); {
		w.now = w.now.Add(lookEvery)
		if code, err := w.v.turn(w.t.Context()); code != "" || err != nil {
			return code, err
		}
	}
	return "", nil
}

func (w *screen) shown() signin.Status { return w.shows[len(w.shows)-1] }

func TestOnlyTheCheckShows(t *testing.T) {
	w := newScreen(t)
	box := signin.Rect{X: 80, Y: 900, W: 300, H: 65}
	w.page.Check = &Check{Hole: box}
	if code, err := w.pass(4 * time.Second); code != "" || err != nil || w.shown().Show != signin.ShowCover || w.shown().Until == 0 {
		t.Fatal(code, err, w.shown())
	}
	if !slices.Equal(w.acts, []string{"fill email a@example.test", "fill password test-pass", "fill secret test-key"}) {
		t.Fatal(w.acts)
	}
	// It is out of sight at first, so the page scrolls before it shows.
	w.acts = nil
	w.pass(4 * time.Second)
	if len(w.acts) == 0 || w.acts[0] != "centre" || w.shown().Show != signin.ShowCover {
		t.Fatal(w.acts, w.shown())
	}
	w.acts = nil
	box.Y = 300
	w.page.Check = &Check{Hole: box, Whole: true}
	w.pass(10 * time.Second)
	if s := w.shown(); s.Show != signin.ShowHole || s.Hole != box || !s.Ask || s.Note != "点一下，完成邮箱验证" || len(w.acts) != 0 {
		t.Fatalf("%+v %v", s, w.acts)
	}
	// The person has clicked. The rest happens behind the cover.
	w.page.Check = &Check{Hole: box, Whole: true, Passed: true}
	if w.pass(2 * time.Second); w.shown().Show != signin.ShowCover || !slices.Equal(w.acts, []string{"click submit"}) {
		t.Fatal(w.shown(), w.acts)
	}
	w.page.Check.Passed = false // used up, which is nobody's business now
	w.page.Text = "OpenAI: your code is 482913."
	if code, err := w.pass(2 * time.Second); code != "482913" || err != nil || w.shown().Show != signin.ShowCover {
		t.Fatal(code, err)
	}
	// One that passes by itself is never seen.
	w = newScreen(t)
	w.page.Check = &Check{Hole: box, Whole: true}
	w.pass(4 * time.Second)
	w.page.Check = &Check{Hole: box, Whole: true, Passed: true}
	w.pass(2 * time.Second)
	for _, s := range w.shows {
		if s.Show != signin.ShowCover {
			t.Fatal(s)
		}
	}
}

func TestVisitEndsWithTheAdministrator(t *testing.T) {
	box := &Check{Hole: signin.Rect{W: 300, H: 65}, Whole: true}
	for name, c := range map[string]struct {
		change func(*screen)
		want   error
		within time.Duration
	}{
		"another check":     {func(w *screen) { w.page.Other = true }, errOther, time.Second},
		"nobody clicks":     {func(w *screen) { w.page.Check = box }, errNobody, 90 * time.Second},
		"a check unseen":    {func(w *screen) { w.page.Check = &Check{} }, errOther, 30 * time.Second},
		"another page":      {func(w *screen) { w.page = Page{} }, errChanged, 25 * time.Second},
		"another website":   {func(w *screen) { w.origin = "https://elsewhere.example" }, errChanged, 25 * time.Second},
		"no mail":           {func(w *screen) {}, errNoCode, 70 * time.Second},
		"the same old code": {func(w *screen) { w.v.Used, w.page.Text, w.page.Refresh = []string{"111111"}, "111111", true }, errNoCode, 155 * time.Second},
		"wants more":        {func(w *screen) { w.page.Empty = []string{"otp"} }, errChanged, time.Second},
	} {
		w := newScreen(t)
		c.change(w)
		if code, err := w.pass(c.within); code != "" || !errors.Is(err, c.want) {
			t.Fatal(name, code, err)
		}
		if name == "another website" && len(w.acts) != 0 {
			t.Fatal("gave it something", w.acts)
		}
		if n := strings.Count(strings.Join(w.acts, ","), "click submit"); n > maxPresses {
			t.Fatal(name, "pressed", n, "times")
		}
	}
}

func TestOnlyWhatTheRulesNameIsFilled(t *testing.T) {
	w := newScreen(t)
	w.v.Job.Password, w.v.Job.Secret = "", ""
	w.v.OTP = func(context.Context) (string, error) { return "654321", nil }
	w.page.Fields, w.page.Empty = []string{"email", "otp"}, []string{"email", "otp"}
	w.pass(3 * time.Second)
	if !slices.Equal(w.acts, []string{"fill email a@example.test", "fill otp 654321", "click submit"}) {
		t.Fatal(w.acts)
	}
	if s := (Job{Password: "x"}); strings.Contains(s.String(), "x\"") || s.GoString() != "[REDACTED Job]" {
		t.Fatal(s)
	}
}

// The website goes on showing the mail of an earlier sign-in until the new one
// is there.
func TestOldMailIsNotTaken(t *testing.T) {
	zone := time.FixedZone("", 8*3600)
	at := func(s string) time.Time { v, _ := time.ParseInLocation("2006-01-02 15:04:05", s, zone); return v }
	for text, want := range map[string]string{"12-24 17:05:09": "2026-12-24 17:05:09", "2026/12/24 17:05": "2026-12-24 17:05:59", "收件时间 12月24日 17:05:09": "2026-12-24 17:05:09",
		"2026-12-24T17:05:09Z": "2026-12-24 17:05:09", "-": "", "17:05:09": ""} {
		got, ok := mailTime(text, at("2026-12-24 18:00:00"))
		if ok != (want != "") || ok && !got.Equal(at(want)) {
			t.Error(text, got, ok)
		}
	}
	if got, _ := mailTime("12-31 23:59:00", at("2027-01-01 00:01:00")); !got.Equal(at("2026-12-31 23:59:00")) {
		t.Error(got)
	}

	w := newScreen(t)
	w.v.Job.Site.Time, w.v.Since = "#time", w.now
	w.page.Refresh = true
	show := func(when time.Time) { w.page.Time = when.In(w.now.Location()).Format("01-02 15:04:05") }
	w.page.Text = "111111"
	show(w.now.Add(-5 * time.Minute))
	if code, err := w.pass(40 * time.Second); code != "" || err != nil {
		t.Fatal(code, err)
	}
	w.page.Time = "?"
	if code, err := w.pass(2 * time.Second); code != "" || err != nil {
		t.Fatal(code, err)
	}
	w.page.Text = "222222"
	show(w.now)
	if code, err := w.pass(2 * time.Second); code != "222222" || err != nil {
		t.Fatal(code, err)
	}
}

// A two-step code is good for half a minute, and people take longer to click.
func TestTwoStepCodeIsFilledInLast(t *testing.T) {
	w := newScreen(t)
	box := signin.Rect{W: 300, H: 65}
	w.v.Job.Password, w.v.Job.Secret = "", ""
	w.v.OTP = func(context.Context) (string, error) { return "654321", nil }
	w.page.Fields, w.page.Empty = []string{"email", "otp"}, []string{"email", "otp"}
	w.page.Check = &Check{Hole: box, Whole: true}
	w.pass(50 * time.Second)
	if !slices.Equal(w.acts, []string{"fill email a@example.test"}) || w.shown().Show != signin.ShowHole {
		t.Fatal(w.acts, w.shown())
	}
	w.page.Check.Passed = true
	w.pass(2 * time.Second)
	if !slices.Equal(w.acts, []string{"fill email a@example.test", "fill otp 654321", "click submit"}) {
		t.Fatal(w.acts)
	}
}

// A time that is read wrong, or by the clock of another zone, must not make an
// old mail a new one.
func TestTimeOfAnotherKindIsNotTrusted(t *testing.T) {
	zone := time.FixedZone("", 8*3600)
	now := time.Date(2026, 12, 24, 18, 0, 0, 0, zone)
	v := &Visitor{Job: Job{Site: rules}, Since: now.Add(-time.Minute), clock: func() time.Time { return now }}
	v.Job.Site.Time = "#time"
	for text, want := range map[string]bool{"12-24 17:59:30": true, "12-24 18:04:00": true, // the clock here is slow
		"12-24 17:20:00": false, "12-25 02:00:00": false, "Dec 24, 2026 17:20:00": false, "24/12/2026 17:20:00": false, "Thu, 24 Dec 2026 17:20:00 +0800": false} {
		if v.fresh(Page{Time: text}) != want {
			t.Error(text, !want)
		}
	}
}

// A website can want everything in one field, and take its check away once that
// has passed.
func TestOneLineForEverything(t *testing.T) {
	w := newScreen(t)
	w.v.Job.Site.Email, w.v.Job.Site.Password, w.v.Job.Site.Secret, w.v.Job.Site.Line = "", "", "", "#line"
	raw, _ := json.Marshal(w.v.Job.Site)
	if s, err := ParseSite(raw); err != nil || !s.NeedsPassword() || !s.NeedsSecret() {
		t.Fatal(err)
	}
	w.page = Page{Fields: []string{"line"}, Empty: []string{"line"}, Check: &Check{Hole: signin.Rect{W: 300, H: 65}, Whole: true}}
	w.pass(8 * time.Second)
	if !slices.Equal(w.acts, []string{"fill line a@example.test----test-pass----test-key"}) || w.shown().Show != signin.ShowHole {
		t.Fatal(w.acts, w.shown())
	}
	w.page.Check, w.page.Submit = nil, true
	w.pass(2 * time.Second)
	// The fields go as well, and the mail takes its time.
	w.page = Page{Refresh: true}
	if _, err := w.pass(40 * time.Second); err != nil || w.shown().Show != signin.ShowCover || w.acts[1] != "click submit" || !slices.Contains(w.acts, "click refresh") {
		t.Fatal(err, w.acts)
	}
}

func TestVisitInARealBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	c := browser.Start(t)
	for _, mode := range []string{"automatic", "click", "hidden"} {
		self, hidden := mode == "automatic", mode == "hidden"
		var sent []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				raw, _ := io.ReadAll(r.Body)
				sent = append(sent, string(raw))
				io.WriteString(w, "您的 ChatGPT 代码为 482913")
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, practice.CheckPage("", self))
		}))
		t.Cleanup(srv.Close)
		site := rules
		site.URL = srv.URL + "/"
		tab := c.Open(t, site.URL)
		var holes []signin.Rect
		v := &Visitor{Window: tab, Job: Job{Site: site, HideInfo: hidden, Email: "a@example.test", Password: "test-pass", Secret: "test-key"}, Until: time.Now().Add(time.Minute), Say: func(s signin.Status) {
			if s.Show == signin.ShowHole {
				holes = append(holes, s.Hole)
				if hidden {
					result, _, err := tab.Eval(t.Context(), `String(['email','password','secret'].every(id=>!document.getElementById(id).value))`)
					if err != nil || result != "true" {
						t.Fatal("non-empty form during verification", err)
					}
				}
				// The practice button, as the person in front of the window.
				_, _, _ = tab.Eval(t.Context(), `document.getElementById("fake").click(), ""`)
			}
		}}
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		code, err := v.Run(ctx)
		if err != nil || code != "482913" || len(sent) != 1 || sent[0] != "a@example.test test-pass test-key practice" {
			t.Fatal(self, code, err, sent)
		}
		if hidden {
			result, _, err := tab.Eval(t.Context(), `getComputedStyle(document.documentElement).opacity`)
			if err != nil || result != "0" {
				t.Fatal("filled document is visible", err)
			}
		}
		if self && len(holes) != 0 || !self && (len(holes) == 0 || holes[0].W != 300 || holes[0].H != 65) {
			t.Fatal(self, holes)
		}
	}
}

func TestHiddenVisit(t *testing.T) {
	open := func(t *testing.T) *screen {
		t.Helper()
		w := newScreen(t)
		w.v.Job.HideInfo = true
		w.v.Job.Site = Site{URL: rules.URL, Line: "#line", Submit: "#go", Code: "#mail"}
		w.page = Page{State: "complete", Submit: true, Fields: []string{"line"}, Empty: []string{"line"},
			Check: &Check{Hole: signin.Rect{X: 30, Y: 80, W: 300, H: 65}, Whole: true}}
		if _, err := w.pass(8 * time.Second); err != nil || len(w.acts) != 0 || w.shown().Show != signin.ShowHole {
			t.Fatal("check should be clickable before filling", err)
		}
		return w
	}
	for name, change := range map[string]func(*screen){
		"timeout":  func(*screen) {},
		"resize":   func(w *screen) { w.page.Check.Whole = false },
		"moved":    func(w *screen) { w.page.Check.Hole.Y++ },
		"changed":  func(w *screen) { w.page = Page{} },
		"failed":   func(w *screen) { w.page.Other = true },
		"redirect": func(w *screen) { w.origin = "https://elsewhere.example" },
	} {
		t.Run(name, func(t *testing.T) {
			w := open(t)
			change(w)
			if _, err := w.pass(90 * time.Second); err == nil || len(w.acts) != 0 || w.shown().Show != signin.ShowCover {
				t.Fatal("did not end safely", err)
			}
		})
	}
	w := open(t)
	w.page.Check = nil
	w.pass(2 * time.Second)
	if len(w.acts) != 2 || w.acts[1] != "click submit" || w.shown().Show != signin.ShowCover {
		t.Fatal("check was removed on success")
	}
	for _, again := range []bool{false, true} {
		w := open(t)
		w.page.Check.Passed = true
		w.pass(lookEvery)
		if len(w.acts) != 0 || w.shown().Show != signin.ShowCover {
			t.Fatal("expected cover before first fill")
		}
		w.pass(time.Second)
		if !slices.Equal(w.acts, []string{"fill line a@example.test----test-pass----test-key", "click submit"}) {
			t.Fatal("did not submit")
		}
		w.page.Check.Passed = false
		if !again {
			w.page.Text = "482913"
		}
		code, err := w.pass(time.Minute)
		if again && !errors.Is(err, errOther) || !again && (code != "482913" || err != nil) {
			t.Fatal("unexpected result", err)
		}
		for _, s := range w.shows[2:] {
			if s.Show != signin.ShowCover {
				t.Fatal("reopened the page after filling")
			}
		}
	}
}

func TestHiddenVisitChangedFormInBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	c := browser.Start(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<!doctype html><textarea id="line"></textarea>
<div style="position:fixed;left:0;top:0;width:300px;height:65px"><input type="hidden" name="cf-turnstile-response"></div>
<button id="go">submit</button>`)
	}))
	defer srv.Close()
	tab := c.Open(t, srv.URL+"/")
	v := &Visitor{Window: tab, Job: Job{HideInfo: true, Site: Site{URL: srv.URL, Line: "#line", Submit: "#go"}}, Say: func(s signin.Status) {
		if s.Show != signin.ShowCover {
			t.Fatal("opened on top of an input")
		}
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if _, err := v.Run(ctx); !errors.Is(err, errOther) {
		t.Fatal("overlapping input", err)
	}
}

func TestHiddenSlowFlexibleCheck(t *testing.T) {
	w := newScreen(t)
	w.v.Job.HideInfo = true
	w.page.Submit = false
	if _, err := w.pass(12 * time.Second); err != nil || len(w.acts) > 0 {
		t.Fatal("filled before site ready", err)
	}
	box := signin.Rect{X: 25, Y: 176, W: 455, H: 65}
	w.page.Check = &Check{Hole: box, Whole: true}
	if _, err := w.pass(7 * time.Second); err != nil || w.shown().Hole != box || len(w.acts) > 0 {
		t.Fatal("flexible check unavailable", err)
	}
	w.page.Check = nil
	if _, err := w.pass(7 * time.Second); err != nil || len(w.acts) > 0 || w.shown().Show != signin.ShowCover {
		t.Fatal("did not wait for submit", err)
	}
	w.page.Submit = true
	w.pass(3 * time.Second)
	if len(w.acts) != 4 || w.shown().Show != signin.ShowCover {
		t.Fatal("form not submitted under cover")
	}
}

func TestHiddenWaitsForWebsiteReadiness(t *testing.T) {
	w := newScreen(t)
	w.v.Job.HideInfo = true
	w.page.Submit = false
	w.origin = ""
	wait := func() {
		t.Helper()
		if _, err := w.pass(25 * time.Second); err != nil || len(w.acts) != 0 || w.shown().Show != signin.ShowCover {
			t.Fatal("loading website", err)
		}
	}
	wait()
	w.origin = rules.origin()
	w.page.Check = &Check{}
	wait()
	w.page.Check = nil
	wait()
	w.page.Submit = true
	w.pass(3 * time.Second)
	if len(w.acts) != 4 || w.acts[3] != "click submit" {
		t.Fatal("did not continue after loading")
	}
}

// The HTML already has an enabled submit button. Only the deferred script
// knows that a check must be completed before the form can be submitted.
func TestHiddenWaitsForDeferredScript(t *testing.T) {
	for _, delay := range []time.Duration{600 * time.Millisecond, 3 * time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			w := newScreen(t)
			w.v.Job.HideInfo = true
			w.page.State = "interactive"
			if _, err := w.pass(delay); err != nil || len(w.acts) != 0 {
				t.Fatal("filled before script loaded", err)
			}
			w.page.State = "complete"
			w.page.Submit = false
			w.page.Check = &Check{Hole: signin.Rect{X: 40, Y: 160, W: 455, H: 65}, Whole: true}
			if _, err := w.pass(8 * time.Second); err != nil || w.shown().Show != signin.ShowHole || len(w.acts) != 0 {
				t.Fatal("check unavailable", err)
			}
			w.page.Check.Passed, w.page.Submit = true, true
			w.pass(4 * time.Second)
			if w.shown().Show != signin.ShowCover || len(w.acts) != 4 || w.acts[3] != "click submit" {
				t.Fatal("did not submit under cover")
			}
		})
	}
}
