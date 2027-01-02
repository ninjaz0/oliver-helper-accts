package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// signinCore plays the core. Its sign-in moves on when a test says so.
type signinCore struct {
	mu    sync.Mutex
	now   agent.CardSignin
	calls []string
	err   error // of the next calls
	mail  bool  // codes can be had

	visits  bool     // on a website
	visit   []string // what the shell said about that
	until   time.Time
	cards   store.ExclusiveState
	hold    chan struct{}               // no answer before this is closed
	paused  string                      // why this computer may not use an account
	refuse  error                       // to use the card in the end
	settled func(context.Context) error // like settledCore
	person  []string                    // the cards that somebody has cancelled, with the flow
	spares  []string                    // the cards that nobody has clicked on

	secretErr error // for the password, the code and the website
}

func (c *signinCore) Call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	c.mu.Lock()
	settled := c.settled
	c.mu.Unlock()
	if settled != nil && method == "set_exclusive_current" {
		if err := settled(ctx); err != nil {
			return nil, err
		}
	}
	var p struct {
		ID, Flow, Field, Fault, Visit string
		Leaving, Person, Spare        bool
	}
	_ = json.Unmarshal(raw, &p)
	c.mu.Lock()
	if p.Person {
		c.person = append(c.person, p.ID+" "+p.Flow)
	}
	if p.Spare {
		c.spares = append(c.spares, p.ID)
	}
	c.mu.Unlock()
	if method == "exclusive_login_cancel" {
		p.ID = ""
	}
	if p.Leaving {
		p.ID = "leaving"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if hold := c.hold; hold != nil {
		c.mu.Unlock()
		<-hold
		c.mu.Lock()
	}
	if method != "exclusive_login_status" && method != "get_snapshot" {
		c.calls = append(c.calls, strings.TrimSpace(method+" "+p.ID+p.Field+p.Fault))
	}
	if c.err != nil {
		return nil, c.err
	}
	switch method {
	case "exclusive_login_start":
		c.now = agent.CardSignin{Flow: "f", CardID: p.ID, Phase: agent.SigninPreparing, Mail: c.mail}
	case "exclusive_login_secret":
		if p.Field == "visit" && c.secretErr != nil {
			return nil, c.secretErr
		}
		if p.Field == "visit" {
			return store.ExclusiveSecret{Value: `{"site":{"url":"https://codes.example.test/","email":"#e","submit":"#s","code":"#c"},"email":"a@example.test"}`}, nil
		}
		if p.Field == "mail" && c.visits {
			c.visit = append(c.visit, p.Visit)
			if c.until.IsZero() {
				c.until = time.Now().Add(10 * time.Minute)
			}
			return store.ExclusiveSecret{ExpiresInMs: time.Until(c.until).Milliseconds(), Visit: p.Visit == "able"}, nil
		}
		if p.Field == "mail" {
			return store.ExclusiveSecret{ExpiresInMs: 700}, nil // and then its time is over
		}
		if c.secretErr != nil {
			return nil, c.secretErr
		}
		return store.ExclusiveSecret{Value: "secret-" + p.Field, ExpiresInMs: 20000}, nil
	case "exclusive_login_cancel":
		if p.Leaving && c.now.Phase == agent.SigninSaving {
			break // it saves the login all the same
		}
		c.now.Phase, c.now.Error = agent.SigninFailed, "你取消了登录"
	case "exclusive_login_fail":
		if p.Fault == signin.FaultMail {
			c.now.Phase, c.now.Fault, c.now.Error = agent.SigninFailed, p.Fault, "还没收到邮箱验证码"
			break
		}
		c.now.Phase, c.now.Fault, c.now.NewID, c.now.Error = agent.SigninFailed, p.Fault, "new", "换了一个新账号"
	case "set_exclusive_current":
		if c.refuse != nil {
			return nil, c.refuse
		}
		return agent.LocalSnapshot{}, nil
	case "get_snapshot":
		cards := c.cards
		return agent.LocalSnapshot{ExclusiveState: &cards}, nil
	}
	now := c.now
	now.Paused = c.paused
	return now, nil
}

func (c *signinCore) phase(p string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now.Phase = p
	if p == agent.SigninOpen {
		c.now.Link, c.now.Email = "https://auth.openai.com/x", "a@example.test"
	}
}

// called2 counts, for a caller that holds the lock.
func (c *signinCore) called2(name string, n int) bool {
	for _, call := range c.calls {
		if call == name {
			n--
		}
	}
	return n <= 0
}

func (c *signinCore) called(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.calls, name)
}

type fakeSignin struct {
	happen chan string
	page   string // what every look at the page returns
	origin string
	mu     sync.Mutex
	said   []signin.Status
	shown  int
	closed int
	loads  int
	fills  int
}

func (w *fakeSignin) Eval(_ context.Context, script string) (string, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if strings.Contains(script, `"do":"fill"`) {
		w.fills++
		return `{"ok":true}`, cmp.Or(w.origin, "https://auth.openai.com"), nil
	}
	if w.page == "" {
		return "", "", errors.New("loading")
	}
	return w.page, cmp.Or(w.origin, "https://auth.openai.com"), nil
}
func (w *fakeSignin) load(string)           { w.mu.Lock(); w.loads++; w.mu.Unlock() }
func (w *fakeSignin) say(s signin.Status)   { w.mu.Lock(); w.said = append(w.said, s); w.mu.Unlock() }
func (w *fakeSignin) show()                 { w.mu.Lock(); w.shown++; w.mu.Unlock() }
func (w *fakeSignin) close()                { w.mu.Lock(); w.closed++; w.mu.Unlock() }
func (w *fakeSignin) events() <-chan string { return w.happen }
func (w *fakeSignin) count(n *int) int      { w.mu.Lock(); defer w.mu.Unlock(); return *n }

type signinFixture struct {
	*signinController
	t       *testing.T
	core    *signinCore
	window  *fakeSignin
	refuse  error // opening a window
	mu      sync.Mutex
	browsed string
	copied  string
	opened  []string
	phases  []string
	ends    int
}

func newSigninFixture(t *testing.T) *signinFixture {
	f := &signinFixture{t: t, core: &signinCore{}, window: &fakeSignin{happen: make(chan string, 4)}}
	f.signinController = &signinController{core: f.core,
		open: func(link string) (signinWindow, error) {
			f.mu.Lock()
			f.opened = append(f.opened, link)
			f.mu.Unlock()
			if link != "https://auth.openai.com/x" && link != blankPage {
				t.Error("wrong link", link)
			}
			return f.window, f.refuse
		},
		browse: func(link string) error { f.mu.Lock(); f.browsed = link; f.mu.Unlock(); return nil },
		copy:   func(s string, _ time.Duration) error { f.mu.Lock(); f.copied = s; f.mu.Unlock(); return nil },
		changed: func(s signinState) {
			f.mu.Lock()
			if n := len(f.phases); n == 0 || f.phases[n-1] != s.Phase {
				f.phases = append(f.phases, s.Phase)
			}
			f.mu.Unlock()
		},
		ended: func() { f.mu.Lock(); f.ends++; f.mu.Unlock() },
	}
	t.Cleanup(f.stop)
	return f
}

func (f *signinFixture) wait(phase string) signinState {
	f.t.Helper()
	for until := time.Now().Add(8 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		s := f.current()
		if s.Phase == phase {
			return s
		}
		if time.Now().After(until) {
			f.t.Fatalf("want %s, got %+v", phase, s)
		}
	}
}

func (f *signinFixture) begin() {
	f.t.Helper()
	if err := f.start("card"); err != nil {
		f.t.Fatal(err)
	}
	f.opens("card")
}

// opens waits for the sign-in to a card, and lets its page show.
func (f *signinFixture) opens(id string) {
	f.t.Helper()
	for until := time.Now().Add(8 * time.Second); !f.core.called("exclusive_login_start " + id); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			f.t.Fatal("not started", id)
		}
	}
	f.core.phase(agent.SigninOpen)
}

// An update that is pushed while the window is open waits for it.
func TestUpdateDoesNotInterruptASignIn(t *testing.T) {
	f := newSigninFixture(t)
	signinRemoved(10 * time.Second) // what the tests before have left
	if !f.makeWay(false) {
		t.Fatal("waits for nothing")
	}
	f.begin()
	if f.running() == false || f.makeWay(false) {
		t.Fatal("does not wait while it prepares")
	}
	f.wait("window")
	if f.makeWay(false) || f.window.count(&f.window.closed) != 0 {
		t.Fatal("does not wait for the window")
	}
	signinFolders.Add(1) // the other process on Windows has not ended yet
	time.AfterFunc(100*time.Millisecond, func() { signinFolders.Add(-1) })
	if !f.makeWay(true) || f.running() || f.window.count(&f.window.closed) == 0 || !f.core.called("exclusive_login_cancel leaving") {
		t.Fatal("the window is still there")
	}
	signinFolders.Add(1)
	waits := !f.makeWay(false)
	signinFolders.Add(-1)
	if !waits || !f.makeWay(false) {
		t.Fatal("does not wait for the other process")
	}
}

// Quitting and an update that cannot wait say that nobody has cancelled. Only the
// first reason counts. See TestSigninIsNotCancelledByTheEnd for the whole way.
func TestSigninSaysWhyItEnds(t *testing.T) {
	stop, leave := (*signinController).stop, (*signinController).leave
	force := func(c *signinController) { c.makeWay(true) }
	for name, tc := range map[string]struct {
		ends []func(*signinController)
		says string
	}{
		"cancels":                    {[]func(*signinController){stop}, "exclusive_login_cancel"},
		"quits":                      {[]func(*signinController){leave}, "exclusive_login_cancel leaving"},
		"an update that cannot wait": {[]func(*signinController){force}, "exclusive_login_cancel leaving"},
		"cancels and quits":          {[]func(*signinController){stop, leave}, "exclusive_login_cancel"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSigninFixture(t)
			f.begin()
			f.wait("window")
			f.core.phase(agent.SigninSaving)
			f.wait("saving")
			for _, end := range tc.ends {
				end(f.signinController)
			}
			f.core.said(t, tc.says)
		})
	}
}

// said checks what the core was told about the end, and that it goes on saving if
// nobody has cancelled.
func (c *signinCore) said(t *testing.T, want string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var said []string
	for _, call := range c.calls {
		if strings.HasPrefix(call, "exclusive_login_cancel") {
			said = append(said, call)
		}
	}
	if saves := c.now.Phase == agent.SigninSaving; saves != strings.HasSuffix(want, " leaving") || !slices.Equal(said, []string{want}) {
		t.Fatal("saves:", saves, "said:", said)
	}
}

func TestSigninFromClickToHosting(t *testing.T) {
	f := newSigninFixture(t)
	f.begin()
	f.wait("window")
	// A second click brings the window back, another card has to wait.
	if err := f.start("card"); err != nil || f.window.count(&f.window.shown) != 1 {
		t.Fatal(err, f.window.shown)
	}
	if err := f.start("other"); err == nil {
		t.Fatal("two sign-ins at once")
	}
	f.window.happen <- "password"
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		done := f.copied == "secret-password"
		f.mu.Unlock()
		if done {
			break
		}
	}
	f.core.phase(agent.SigninSaving)
	f.wait("saving")
	f.core.phase(agent.SigninDone)
	f.wait("done")
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		f.mu.Lock()
		phases, copied, ends := slices.Clone(f.phases), f.copied, f.ends
		f.mu.Unlock()
		if ends == 0 && time.Now().Before(until) {
			continue
		}
		if want := []string{"preparing", "window", "saving", "installing", "done"}; !slices.Equal(phases, want) || copied != "secret-password" || ends != 1 {
			t.Fatal(phases, copied, ends)
		}
		break
	}
	if !f.core.called("set_exclusive_current card") || f.core.called("exclusive_login_cancel") || f.window.count(&f.window.closed) == 0 {
		t.Fatal(f.core.calls, f.window.closed)
	}
	f.stop() // the page has shown it
	if f.current() != (signinState{}) {
		t.Fatal(f.current())
	}
}

func TestSigninEndsWithTheWindow(t *testing.T) {
	f := newSigninFixture(t)
	f.begin()
	f.wait("window")
	f.window.happen <- signinClosed
	if s := f.wait("failed"); !strings.Contains(s.Error, "关闭") || !f.core.called("exclusive_login_cancel") || f.core.called("set_exclusive_current card") {
		t.Fatal(s, f.core.calls)
	}
	// Closed after OpenAI had agreed, it still counts.
	f = newSigninFixture(t)
	f.begin()
	f.wait("window")
	f.core.phase(agent.SigninSaving)
	f.window.happen <- signinClosed
	f.core.phase(agent.SigninDone)
	f.wait("done")

	f = newSigninFixture(t)
	f.begin()
	f.wait("window")
	f.stop()
	if !f.core.called("exclusive_login_cancel") || f.window.count(&f.window.closed) == 0 || f.current().Phase != "" {
		t.Fatal(f.core.calls, f.window.closed, f.current())
	}
}

func TestSigninInTheBrowser(t *testing.T) {
	for name, refuse := range map[string]error{"on request": nil, "without a window": errNoSigninWindow} {
		t.Run(name, func(t *testing.T) {
			f := newSigninFixture(t)
			f.refuse = refuse
			f.begin()
			if refuse == nil {
				f.wait("window")
				f.window.happen <- signinBrowser
			}
			s := f.wait("browser")
			f.mu.Lock()
			browsed := f.browsed
			f.mu.Unlock()
			if !s.Ask || s.Note == "" || browsed != "https://auth.openai.com/x" {
				t.Fatal(s, browsed)
			}
			f.core.phase(agent.SigninDone)
			f.wait("done")
		})
	}
}

func TestSigninRefusedAccount(t *testing.T) {
	f := newSigninFixture(t)
	f.window.page = `{"url":"https://auth.openai.com/log-in","state":"complete","heads":["Your account has been deactivated"],"buttons":[{"tag":"button","text":"OK"}]}`
	f.begin()
	// Nobody has to click again: the new card is next. If that one does not work
	// either, a person has to look.
	f.opens("new")
	s := f.wait("failed")
	if !f.core.called("exclusive_login_fail blocked") || s.ID != "new" || s.Error != "换了一个新账号" || f.core.called("exclusive_login_cancel") || f.core.called("set_exclusive_current card") {
		t.Fatal(s, f.core.calls)
	}
	// Too many tries say nothing about the account.
	f = newSigninFixture(t)
	f.window.page = `{"url":"https://auth.openai.com/log-in","state":"complete","alerts":["Too many attempts, try again later"],"fields":[{"type":"email","name":"email"}]}`
	f.begin()
	if s = f.wait("failed"); s.NewID != "" || !strings.Contains(s.Error, "次数过多") || !f.core.called("exclusive_login_cancel") {
		t.Fatal(s, f.core.calls)
	}
}

// goneSignin is a window in a process of its own: that says so when it ends, also
// if this program has closed it.
type goneSignin struct{ *fakeSignin }

func (w goneSignin) close() {
	w.fakeSignin.close()
	select {
	case w.happen <- signinClosed:
	default:
	}
}

// The window of a refused account closes before the server has another one. That
// is not somebody who gives up.
func TestSigninRefusedAccountWhoseWindowEnds(t *testing.T) {
	f := newSigninFixture(t)
	f.window.page = `{"url":"https://auth.openai.com/log-in","state":"complete","heads":["Your account has been deactivated"],"buttons":[{"tag":"button","text":"OK"}]}`
	f.open = func(string) (signinWindow, error) { return goneSignin{f.window}, nil }
	f.begin()
	f.wait("window")
	release := f.core.holdUp()
	defer release()
	f.wait("saving")
	time.Sleep(300 * time.Millisecond)
	release()
	f.opens("new")
}

func TestSigninSurvivesAShortBreak(t *testing.T) {
	f := newSigninFixture(t)
	f.begin()
	f.wait("window")
	f.core.mu.Lock()
	f.core.err = agent.ErrCoreNotReady
	f.core.mu.Unlock()
	time.Sleep(1200 * time.Millisecond)
	f.core.mu.Lock()
	f.core.err = nil
	f.core.mu.Unlock()
	f.core.phase(agent.SigninDone)
	f.wait("done")
}

// Giving up on a request would cut the connection to the core on macOS.
func TestSigninLetsRequestsFinish(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	ended := make(chan error, 1)
	c := &signinController{core: coreCallFunc(func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
		close(entered)
		<-release
		ended <- ctx.Err()
		return nil, nil
	})}
	ctx, cancel := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() { _, _, err := c.secret(ctx, "f", "mail", signin.MailAsk{}); left <- err }()
	<-entered
	cancel()
	select {
	case err := <-left:
		if err == nil {
			t.Fatal("no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waits for an answer that nobody needs")
	}
	close(release)
	if err := <-ended; err != nil {
		t.Fatal("the request was cut off", err)
	}
}

type coreCallFunc func(context.Context, string, json.RawMessage) (any, error)

func (f coreCallFunc) Call(ctx context.Context, m string, raw json.RawMessage) (any, error) {
	return f(ctx, m, raw)
}

// One click is enough for all cards that shall take over by themselves.
func TestSigninGoesOnWithTheOtherCards(t *testing.T) {
	f := newSigninFixture(t)
	f.core.cards = store.ExclusiveState{ExclusiveAutoSwitch: true, ExclusiveAccounts: []store.ExclusiveCard{
		{ID: "card", Status: "assigned", Login: store.LoginDevice}, {ID: "second", Status: "assigned", Login: store.LoginRequired},
		{ID: "bad", Status: "fault"}, {ID: "third", Status: "assigned", Login: store.LoginBroken}}}
	f.begin()
	f.wait("window")
	f.core.phase(agent.SigninDone)
	for _, id := range []string{"second", "third"} {
		f.opens(id)
		f.wait("window")
		if s := f.current(); s.ID != id {
			t.Fatal(s)
		}
		f.core.phase(agent.SigninDone)
	}
	f.wait("done")
	if !f.core.called("set_exclusive_current card") || f.core.called("set_exclusive_current second") || f.core.called("exclusive_login_start bad") {
		t.Fatal(f.core.calls)
	}

	// OpenAI refuses the other card. Its replacement needs no click either.
	f = newSigninFixture(t)
	f.core.cards = store.ExclusiveState{ExclusiveAutoSwitch: true, ExclusiveAccounts: []store.ExclusiveCard{{ID: "second", Status: "assigned", Login: store.LoginRequired}}}
	f.begin()
	f.wait("window")
	f.window.page = `{"url":"https://auth.openai.com/log-in","state":"complete","heads":["Your account has been deactivated"],"buttons":[{"tag":"button","text":"OK"}]}`
	f.core.phase(agent.SigninDone)
	f.opens("second")
	f.opens("new")
	f.core.phase(agent.SigninDone)
	f.wait("done")
	if !f.core.called("exclusive_login_fail blocked") || f.core.called("set_exclusive_current new") {
		t.Fatal(f.core.calls)
	}

	// Only the others, after cards were allowed to switch by themselves.
	f = newSigninFixture(t)
	f.core.cards = store.ExclusiveState{ExclusiveAutoSwitch: true, ExclusiveAccounts: []store.ExclusiveCard{{ID: "second", Status: "assigned", Login: store.LoginRequired}}}
	if err := f.start(""); err != nil {
		t.Fatal(err)
	}
	f.opens("second")
	f.wait("window")
	f.window.happen <- signinClosed
	if s := f.wait("failed"); !strings.Contains(s.Error, "另一个账号没有登录成功") || f.core.called("set_exclusive_current second") {
		t.Fatal(s, f.core.calls)
	}
}

func TestSigninComesForwardWhenSomebodyIsNeeded(t *testing.T) {
	f := newSigninFixture(t)
	f.window.page = `{"url":"https://auth.openai.com/log-in","title":"Just a moment...","state":"complete"}`
	f.begin()
	// Most checks pass by themselves, so nobody is called at once.
	for until := time.Now().Add(5 * time.Second); f.current().Step != signin.StepCheck; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal(f.current())
		}
	}
	if f.window.count(&f.window.shown) != 0 {
		t.Fatal("came forward for a check that may pass by itself")
	}
	for until := time.Now().Add(25 * time.Second); !f.current().Ask; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal(f.current())
		}
	}
	time.Sleep(1500 * time.Millisecond)
	if n := f.window.count(&f.window.shown); n != 1 {
		t.Fatal("came forward", n, "times")
	}
}

// The buttons on the cover of the window.
func TestSigninCoverButtons(t *testing.T) {
	f := newSigninFixture(t)
	f.begin()
	f.wait("window")
	f.window.happen <- signinRetry
	for until := time.Now().Add(5 * time.Second); f.window.count(&f.window.loads) != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("does not open the page again")
		}
	}
	f.window.happen <- signinCancel
	for until := time.Now().Add(5 * time.Second); f.running() || f.current() != (signinState{}); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("goes on, or leaves something behind", f.current())
		}
	}
	if !f.core.called("exclusive_login_cancel") || f.window.count(&f.window.closed) != 1 {
		t.Fatal(f.core.calls, f.window.closed)
	}
}

// No code came by email in time. The window stays, and another try begins anew.
func TestSigninOffersAnotherTry(t *testing.T) {
	f := newSigninFixture(t)
	f.window.page = `{"url":"https://auth.openai.com/email-verification","state":"complete","born":5,"text":"检查您的收件箱",
 "fields":[{"i":0,"type":"text","name":"code","ac":"one-time-code","max":6}],"buttons":[{"i":0,"tag":"button","type":"submit","text":"继续"}]}`
	f.core.mail = true
	f.begin()
	late := func(tries int) {
		t.Helper()
		for until := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			f.core.mu.Lock()
			starts := 0
			for _, c := range f.core.calls {
				if c == "exclusive_login_start card" {
					starts++
				}
			}
			f.core.mu.Unlock()
			if s := f.current(); s.Show == signin.ShowLate && starts == tries {
				if s.Step != "还没收到验证码" || !s.Ask || s.Phase != "window" {
					t.Fatalf("%+v", s)
				}
				return
			}
			if time.Now().After(until) {
				t.Fatalf("%+v after %d tries", f.current(), starts)
			}
		}
	}
	late(1)
	if !f.core.called("exclusive_login_fail mail") || f.window.count(&f.window.closed) != 0 {
		t.Fatal(f.core.calls)
	}
	waited := false
	f.window.mu.Lock()
	for _, s := range f.window.said {
		waited = waited || s.Step == signin.StepMailWait && s.Until > 0
	}
	f.window.mu.Unlock()
	if !waited {
		t.Fatal("no time shown")
	}
	f.window.happen <- signinRetry
	for until := time.Now().Add(5 * time.Second); f.window.count(&f.window.loads) == 0; time.Sleep(20 * time.Millisecond) {
		f.core.mu.Lock()
		begun := f.core.now.Phase == agent.SigninPreparing
		f.core.mu.Unlock()
		if begun {
			f.core.phase(agent.SigninOpen)
		}
		if time.Now().After(until) {
			t.Fatal("does not begin again")
		}
	}
	// The page of the first try still shows, so nothing happens on it until the
	// window has another one.
	f.window.mu.Lock()
	n := len(f.window.said)
	f.window.mu.Unlock()
	time.Sleep(3 * time.Second)
	f.window.mu.Lock()
	for _, s := range f.window.said[n:] {
		if s.Step == signin.StepMailWait {
			t.Error("works on the old page")
		}
	}
	f.window.mu.Unlock()
	f.window.happen <- signinClosed
	if s := f.wait("failed"); s.Error == "" {
		t.Fatalf("%+v", s)
	}
}

// OpenAI has agreed and the core gets the login: the window is not needed.
func TestSigninClosedAtTheEnd(t *testing.T) {
	f := newSigninFixture(t)
	f.window.page = `{"url":"http://localhost:1455/auth/callback","state":"complete"}`
	f.window.origin = "http://localhost:1455"
	f.begin()
	for until := time.Now().Add(8 * time.Second); f.current().Step != signin.StepFinish; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("%+v", f.current())
		}
	}
	f.window.happen <- signinClosed
	time.Sleep(1200 * time.Millisecond)
	if s := f.current(); s.Phase != "saving" {
		t.Fatalf("gave up: %+v", s)
	}
	f.core.phase(agent.SigninDone)
	f.wait("done")
}

// The core does not answer at the moment the window is closed.
func TestSigninClosedWhileTheCoreIsAway(t *testing.T) {
	f := newSigninFixture(t)
	f.begin()
	f.wait("window")
	f.core.mu.Lock()
	f.core.err = errors.New("no answer")
	f.core.mu.Unlock()
	f.window.happen <- signinClosed
	time.Sleep(700 * time.Millisecond)
	f.core.mu.Lock()
	f.core.err = nil
	f.core.mu.Unlock()
	if s := f.wait("failed"); !strings.Contains(s.Error, "关闭") {
		t.Fatalf("%+v", s)
	}
}

const mailPageJSON = `{"url":"https://auth.openai.com/email-verification","state":"complete","born":5,"text":"检查您的收件箱",
 "fields":[{"i":0,"type":"text","name":"code","ac":"one-time-code","max":6}],"buttons":[{"i":0,"tag":"button","type":"submit","text":"继续"}]}`

// visitFixture signs in to an account whose mail is on a website.
func visitFixture(t *testing.T, page string) (*signinFixture, *fakeSignin) {
	f := newSigninFixture(t)
	f.window.page = mailPageJSON
	site := &fakeSignin{happen: make(chan string, 4), origin: "https://codes.example.test", page: page}
	f.open = func(link string) (signinWindow, error) {
		if link == "https://codes.example.test/" {
			return site, nil
		}
		return f.window, nil
	}
	f.core.mail, f.core.visits = true, true
	f.begin()
	return f, site
}

func (f *signinFixture) eventually(what string, ok func() bool) {
	f.t.Helper()
	for until := time.Now().Add(12 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			f.t.Fatal(what, f.current())
		}
	}
}

func TestSigninLooksForTheCodeOnTheWebsite(t *testing.T) {
	f, site := visitFixture(t, `{"state":"complete","fields":["email"],"submit":true,"text":"您的代码为 482913"}`)
	f.eventually("no code filled in", func() bool { return f.window.count(&f.window.fills) > 0 })
	if site.count(&site.closed) != 1 || f.window.count(&f.window.closed) != 0 {
		t.Fatal("the website is still open, or the sign-in is not")
	}
	// OpenAI did not take it: the page asks again. The website has nothing newer.
	f.eventually("never gives up on the website", func() bool {
		f.core.mu.Lock()
		defer f.core.mu.Unlock()
		return f.core.called2("exclusive_login_secret visit", 2)
	})
}

func TestSigninWithoutTheWebsite(t *testing.T) {
	f, site := visitFixture(t, `{"state":"complete","other":true}`)
	f.eventually("does not tell the server", func() bool {
		f.core.mu.Lock()
		defer f.core.mu.Unlock()
		return len(f.core.visit) > 0 && f.core.visit[len(f.core.visit)-1] == "failed"
	})
	if s := f.current(); s.Step != signin.StepMailWait || s.Phase != "window" || site.count(&site.closed) != 1 {
		t.Fatalf("%+v", s)
	}
	f.core.mu.Lock()
	again := f.core.called2("exclusive_login_secret visit", 2)
	f.core.mu.Unlock()
	if again {
		t.Fatal("tries a website that does not work once more")
	}
}

// The address is bad just when the website shall be opened. That is no failure of
// the website: it is asked once the address is good again.
func TestSigninAsksForTheWebsiteAgain(t *testing.T) {
	f := newSigninFixture(t)
	f.window.page = mailPageJSON
	site := &fakeSignin{happen: make(chan string, 4), origin: "https://codes.example.test", page: `{"state":"complete","fields":["email"],"submit":true,"text":"您的代码为 482913"}`}
	f.open = func(link string) (signinWindow, error) {
		if link == "https://codes.example.test/" {
			return site, nil
		}
		return f.window, nil
	}
	f.core.mail, f.core.visits = true, true
	f.core.secretErr = errors.New("当前 IP 在中国大陆，换到支持的地区后自动继续登录")
	f.begin()
	f.eventually("does not ask", func() bool { return f.core.called("exclusive_login_secret visit") })
	f.eventually("does not ask often enough", func() bool {
		f.core.mu.Lock()
		defer f.core.mu.Unlock()
		return f.core.called2("exclusive_login_secret visit", maxVisits+1)
	})
	f.core.mu.Lock()
	f.core.secretErr = nil
	said := slices.Clone(f.core.visit)
	f.core.mu.Unlock()
	if slices.Contains(said, "failed") {
		t.Fatal("blames the website", said)
	}
	f.eventually("no code filled in", func() bool { return f.window.count(&f.window.fills) > 0 })
}

// Once the second window is gone, nobody is asked to click in it any more.
func TestSigninForgetsTheCheckOfTheWebsite(t *testing.T) {
	f, site := visitFixture(t, `{"state":"complete","check":{"hole":{"x":9,"y":9,"w":300,"h":65},"whole":true}}`)
	f.eventually("no check", func() bool { return f.current().Show == signin.ShowHole })
	site.happen <- signinClosed
	f.eventually("the window stays", func() bool { return site.count(&site.closed) == 1 })
	f.eventually("still wants a click", func() bool {
		s := f.current()
		return s.Phase == "window" && s.Step == signin.StepMailWait && !s.Ask && s.Until > 0
	})
}

// Cancelling in the second window ends all of it.
func TestSigninCancelledOnTheWebsite(t *testing.T) {
	f, site := visitFixture(t, `{"state":"complete","fields":["email"]}`)
	f.eventually("no website", func() bool { site.mu.Lock(); defer site.mu.Unlock(); return len(site.said) > 0 })
	site.happen <- signinCancel
	f.eventually("goes on", func() bool {
		return !f.running() && site.count(&site.closed) == 1 && f.window.count(&f.window.closed) == 1
	})
}

func (c *signinCore) holdUp() (release func()) {
	hold := make(chan struct{})
	c.mu.Lock()
	c.hold = hold
	c.mu.Unlock()
	return sync.OnceFunc(func() {
		c.mu.Lock()
		c.hold = nil
		c.mu.Unlock()
		close(hold)
	})
}

// The core can take long to answer. The window still does what it is told.
func TestSigninWindowDoesNotWaitForTheCore(t *testing.T) {
	quick := func(f *signinFixture) {
		t.Helper()
		begun := time.Now()
		f.window.happen <- signinClosed
		if s := f.wait("failed"); !strings.Contains(s.Error, "关闭") || time.Since(begun) > closeLimit+2*time.Second {
			t.Fatalf("%+v after %s", s, time.Since(begun))
		}
	}
	f := newSigninFixture(t)
	f.begin()
	f.wait("window")
	release := f.core.holdUp()
	defer release()
	time.Sleep(2 * signinTick) // it is asked, and does not answer
	quick(f)

	f = newSigninFixture(t)
	f.window.page = `{"url":"https://auth.openai.com/email-verification","state":"complete","born":5,"text":"检查您的收件箱",
 "fields":[{"i":0,"type":"text","name":"code","ac":"one-time-code","max":6}],"buttons":[{"i":0,"tag":"button","type":"submit","text":"继续"}]}`
	f.core.mail = true
	f.begin()
	for until := time.Now().Add(15 * time.Second); f.current().Show != signin.ShowLate; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("%+v", f.current())
		}
	}
	release = f.core.holdUp()
	defer release()
	f.window.happen <- signinRetry
	for until := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		f.window.mu.Lock()
		last := f.window.said[len(f.window.said)-1]
		f.window.mu.Unlock()
		if last.Show == signin.ShowCover && f.current().Show == signin.ShowCover {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("the button does nothing: %+v", last)
		}
	}
	quick(f)
	// What the core has begun by then is not left open.
	release()
	for until := time.Now().Add(5 * time.Second); !f.core.called("exclusive_login_cancel"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal(f.core.calls)
		}
	}
}

const pausedText = "停用时 IP 评分 41，低于 60。换 IP 后自动恢复。"

func (c *signinCore) pause(text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paused = text
}

// The computer may not use an account any more while the window is open. It says
// why, and neither goes on nor blames the account.
func TestSigninStopsWhilePaused(t *testing.T) {
	begin := func() *signinFixture {
		t.Helper()
		f := newSigninFixture(t)
		f.window.page = `{"url":"https://auth.openai.com/log-in","state":"complete","fields":[{"type":"email","name":"email"}],"buttons":[{"tag":"button","type":"submit","text":"继续"}]}`
		f.begin()
		f.wait("window")
		f.core.pause(pausedText)
		f.eventually("does not say why", func() bool {
			s := f.current()
			return s.Phase == "window" && s.Show == signin.ShowPause && s.Note == pausedText && s.Ask
		})
		if !f.core.called("exclusive_login_cancel") || f.core.called("exclusive_login_fail mail") || f.window.count(&f.window.closed) != 0 || f.window.count(&f.window.shown) != 1 {
			t.Fatal(f.core.calls)
		}
		return f
	}
	f := begin()
	time.Sleep(1500 * time.Millisecond)
	f.window.mu.Lock()
	last := f.window.said[len(f.window.said)-1]
	f.window.mu.Unlock()
	if last.Show != signin.ShowPause {
		t.Fatalf("goes on: %+v", last)
	}
	f.window.happen <- signinCancel
	f.eventually("leaves something behind", func() bool { return !f.running() && f.current() == (signinState{}) })

	// The button to sign in is there again once the pause is over.
	f = begin()
	f.core.pause("")
	f.eventually("still says so", func() bool {
		return !f.running() && f.current() == (signinState{}) && f.window.count(&f.window.closed) == 1
	})
}

// The window closes by itself after the pause. Somebody who signs in again right
// then, while the app comes to the front, keeps the new sign-in.
func TestSigninAgainAfterThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSigninFixture(t)
		f.window.page = `{"url":"https://auth.openai.com/log-in","state":"complete","fields":[{"type":"email","name":"email"}],"buttons":[{"tag":"button","type":"submit","text":"继续"}]}`
		f.ended = func() { time.Sleep(50 * time.Millisecond) }
		f.begin()
		f.wait("window")
		f.core.pause(pausedText)
		f.eventually("does not say why", func() bool { return f.current().Show == signin.ShowPause })
		f.core.pause("")
		f.eventually("still says so", func() bool { return !f.running() })
		if err := f.start("card"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		if s := f.current(); !f.running() || s.ID != "card" || s.Phase != "preparing" {
			t.Fatalf("%+v", s)
		}
	})
}

// OpenAI has agreed, or is asked to. The login is stored, but not used.
func TestSigninEndsProperlyWhilePaused(t *testing.T) {
	for name, page := range map[string]string{
		"agreed": `{"url":"http://localhost:1455/auth/callback","state":"complete"}`,
		"asked":  `{"url":"https://auth.openai.com/sign-in-with-chatgpt/codex/consent","state":"complete","buttons":[{"tag":"button","type":"submit","text":"继续"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newSigninFixture(t)
			f.window.page = page
			if name == "agreed" {
				f.window.origin = "http://localhost:1455"
			}
			f.begin()
			f.eventually("does not get there", func() bool { s := f.current().Step; return s == signin.StepFinish || s == signin.StepConsent })
			f.core.mu.Lock()
			f.core.refuse = errors.New("当前 IP 评分低于 60，换 IP 后再试")
			f.core.mu.Unlock()
			f.core.pause(pausedText)
			time.Sleep(1500 * time.Millisecond)
			if s := f.current(); s.Show == signin.ShowPause || f.core.called("exclusive_login_cancel") {
				t.Fatalf("gave up: %+v", s)
			}
			f.core.phase(agent.SigninSaving)
			f.wait("saving")
			f.core.phase(agent.SigninDone)
			if s := f.wait("failed"); s.Error != "账号已登录好，还没有上号。当前 IP 评分低于 60，换 IP 后再试" {
				t.Fatal(s.Error)
			}
		})
	}
}

// Over a slow connection the page takes long to agree. What follows is not cut
// short for that: OpenAI has given the login away by then.
func TestSigninAgreedLateWhilePaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSigninFixture(t)
		f.window.page = `{"url":"https://auth.openai.com/sign-in-with-chatgpt/codex/consent","state":"complete","buttons":[{"tag":"button","type":"submit","text":"继续"}]}`
		f.begin()
		f.eventually("does not get there", func() bool { return f.current().Step == signin.StepConsent })
		f.core.pause(pausedText)
		time.Sleep(22 * time.Second)
		f.window.mu.Lock()
		f.window.page, f.window.origin = `{"url":"http://localhost:1455/auth/callback","state":"complete"}`, "http://localhost:1455"
		f.window.mu.Unlock()
		time.Sleep(20 * time.Second)
		if s := f.current(); s.Show == signin.ShowPause || f.core.called("exclusive_login_cancel") {
			t.Fatalf("gave up: %+v", s)
		}
		// It does not go on for ever either.
		time.Sleep(15 * time.Second)
		if s := f.current(); s.Show != signin.ShowPause || !f.core.called("exclusive_login_cancel") {
			t.Fatalf("goes on: %+v", s)
		}
	})
}

// The proxy goes away right when OpenAI has agreed. The card is used as soon as
// the address is good again, and any other refusal counts at once.
func TestSigninWaitsForAGoodAddress(t *testing.T) {
	const place = "当前 IP 在中国大陆，换到支持的地区后再试"
	tick, soon, late := blinkTick, chooseSoon, chooseLate
	blinkTick, chooseSoon, chooseLate = 20*time.Millisecond, 100*time.Millisecond, 900*time.Millisecond
	defer func() { blinkTick, chooseSoon, chooseLate = tick, soon, late }()
	agreed := func(err error) *signinFixture {
		t.Helper()
		f := newSigninFixture(t)
		f.begin()
		f.wait("window")
		f.core.mu.Lock()
		f.core.refuse = err
		f.core.mu.Unlock()
		f.core.phase(agent.SigninDone)
		return f
	}
	f := agreed(errors.New(place))
	f.eventually("does not say why", func() bool {
		s := f.current()
		return s.Phase == "installing" && s.Step == "等待换 IP" && s.Note == "当前 IP 在中国大陆，换到支持的地区后自动上号" && s.Ask
	})
	// Every refusal is slow. It says the same all the time.
	for range 3 {
		release := f.core.holdUp()
		for from := time.Now(); time.Since(from) < 400*time.Millisecond; time.Sleep(5 * time.Millisecond) {
			if s := f.current(); s.Step != "等待换 IP" || !s.Ask {
				t.Fatalf("changes its mind: %+v", s)
			}
		}
		release()
		time.Sleep(50 * time.Millisecond)
	}
	// The answer to the good address takes its time, as with a restart of ChatGPT.
	hold := make(chan struct{})
	f.core.mu.Lock()
	f.core.refuse, f.core.hold = nil, hold
	f.core.mu.Unlock()
	f.eventually("still waits", func() bool {
		s := f.current()
		return s.Step == "登录成功，正在上号" && s.Note == "" && !s.Ask
	})
	f.core.mu.Lock()
	f.core.hold = nil
	f.core.mu.Unlock()
	close(hold)
	if s := f.wait("done"); s.Error != "" || s.Note != "" {
		t.Fatalf("%+v", s)
	}
	for _, other := range []string{"当前 IP 评分低于 60，换 IP 后再试", "账号已移除"} {
		f = agreed(errors.New(other))
		if s := f.wait("failed"); s.Error != "账号已登录好，还没有上号。"+other {
			t.Fatalf("%+v", s)
		}
		f.core.mu.Lock()
		if f.core.called2("set_exclusive_current card", 2) {
			t.Fatal("asks again", f.core.calls)
		}
		f.core.mu.Unlock()
	}
	// Somebody who has seen enough can stop it, also while the server is asked.
	for _, asking := range []bool{false, true} {
		f = agreed(errors.New(place))
		f.eventually("does not wait", func() bool { return f.current().Ask })
		if asking {
			defer f.core.holdUp()()
			time.Sleep(50 * time.Millisecond)
		}
		from := time.Now()
		f.stop()
		if f.running() || f.current() != (signinState{}) || time.Since(from) > time.Second {
			t.Fatal("goes on", asking, f.current(), time.Since(from))
		}
	}
}

// The window says the same while the server gives nothing for the address, and
// goes on as soon as it does. Somebody at work on the page is left alone.
func TestSigninWindowWaitsForAGoodAddress(t *testing.T) {
	const why = "当前 IP 在中国大陆，换到支持的地区后自动继续登录"
	f := newSigninFixture(t)
	f.window.page = `{"url":"https://auth.openai.com/log-in/password","state":"complete","fields":[{"type":"password","name":"current-password"}],"buttons":[{"tag":"button","type":"submit","text":"继续"}]}`
	f.core.secretErr = errors.New(why)
	f.begin()
	f.eventually("does not say what it waits for", func() bool {
		s := f.current()
		return s.Phase == "window" && s.Step == "等待换 IP" && s.Note == why && s.Ask && s.Show == signin.ShowPause
	})
	f.core.mu.Lock()
	f.core.secretErr = nil
	f.core.mu.Unlock()
	f.eventually("does not go on", func() bool {
		s := f.current()
		return s.Phase == "window" && s.Show == signin.ShowCover && !s.Ask && s.Note == ""
	})
	for _, s := range []signin.Status{{Step: "x", Note: why, Show: signin.ShowPage}, {Step: "x", Note: why, Ask: true}, {Step: "x", Note: "网络连接失败"}} {
		if waitsForPlace(s) != s {
			t.Fatal("changes", s)
		}
	}
}

// The other cards are only signed in to. If one is refused, whoever goes on with
// it must not find it in use.
func TestSigninKnowsASpareCard(t *testing.T) {
	f := newSigninFixture(t)
	f.core.cards = store.ExclusiveState{ExclusiveAutoSwitch: true, ExclusiveAccounts: []store.ExclusiveCard{{ID: "other", Status: "assigned", Login: store.LoginRequired}}}
	f.begin()
	if f.current().Spare {
		t.Fatal("the chosen card is none")
	}
	f.core.phase(agent.SigninDone)
	refused := func(times int) {
		t.Helper()
		// The core has to have begun with it, or that comes after the refusal.
		f.eventually("not the other card", func() bool {
			f.core.mu.Lock()
			defer f.core.mu.Unlock()
			return f.core.called2("exclusive_login_start other", times)
		})
		if id := f.current().ID; id != "other" {
			t.Fatal(id)
		}
		f.core.mu.Lock()
		f.core.now.Phase, f.core.now.Error = agent.SigninFailed, "当前 IP 评分 41，低于 60。换 IP 后再上号。"
		f.core.mu.Unlock()
		if s := f.wait("failed"); !s.Spare || s.ID != "other" {
			t.Fatalf("%+v", s)
		}
	}
	refused(1)
	// This is how the page goes on.
	if err := f.start(""); err != nil {
		t.Fatal(err)
	}
	refused(2)
	f.core.mu.Lock()
	defer f.core.mu.Unlock()
	if f.core.called2("set_exclusive_current other", 1) || !f.core.called2("set_exclusive_current card", 1) {
		t.Fatal(f.core.calls)
	}
}

// Each pause counts from its own beginning. Several short ones do not add up.
func TestSigninOverSeveralPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSigninFixture(t)
		f.refuse = errNoSigninWindow
		f.begin()
		f.wait("browser")
		for range 4 {
			f.core.pause(pausedText)
			time.Sleep(7 * time.Second)
			f.core.pause("")
			time.Sleep(2 * time.Second)
		}
		if s := f.current(); s.Phase != "browser" || f.core.called("exclusive_login_cancel") {
			t.Fatalf("gave up: %+v", s)
		}
	})
}

// Without the window, the card says why. Nothing waits for a window that is gone.
func TestSigninClosedWhilePaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSigninFixture(t)
		f.window.page, f.window.origin = `{"url":"http://localhost:1455/auth/callback","state":"complete"}`, "http://localhost:1455"
		f.begin()
		f.eventually("does not get there", func() bool { return f.current().Step == signin.StepFinish })
		f.core.pause(pausedText)
		time.Sleep(10 * time.Second)
		f.window.happen <- signinClosed
		time.Sleep(15 * time.Second)
		if f.core.called("exclusive_login_cancel") {
			t.Fatal("gave up", f.current())
		}
		time.Sleep(20 * time.Second)
		if s := f.current(); f.running() || s.Phase != "failed" || s.Error != pausedText {
			t.Fatalf("%+v", s)
		}
	})
}

// Nobody sees how far a sign-in in the browser is, so it gets a moment.
func TestSigninInTheBrowserWhilePaused(t *testing.T) {
	f := newSigninFixture(t)
	f.refuse = errNoSigninWindow
	f.begin()
	f.wait("browser")
	f.core.pause(pausedText)
	time.Sleep(3 * time.Second)
	if s := f.current(); s.Phase != "browser" {
		t.Fatalf("%+v", s)
	}
	f.eventually("goes on for ever", func() bool { s := f.current(); return s.Phase == "failed" && s.Error == pausedText })
}

// Why a sign-in failed names an account. Whoever signs in to ACCTS next, on the
// same computer, must not read that.
func TestSigninBelongsToOneUser(t *testing.T) {
	for _, method := range []string{"logout", "logout_if_match", "reset_identity", "login", "login_at_server", "register", "register_at_server"} {
		b, core, _ := newTestBridge(t)
		var told []signinState
		b.signin.changed = func(s signinState) { told = append(told, s) }
		b.signin.set(func(s *signinState) {
			*s = signinState{ID: "card", Phase: "failed", Error: "用 a@example.test 登录"}
		})
		if _, err := bcall(t, b, "get_snapshot", ""); err != nil || b.signin.current().Phase != "failed" {
			t.Fatal(err, b.signin.current())
		}
		left := signinState{}
		core.hook = func(string) { left = b.signin.current() }
		if _, err := bcall(t, b, method, `{"expectedVersion":"v"}`); err != nil {
			t.Fatal(method, err)
		}
		if b.signin.current() != (signinState{}) || len(told) != 2 || told[1] != (signinState{}) {
			t.Fatal(method, b.signin.current(), told)
		}
		// The new user is shown before the call returns.
		if strings.HasPrefix(method, "login") && left != (signinState{}) {
			t.Fatal(method, "shown to the next user", left)
		}
	}
	// One that did not sign out goes on.
	b, core, _ := newTestBridge(t)
	core.errs["logout_if_match"] = errors.New("请先归还")
	b.signin.set(func(s *signinState) { *s = signinState{ID: "card", Phase: "window"} })
	if _, err := bcall(t, b, "logout_if_match", `{"expectedVersion":"v"}`); err == nil || b.signin.current().Phase != "window" {
		t.Fatal(err, b.signin.current())
	}
}

func (c *signinCore) change(do func(*agent.CardSignin)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	do(&c.now)
}

func (f *signinFixture) links() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.opened)
}

// Preparing OpenAI's page takes seconds on some computers. The window is there
// meanwhile, and can be closed.
func TestSigninWindowComesBeforeThePage(t *testing.T) {
	prepare := func() *signinFixture {
		t.Helper()
		f := newSigninFixture(t)
		if err := f.start("card"); err != nil {
			t.Fatal(err)
		}
		f.eventually("not started", func() bool { return f.core.called("exclusive_login_start card") })
		return f
	}
	f := prepare()
	time.Sleep(3 * signinTick)
	if len(f.links()) != 0 {
		t.Fatal("before the server agrees")
	}
	f.core.change(func(s *agent.CardSignin) { s.Accepted = true })
	f.eventually("no window", func() bool { return f.current().Phase == "window" })
	if got := f.links(); !slices.Equal(got, []string{blankPage}) || f.window.count(&f.window.loads) != 0 {
		t.Fatal(got)
	}
	f.core.phase(agent.SigninOpen)
	f.eventually("the page does not open", func() bool { return f.window.count(&f.window.loads) == 1 })
	if got := f.links(); len(got) != 1 || f.window.count(&f.window.closed) != 0 {
		t.Fatal("another window", got)
	}

	f = prepare()
	f.core.change(func(s *agent.CardSignin) { s.Accepted = true })
	f.eventually("no window", func() bool { return f.current().Phase == "window" })
	f.window.happen <- signinClosed
	if s := f.wait("failed"); !strings.Contains(s.Error, "关闭") {
		t.Fatalf("%+v", s)
	}
	f.eventually("goes on", func() bool { return f.core.called("exclusive_login_cancel") })

	// No page after all: the window goes, and the card says why.
	f = prepare()
	f.core.change(func(s *agent.CardSignin) { s.Accepted = true })
	f.eventually("no window", func() bool { return f.current().Phase == "window" })
	f.core.change(func(s *agent.CardSignin) { s.Phase, s.Error = agent.SigninFailed, "本机 1455 端口被占用" })
	if s := f.wait("failed"); s.Error != "本机 1455 端口被占用" || f.window.count(&f.window.closed) != 1 {
		t.Fatalf("%+v", s)
	}

	// Without a window the browser takes over, and nobody tries twice.
	f = newSigninFixture(t)
	f.refuse = errNoSigninWindow
	if err := f.start("card"); err != nil {
		t.Fatal(err)
	}
	f.eventually("not started", func() bool { return f.core.called("exclusive_login_start card") })
	f.core.change(func(s *agent.CardSignin) { s.Accepted = true })
	f.eventually("no try", func() bool { return len(f.links()) == 1 })
	time.Sleep(3 * signinTick)
	f.core.phase(agent.SigninOpen)
	f.wait("browser")
	if got := f.links(); len(got) != 1 {
		t.Fatal(got)
	}
}

// The server has not heard of the login yet. That is not a failure of the
// account, and a click later on needs no window.
func TestSigninThatIsKept(t *testing.T) {
	const kept = "登录成功了，但暂时连不上服务器。联网后会自动完成，不用重新登录"
	f := newSigninFixture(t)
	f.begin()
	f.wait("window")
	f.core.change(func(s *agent.CardSignin) { s.Phase, s.Error, s.Kept = agent.SigninFailed, kept, true })
	if s := f.wait("failed"); !s.Kept || s.Error != kept || f.core.called("set_exclusive_current card") {
		t.Fatalf("%+v", s)
	}
	// Now the server takes it. OpenAI's page does not open again.
	opened := len(f.links())
	f.core.mu.Lock()
	f.core.calls = nil
	f.core.mu.Unlock()
	if err := f.start("card"); err != nil {
		t.Fatal(err)
	}
	f.eventually("not started", func() bool { return f.core.called("exclusive_login_start card") })
	f.core.change(func(s *agent.CardSignin) { s.Phase, s.Error, s.Kept = agent.SigninDone, "", false })
	if s := f.wait("done"); s.Kept || !f.core.called("set_exclusive_current card") || len(f.links()) != opened {
		t.Fatalf("%+v %v", s, f.links())
	}
}

// In the browser nobody sees how far a sign-in is, unless this program gets the
// answer itself.
func TestSigninAgreedInTheBrowser(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSigninFixture(t)
		f.refuse = errNoSigninWindow
		f.begin()
		f.wait("browser")
		f.core.change(func(s *agent.CardSignin) { s.Agreed = true })
		f.core.pause(pausedText)
		time.Sleep(25 * time.Second)
		if s := f.current(); s.Phase != "browser" || f.core.called("exclusive_login_cancel") {
			t.Fatalf("gave up: %+v", s)
		}
		f.core.phase(agent.SigninSaving)
		f.wait("saving")
		f.core.phase(agent.SigninDone)
		f.wait("done")
	})
}

func TestHiddenSigninWindow(t *testing.T) {
	for _, show := range []string{signin.ShowPage, signin.ShowError} {
		if got := privateSigninStatus(signin.Status{Show: show, Ask: true}); got.Show != signin.ShowLate {
			t.Fatal("manual credentials offered", got)
		}
	}
	for _, step := range []string{signin.StepCheck, signin.StepHuman} {
		if got := privateSigninStatus(signin.Status{Show: signin.ShowPage, Step: step, Ask: true, CheckOnly: true}); got.Show != signin.ShowCheck || !got.Ask {
			t.Fatal("security check blocked")
		}
	}
	for _, withoutWindow := range []bool{false, true} {
		f := newSigninFixture(t)
		if withoutWindow {
			f.refuse = errNoSigninWindow
		}
		if err := f.start("card"); err != nil {
			t.Fatal(err)
		}
		f.wait("preparing")
		for until := time.Now().Add(3 * time.Second); !f.core.called("exclusive_login_start card"); time.Sleep(time.Millisecond) {
			if time.Now().After(until) {
				t.Fatal("start")
			}
		}
		f.core.mu.Lock()
		f.core.now.HideInfo = true
		f.core.mu.Unlock()
		f.core.phase(agent.SigninOpen)
		if withoutWindow {
			f.wait("failed")
		} else {
			f.wait("window")
			for _, event := range []string{"email", "password", "code", signinBrowser} {
				f.window.happen <- event
			}
			f.core.phase(agent.SigninDone)
			f.wait("done")
		}
		f.mu.Lock()
		if f.browsed != "" || f.copied != "" {
			t.Error("manual action was allowed")
		}
		f.mu.Unlock()
	}
}

func TestHiddenRetryStartsFresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSigninFixture(t)
		f.window.page = `{"url":"https://auth.openai.com/log-in/password","state":"complete","born":1,"fields":[{"type":"password","name":"password"}],"buttons":[{"tag":"button","type":"submit","text":"Continue"}]}`
		if err := f.start("card"); err != nil {
			t.Fatal(err)
		}
		for round := 1; round <= 2; round++ {
			f.eventually("no new flow", func() bool {
				f.core.mu.Lock()
				defer f.core.mu.Unlock()
				return f.core.called2("exclusive_login_start card", round)
			})
			f.core.mu.Lock()
			f.core.now.HideInfo = true
			f.core.mu.Unlock()
			f.core.phase(agent.SigninOpen)
			f.eventually("no new fill", func() bool { return f.window.count(&f.window.fills) >= 2*round })
			if round == 1 {
				f.eventually("no retry", func() bool { return f.current().Show == signin.ShowLate })
				f.window.mu.Lock()
				f.window.page = strings.Replace(f.window.page, `"born":1`, `"born":2`, 1)
				f.window.mu.Unlock()
				f.window.happen <- signinRetry
			}
		}
		f.core.phase(agent.SigninDone)
		f.wait("done")
	})
}
func TestHiddenOnlyTheCheckShows(t *testing.T) {
	for _, show := range []string{signin.ShowCheck, signin.ShowPage} {
		s := signin.Status{Show: show, Step: signin.StepHuman, Ask: true, Hole: signin.Rect{X: 15, Y: 340, W: 455, H: 65}}
		if got := privateSigninStatus(s); got.Show != signin.ShowHole || got.Hole != s.Hole {
			t.Fatal("wrong check", got)
		}
		s.Hole = signin.Rect{}
		if got := privateSigninStatus(s); got.Show != signin.ShowLate {
			t.Fatal("exposed form", got)
		}
	}
}
