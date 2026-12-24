package signin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin/practice"
)

// chromium shows pages in a real browser engine, one tab for each sign-in.
type chromium struct {
	conn *websocket.Conn
	mu   sync.Mutex
	n    int
	wait map[int]chan json.RawMessage
}

func startChromium(t *testing.T) *chromium {
	t.Helper()
	path := os.Getenv("CHROMIUM")
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if p, err := exec.LookPath(name); err == nil && path == "" {
			path = p
		}
	}
	if path == "" {
		t.Skip("no Chromium on this computer")
	}
	dir, err := os.MkdirTemp("", "signin-test-")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path, "--headless=new", "--remote-debugging-port=0", "--user-data-dir="+dir, "--no-first-run", "--no-sandbox", "--disable-gpu", "about:blank")
	out, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		for range 30 { // its helpers take a moment to end
			if os.RemoveAll(dir) == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	address := make(chan string, 1)
	go func() {
		for sc := bufio.NewScanner(out); sc.Scan(); {
			if _, at, ok := strings.Cut(sc.Text(), "DevTools listening on "); ok {
				address <- at
			}
		}
	}()
	select {
	case at := <-address:
		conn, _, err := websocket.Dial(t.Context(), at, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetReadLimit(16 << 20)
		c := &chromium{conn: conn, wait: map[int]chan json.RawMessage{}}
		go func() {
			for {
				var m struct {
					ID     int
					Result json.RawMessage
				}
				if wsjson.Read(context.Background(), conn, &m) != nil {
					return
				}
				c.mu.Lock()
				if ch := c.wait[m.ID]; ch != nil {
					ch <- m.Result
					delete(c.wait, m.ID)
				}
				c.mu.Unlock()
			}
		}()
		return c
	case <-time.After(20 * time.Second):
		t.Skip("Chromium does not start here")
	}
	return nil
}

func (c *chromium) call(ctx context.Context, session, method string, params, out any) error {
	c.mu.Lock()
	c.n++
	id, ch := c.n, make(chan json.RawMessage, 1)
	c.wait[id] = ch
	msg := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		msg["sessionId"] = session
	}
	err := wsjson.Write(ctx, c.conn, msg)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case raw := <-ch:
		if out == nil || len(raw) == 0 {
			return nil
		}
		return json.Unmarshal(raw, out)
	}
}

type tab struct {
	c               *chromium
	target, session string
}

func (c *chromium) open(t *testing.T, link string) *tab {
	t.Helper()
	w := &tab{c: c}
	var own struct{ BrowserContextID, TargetID, SessionID string }
	// A context of its own has its own cookies, like a private window.
	for _, step := range []struct {
		method string
		params func() any
	}{
		{"Target.createBrowserContext", func() any { return struct{}{} }},
		{"Target.createTarget", func() any { return map[string]any{"url": link, "browserContextId": own.BrowserContextID} }},
		{"Target.attachToTarget", func() any { return map[string]any{"targetId": own.TargetID, "flatten": true} }},
	} {
		if err := c.call(t.Context(), "", step.method, step.params(), &own); err != nil {
			t.Fatal(err)
		}
	}
	w.target, w.session = own.TargetID, own.SessionID
	return w
}

func (w *tab) Eval(ctx context.Context, script string) (string, string, error) {
	var got struct {
		Result           struct{ Value string }
		ExceptionDetails *struct{ Text string }
	}
	if err := w.c.call(ctx, w.session, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true}, &got); err != nil {
		return "", "", err
	}
	if got.ExceptionDetails != nil {
		return "", "", errors.New(got.ExceptionDetails.Text)
	}
	var info struct{ TargetInfo struct{ URL string } }
	if err := w.c.call(ctx, "", "Target.getTargetInfo", map[string]any{"targetId": w.target}, &info); err != nil {
		return "", "", err
	}
	u, err := url.Parse(info.TargetInfo.URL)
	if err != nil {
		return "", "", err
	}
	return got.Result.Value, u.Scheme + "://" + u.Host, nil
}

// practise runs one sign-in on the practice site. It returns what came of it,
// and the steps that the person in front of the window saw.
func practise(t *testing.T, c *chromium, scene string, mail bool) (*practice.Site, string, []string, []string, error) {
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
	window := c.open(t, link)
	g := &Guide{Window: window, Again: func() { _ = c.call(ctx, window.session, "Page.navigate", map[string]any{"url": link}, nil) }, Rules: RulesOr(nil).On(site.URL), Email: practice.Email, Mail: mail,
		Secret: func(_ context.Context, field string, refused bool) (string, time.Duration, error) {
			asked = append(asked, field)
			switch field {
			case "password":
				return practice.Password, 0, nil
			case "code":
				code, left := practice.Code(time.Now())
				return code, left, nil
			case "mail":
				return site.Mail(), 0, nil
			}
			return "", 0, errors.New("unknown field")
		},
		Say: func(s Status) { steps = append(steps, s.Step) },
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
	c := startChromium(t)
	for scene, want := range map[string]struct {
		mail  bool
		steps []string // in this order
		never string
	}{
		"":                        {false, []string{StepEmail, StepUsePassword, StepPassword, StepCode, StepConsent}, "mail"},
		"password-first,en":       {false, []string{StepEmail, StepPassword, StepCode, StepConsent}, "mail"},
		"disabled,split,choose":   {false, []string{StepEmail, StepUsePassword, StepPassword, StepChoose, StepCode, StepConsent}, "mail"},
		"skip,en":                 {false, []string{StepCode, StepSkip, StepConsent}, "mail"},
		"code-once-wrong":         {false, []string{StepCode, "等下一个两步码", StepCode, StepConsent}, "mail"},
		"human,self":              {false, []string{StepCheck, StepEmail, StepConsent}, "mail"},
		"human,self,long":         {false, []string{StepCheck, StepHuman, StepEmail, StepConsent}, "mail"},
		"strange,self":            {false, []string{StepCode, "需要你帮一下", StepConsent}, "mail"},
		"notice":                  {false, []string{StepCode, StepNext, StepConsent}, "mail"},
		"error-once,en":           {false, []string{StepCode, StepNext, StepConsent}, "mail"},
		"dead":                    {false, []string{"正在重新打开登录页", StepEmail, StepConsent}, "mail"},
		"slow":                    {false, []string{StepEmail, StepUsePassword, StepPassword, StepCode, StepConsent}, "mail"},
		"mailbox,refuse-password": {true, []string{StepPassword, StepUseMail, StepMail, StepCode, StepConsent}, ""},
		"mailbox,no-password":     {true, []string{StepEmail, StepMail, StepCode, StepConsent}, "password"},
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
			if scene == "human,self" && slices.Contains(steps, StepHuman) {
				t.Fatal("asked for help with a check that passed by itself")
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
	c := startChromium(t)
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

// The page stays covered, but never when a person has something to do on it.
func TestWhatTheWindowShows(t *testing.T) {
	const at = "https://auth.openai.com/log-in"
	w := &scripted{}
	var said Status
	g := &Guide{Window: w, Rules: RulesOr(nil), Email: "a@example.test", Say: func(s Status) { said = s },
		Secret: func(context.Context, string, bool) (string, time.Duration, error) {
			return "", 0, errors.New("offline")
		}}
	g.flow, g.logged, g.known = NewFlow(g.Rules), map[string]bool{}, time.Now()
	turn := func(p Page, want string, ask bool) Status {
		t.Helper()
		w.page = p
		g.wait, g.flow.quiet = time.Time{}, time.Time{}
		g.flow.path = p.path()
		if err := g.turn(t.Context()); err != nil {
			t.Fatal(err)
		}
		if said.Show != want || said.Ask != ask {
			t.Fatalf("shows %+v, want %q %v", said, want, ask)
		}
		return said
	}
	check := Page{URL: at, State: "complete", Check: true, Open: true}
	password := Page{URL: at + "/password", State: "complete", Fields: []Field{{Type: "password", Name: "password"}}}

	turn(check, ShowCover, false)
	g.flow.check, g.checking = time.Now().Add(-8*time.Second), time.Now().Add(-8*time.Second)
	if s := turn(check, ShowCheck, false); s.Note != checkNote {
		t.Fatal(s)
	}
	g.flow.check = time.Now().Add(-16 * time.Second)
	turn(check, ShowCheck, true)
	turn(Page{URL: at, State: "loading"}, ShowCover, false)

	// A check beside the form.
	turn(password, ShowCover, false)
	beside := password
	beside.Check, beside.Open = true, true
	turn(beside, ShowCover, false)
	g.checking = time.Now().Add(-4 * time.Second)
	turn(beside, ShowCover, false) // most have passed by then, the window must not flicker
	g.checking = time.Now().Add(-8 * time.Second)
	turn(beside, ShowCheck, false)
	turn(password, ShowCover, false)
	// Its box comes only when it wants a click. Then there is no waiting.
	turn(beside, ShowCover, false)
	g.boxless = time.Now().Add(-2 * time.Second)
	beside.Box = true
	turn(beside, ShowCheck, true)
	turn(password, ShowCover, false)
	turn(beside, ShowCover, false) // this one had a box from the start
	turn(password, ShowCover, false)

	// Nobody can fill in a page behind the cover.
	strange := Page{URL: at + "/other", State: "complete", Text: "?", Fields: []Field{{Type: "text", Name: "pet"}}}
	turn(strange, ShowCover, false)
	g.flow.unknown = time.Now().Add(-time.Minute)
	turn(strange, ShowPage, true)
	turn(password, ShowCover, false)

	// Nothing to see on a page that does not open.
	g.known, g.flow.unknown = time.Now().Add(-time.Minute), time.Time{}
	if s := turn(Page{URL: at, State: "loading"}, ShowError, true); s.Note == "" {
		t.Fatal(s)
	}
}
