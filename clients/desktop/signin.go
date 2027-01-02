package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// signinWindow shows OpenAI's sign-in page. It keeps nothing once it is closed.
type signinWindow interface {
	signin.Window
	load(link string)
	say(signin.Status)
	show()
	close()
	events() <-chan string
}

// What somebody does with the window. "email", "password" and "code" copy one of
// them.
const (
	signinClosed  = "closed"
	signinBrowser = "browser" // go on in the web browser of this computer
	signinCancel  = "cancel"
	signinRetry   = "retry"
)

var errNoSigninWindow = errors.New("这台电脑不能打开登录窗口")

// signinState is what the pages of this app show about a sign-in.
type signinState struct {
	ID    string `json:"id,omitempty"`
	Phase string `json:"phase,omitempty"` // preparing | window | browser | saving | installing | done | failed
	signin.Status
	Error string `json:"error,omitempty"`
	NewID string `json:"newId,omitempty"` // the card that took the place of a refused one
	Kept  bool   `json:"kept,omitempty"`  // the login is there, and only the server does not know it yet
	// Spare: another card is in use here, and this one shall only be able to take
	// over. The sign-in must not end by using it.
	Spare bool `json:"spare,omitempty"`
}

const (
	signinTick  = 500 * time.Millisecond
	finishLimit = 30 * time.Second // to get the login once OpenAI has agreed
	retryLimit  = 10 * time.Minute // for somebody to start again
	closeLimit  = 3 * time.Second  // for the core to say how it went once the window is closed
	blankPage   = "about:blank"    // until OpenAI's is ready
	pauseGrace  = 10 * time.Second // for what may just have happened in the browser
	blinkLimit  = 30 * time.Second // for a good address to come back
	browserNote = "用下面的按钮复制邮箱、密码和两步码。浏览器里如果已经登录了别的账号，请先选择「使用其他账号」。"
)

// Shorter in tests.
var (
	blinkTick   = 2 * time.Second
	cancelLimit = 3 * time.Second // for the core to hear of it
	chooseSoon  = 1500 * time.Millisecond
	// After a refusal. The next one may be slow behind a bad proxy, and the window
	// must not change its mind every few seconds.
	chooseLate = 5 * time.Second
)

const stepChoose = "登录成功，正在上号"

// signinController runs the sign-in to one exclusive card at a time. The core
// prepares it and stores what comes of it, the window shows OpenAI's page, and a
// guide fills it in.
type signinController struct {
	core    coreCaller
	open    func(link string) (signinWindow, error)
	browse  func(link string) error
	copy    func(text string, ttl time.Duration) error
	changed func(signinState)
	log     func(string)
	// ended is called after each sign-in, to show how it went.
	ended func()

	mu     sync.Mutex
	state  signinState
	cancel context.CancelCauseFunc // nil if none is running
	done   chan struct{}
	window signinWindow
	flow   string // the core's name for the latest sign-in
	card   string // that it is for, set before the core knows of it
	spare  bool   // nobody has clicked on that card
}

func (c *signinController) current() signinState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

func (c *signinController) set(change func(*signinState)) {
	c.mu.Lock()
	before := c.state
	change(&c.state)
	now := c.state
	c.mu.Unlock()
	if now != before && c.changed != nil {
		c.changed(now)
	}
}

// start returns at once. The pages follow the state. Without an id it only signs
// in to the cards that shall take over by themselves.
func (c *signinController) start(id string) error {
	return c.startAt(clicked(context.Background()), id)
}

// startAt does that for a click. Using the card in the end belongs to it as well.
func (c *signinController) startAt(click context.Context, id string) error {
	id = strings.TrimSpace(id)
	c.mu.Lock()
	if c.cancel != nil {
		same := c.state.ID == id
		c.mu.Unlock()
		if !same {
			return errors.New("正在登录另一个账号，请先完成或取消")
		}
		c.show()
		return nil
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(click))
	done := make(chan struct{})
	c.cancel, c.done = cancel, done
	c.mu.Unlock()
	c.set(func(s *signinState) {
		*s = signinState{ID: id, Phase: "preparing", Status: signin.Status{Step: "正在准备登录"}}
	})
	go func() {
		defer close(done)
		newID, err := c.use(ctx, id)
		c.mu.Lock()
		c.cancel = nil
		c.mu.Unlock()
		cancel(nil)
		c.set(func(s *signinState) {
			s.Phase, s.Status, s.NewID = "done", signin.Status{}, newID
			if err != nil {
				s.Phase, s.Error, s.Kept = "failed", agent.UserErrorText(err.Error()), errors.As(err, new(*signinKept))
			}
		})
		if c.ended != nil {
			c.ended()
		}
	}()
	return nil
}

// use signs in to a card and lets this computer use it. All that follows from
// the one click happens here: if cards switch by themselves, the others are
// signed in to as well. An empty id only does that last part.
func (c *signinController) use(ctx context.Context, id string) (newID string, err error) {
	if id != "" {
		if id, newID, err = c.login(ctx, id); err != nil {
			return newID, err
		}
		c.set(func(s *signinState) {
			s.Phase, s.Status = "installing", signin.Status{Step: stepChoose}
		})
		if err = c.putOn(ctx, id); err != nil {
			if ctx.Err() == nil {
				err = errors.New("账号已登录好，还没有上号。" + agent.UserErrorText(err.Error()))
			}
			return "", err
		}
	}
	for _, id = range c.waiting(ctx) {
		c.set(func(s *signinState) { s.Spare = true })
		c.next(id, "正在登录其他账号，额度用完时可以自动切换")
		if _, _, err = c.login(ctx, id); ctx.Err() != nil {
			return "", nil // the first card is in use, and somebody has seen enough
		} else if errors.As(err, new(*signinKept)) {
			return "", err
		} else if err != nil {
			return "", errors.New("另一个账号没有登录成功。" + err.Error())
		}
	}
	return "", nil
}

// putOn lets this computer use a card that it has just signed in to. A proxy that
// changes its node may go without for a moment, right now. The server installs
// nothing meanwhile, so this asks again for a while.
func (c *signinController) putOn(ctx context.Context, id string) error {
	for begun, soon := time.Now(), chooseSoon; ; soon = chooseLate {
		err := c.choose(ctx, id, soon)
		if err == nil || ctx.Err() != nil || time.Since(begun) >= blinkLimit {
			return err
		}
		// What this very answer says counts, not what is known otherwise.
		why, away := strings.CutSuffix(err.Error(), "，"+badPlace.Again())
		if !away {
			return err
		}
		c.set(func(s *signinState) {
			s.Status = signin.Status{Step: stepPlace, Note: why + "，" + badPlace.Remedy() + "后自动上号", Ask: true}
		})
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(blinkTick):
		}
	}
}

// choose asks for the card once. A refusal comes at once. What takes longer than
// soon is the installation, so nothing waits for another address any more.
func (c *signinController) choose(ctx context.Context, id string, soon time.Duration) error {
	got := make(chan error, 1)
	go func() {
		_, err := c.call(ctx, "set_exclusive_current", map[string]any{"id": id})
		got <- err
	}()
	select {
	case err := <-got:
		return err
	case <-time.After(soon):
		c.set(func(s *signinState) { s.Status = signin.Status{Step: stepChoose} })
		return <-got
	}
}

// stepPlace: only another address helps, and then it goes on by itself.
const stepPlace = "等待换 IP"

// badPlace has the words of the server for a place that is not supported.
var badPlace = store.IPHold{Rule: store.IPRegion}

// putOff reports that a sign-in gets nothing right now, and only for its place.
func putOff(text string) bool { return strings.HasSuffix(text, "，"+badPlace.GoesOn()) }

// waitsForPlace shows that the server gives nothing to the place that this
// computer comes from. Otherwise the window would only say that it is at work.
func waitsForPlace(s signin.Status) signin.Status {
	if s.Show == signin.ShowCover && !s.Ask && putOff(s.Note) {
		return signin.Status{Step: stepPlace, Note: s.Note, Ask: true, Show: signin.ShowPause}
	}
	return s
}

// login signs in to a card. If OpenAI refuses the account, the card that the
// server delivers instead is next, and used says which one it was in the end.
func (c *signinController) login(ctx context.Context, id string) (used, newID string, err error) {
	if newID, err = c.run(ctx, id); err != nil && newID != "" {
		id = newID
		c.next(id, "已自动换了一个新账号，正在登录")
		newID, err = c.run(ctx, id)
	}
	return id, newID, err
}

func (c *signinController) next(id, step string) {
	c.set(func(s *signinState) {
		*s = signinState{ID: id, Phase: "preparing", Status: signin.Status{Step: step}, Spare: s.Spare}
	})
}

// waiting lists the cards that could not take over by themselves, because this
// computer is not signed in to them. It is empty unless cards switch by
// themselves.
func (c *signinController) waiting(ctx context.Context) (ids []string) {
	res, err := c.call(ctx, "get_snapshot", map[string]any{})
	snap, ok := res.(agent.LocalSnapshot)
	if d, also := res.(desktopSnapshot); also {
		snap, ok = d.LocalSnapshot, true
	}
	if err != nil || !ok || snap.ExclusiveState == nil || !snap.ExclusiveAutoSwitch {
		return nil
	}
	for _, a := range snap.ExclusiveAccounts {
		if a.Status == "assigned" && (a.Login == store.LoginRequired || a.Login == store.LoginBroken) {
			ids = append(ids, a.ID)
		}
	}
	return ids
}

func (c *signinController) running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancel != nil
}

// makeWay ends a sign-in for an update, if it has to. It reports whether none
// runs any more. On Windows, its window is another process of this program.
func (c *signinController) makeWay(force bool) bool {
	if !force {
		return !c.running() && signinRemoved(0)
	}
	if c.running() {
		c.leave()
	}
	return signinRemoved(5 * time.Second)
}

// stop cancels a sign-in, or clears the outcome of the last one. Nobody wants the
// login any more.
func (c *signinController) stop() { c.end(errSigninStopped) }

// cancelled is what a person does: the card shall not come by itself after that,
// however far its installation has got. The core hears of it first. Closing a
// window or a notice is something else, see stop.
func (c *signinController) cancelled(click context.Context) (err error) {
	c.mu.Lock()
	flow, card, spare := c.flow, c.card, c.spare
	c.mu.Unlock()
	if card != "" && !spare {
		err = c.cancelCard(click, flow, card)
	}
	c.stop()
	return err
}

// cancelledHere is the same for the button in the window. The window is gone then,
// so that the pages have to say what went wrong.
func (c *signinController) cancelledHere() {
	err := c.cancelled(clicked(context.Background()))
	c.mu.Lock()
	card, over := c.card, c.cancel == nil
	c.mu.Unlock()
	if err == nil || !over {
		return
	}
	c.set(func(s *signinState) { *s = signinState{ID: card, Phase: "failed", Error: err.Error()} })
	if c.ended != nil {
		c.ended()
	}
}

var errCancelNotHeard = errors.New("后台没有回应，取消可能没有生效。如果账号自己上号了，请点「停止托管」")

// cancelCard tells the core. It only is an error if the card may come all the same.
func (c *signinController) cancelCard(click context.Context, flow, card string) error {
	cancelledNow(click, card)
	ctx, stop := context.WithTimeout(context.WithoutCancel(click), cancelLimit)
	defer stop()
	_, err := c.ask(ctx, "exclusive_login_cancel", map[string]any{"flow": flow, "id": card, "person": true})
	switch {
	case err == nil:
	case err.Error() == agent.CancelNotSaved:
		return err
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, agent.ErrCoreNotReady):
		return errCancelNotHeard
	}
	return nil // Older programs do not know what is meant. The sign-in is over anyway.
}

// leave does the same because this program ends. A login that OpenAI has given by
// then is kept.
func (c *signinController) leave() { c.end(errSigninLeft) }

func (c *signinController) end(why error) {
	c.mu.Lock()
	cancel, done := c.cancel, c.done
	c.mu.Unlock()
	if cancel != nil {
		cancel(why) // only the first reason counts
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	c.set(func(s *signinState) {
		if c.done == done { // or somebody has begun another one meanwhile
			*s = signinState{}
		}
	})
}

func (c *signinController) show() {
	c.mu.Lock()
	w := c.window
	c.mu.Unlock()
	if w != nil {
		w.show()
	}
}

// call asks the core. On macOS, giving up on a request would cut the connection
// to the core. An answer that nobody waits for any more is dropped instead.
func (c *signinController) call(ctx context.Context, method string, params map[string]any) (any, error) {
	raw, _ := json.Marshal(params)
	type answer struct {
		res any
		err error
	}
	got := make(chan answer, 1)
	go func() {
		res, err := c.core.Call(context.WithoutCancel(ctx), method, raw)
		got <- answer{res, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case a := <-got:
		return a.res, a.err
	}
}

func (c *signinController) ask(ctx context.Context, method string, params map[string]any) (agent.CardSignin, error) {
	res, err := c.call(ctx, method, params)
	if err != nil {
		return agent.CardSignin{}, err
	}
	s, ok := res.(agent.CardSignin)
	if !ok {
		return s, errors.New("操作未完成，请稍后重试。")
	}
	return s, nil
}

type signinAnswer struct {
	agent.CardSignin
	err error
}

// later asks the core without waiting for it.
func (c *signinController) later(ctx context.Context, method string, params map[string]any) <-chan signinAnswer {
	got := make(chan signinAnswer, 1)
	go func() {
		s, err := c.ask(ctx, method, params)
		got <- signinAnswer{s, err}
	}()
	return got
}

// meanwhile waits for an answer. The core can take long, and the window has to
// react to being closed all the same.
func (c *signinController) meanwhile(ctx context.Context, events <-chan string, got <-chan signinAnswer) (agent.CardSignin, error) {
	for {
		select {
		case <-ctx.Done():
			return agent.CardSignin{}, errSigninStopped
		case a := <-got:
			return a.CardSignin, a.err
		case event := <-events:
			switch event {
			case signinClosed:
				return agent.CardSignin{}, errSigninClosed
			case signinCancel:
				go c.cancelledHere()
			}
		}
	}
}

func (c *signinController) secret(ctx context.Context, flow, field string, about signin.MailAsk) (string, time.Duration, error) {
	res, err := c.call(ctx, "exclusive_login_secret", map[string]any{"flow": flow, "field": field, "passwordRefused": about.Refused, "resent": about.Resent})
	if err != nil {
		return "", 0, errors.New(agent.UserErrorText(err.Error()))
	}
	v, ok := res.(store.ExclusiveSecret)
	if !ok {
		return "", 0, errors.New("操作未完成，请稍后重试。")
	}
	return v.Value, time.Duration(v.ExpiresInMs) * time.Millisecond, nil
}

// run signs in to one card. When no code came by email in time, the window stays
// and offers to begin anew.
func (c *signinController) run(ctx context.Context, id string) (newID string, err error) {
	defer c.drop()
	leaving := 0.0
	for {
		var late bool
		late, leaving, newID, err = c.attempt(ctx, id, leaving)
		if errors.Is(err, errSigninRetry) {
			continue
		}
		var rests *signinPaused
		if errors.As(err, &rests) {
			c.showPause(ctx, rests)
		}
		if !late {
			return newID, err
		}
		if again := c.offerRetry(ctx, err.Error()); ctx.Err() != nil {
			return "", errSigninStopped
		} else if !again {
			return "", err
		}
	}
}

// offerRetry waits for the person. Nobody has to come: an open window would hold
// up updates for ever.
func (c *signinController) offerRetry(ctx context.Context, why string) bool {
	c.mu.Lock()
	w := c.window
	c.mu.Unlock()
	if w == nil {
		return false
	}
	status := signin.Status{Step: why, Ask: true, Show: signin.ShowLate}
	w.say(status)
	w.show()
	c.set(func(s *signinState) { s.Phase, s.Status = "window", status })
	end := time.NewTimer(retryLimit)
	defer end.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-end.C:
			return false
		case event := <-w.events():
			switch event {
			case signinRetry:
				return true
			case signinClosed:
				return false
			case signinCancel:
				go c.cancelledHere()
			}
		}
	}
}

// signinPaused ends a sign-in on a computer that may not use an account now.
// Neither the account nor the person is to blame.
type signinPaused struct{ flow, text string }

func (e *signinPaused) Error() string { return e.text }

// showPause says why the sign-in has stopped, until somebody has seen it or the
// reason is gone.
func (c *signinController) showPause(ctx context.Context, why *signinPaused) {
	c.mu.Lock()
	w := c.window
	c.mu.Unlock()
	if w == nil {
		return
	}
	status := signin.Status{Step: "已暂停", Note: why.text, Ask: true, Show: signin.ShowPause}
	w.say(status)
	w.show()
	c.set(func(s *signinState) { s.Phase, s.Status = "window", status })
	end, tick := time.NewTimer(retryLimit), time.NewTicker(2*time.Second)
	defer end.Stop()
	defer tick.Stop()
	var asked <-chan signinAnswer
	for {
		select {
		case <-ctx.Done():
			return
		case <-end.C:
			return
		case event := <-w.events():
			switch event {
			case signinClosed:
				go c.stop()
			case signinCancel:
				go c.cancelledHere()
			}
		case <-tick.C:
			if asked == nil {
				asked = c.later(ctx, "exclusive_login_status", map[string]any{"flow": why.flow})
			}
		case a := <-asked:
			if asked = nil; a.err == nil && a.Paused == "" {
				go c.stop() // the button to sign in is there again
			}
		}
	}
}

// signinKept: OpenAI has given the login, and the server hears of it later. It
// takes no other sign-in.
type signinKept struct{ text string }

func (e *signinKept) Error() string { return e.text }

func signinError(s agent.CardSignin) error {
	if s.Kept {
		return &signinKept{s.Error}
	}
	return errors.New(s.Error)
}

// Keep the native cover over pages that would need credentials. A long
// security check normally offers manual entry too. Leave the check clickable.
func privateSigninStatus(s signin.Status) signin.Status {
	switch s.Show {
	case signin.ShowPage, signin.ShowCheck:
		if s.Step == signin.StepHuman || s.Step == signin.StepCheck {
			switch {
			case s.CheckOnly:
				s.Show = signin.ShowCheck
				return s
			case s.Hole.W > 0 && s.Hole.H > 0:
				s.Show, s.Ask = signin.ShowHole, true
				return s
			case !s.Ask:
				return signin.Status{Step: signin.StepCheck}
			}
		}
		return signin.Status{Step: "没有完成自动登录", Note: "请重试，仍无法登录时请联系管理员。", Ask: true, Show: signin.ShowLate}
	case signin.ShowError:
		s.Show = signin.ShowLate
	}
	return s
}

// attempt is one sign-in with the core and the server. late says that no code
// came by email, showing is the page that the window was left with.
func (c *signinController) attempt(ctx context.Context, id string, leaving float64) (late bool, showing float64, newID string, err error) {
	fail := func(newID string, err error) (bool, float64, string, error) { return false, 0, newID, err }
	c.mu.Lock()
	w := c.window
	c.mu.Unlock()
	var events <-chan string
	if w != nil { // another try in the same window
		events = w.events()
		opening := signin.Status{Step: "正在打开登录页"}
		w.say(opening)
		c.set(func(s *signinState) { s.Status = opening })
	}
	leave := func(flow string) {
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		params := map[string]any{"flow": flow}
		if errors.Is(context.Cause(ctx), errSigninLeft) {
			params["leaving"] = true
		}
		_, _ = c.ask(end, "exclusive_login_cancel", params)
	}
	c.mu.Lock()
	c.flow, c.card, c.spare = "", id, c.state.Spare
	spare := c.spare
	c.mu.Unlock()
	begun := c.later(context.WithoutCancel(ctx), "exclusive_login_start", map[string]any{"id": id, "spare": spare, "private": true})
	s, err := c.meanwhile(ctx, events, begun)
	if errors.Is(err, errSigninStopped) || errors.Is(err, errSigninClosed) {
		go func() {
			if a := <-begun; a.err == nil {
				leave(a.Flow)
			}
		}()
	}
	if err != nil {
		return fail("", err)
	}
	c.mu.Lock()
	c.flow = s.Flow
	c.mu.Unlock()
	flow := map[string]any{"flow": s.Flow}
	over := false // the core knows how it ended
	defer func() {
		if over {
			return
		}
		left := make(chan struct{})
		go func() { leave(s.Flow); close(left) }()
		select {
		case <-left:
		case <-time.After(500 * time.Millisecond): // it still hears of it
		}
	}()
	tick := time.NewTicker(signinTick)
	defer tick.Stop()
	windowless := false
	for s.Phase == agent.SigninPreparing {
		// Getting OpenAI's page ready can take seconds, above all on Windows. The
		// window is there meanwhile, so that everybody sees that something happens.
		if s.Accepted && w == nil && !windowless {
			if w, err = c.open(blankPage); err != nil {
				c.note("打不开登录窗口：" + err.Error())
				w, windowless = nil, true
			} else {
				events = w.events()
				c.opened(w)
			}
		}
		<-tick.C
		now, err := c.meanwhile(ctx, events, c.later(ctx, "exclusive_login_status", flow))
		if err != nil {
			return fail("", err)
		}
		s = now
	}
	switch s.Phase {
	case agent.SigninDone: // the server has only now heard of an earlier sign-in
		over = true
		return fail("", nil)
	case agent.SigninFailed:
		over = true
		return fail(s.NewID, signinError(s))
	}

	link, email := s.Link, s.Email
	var private atomic.Bool
	private.Store(s.HideInfo)
	guide, rest := context.WithCancel(ctx)
	defer rest()
	var guided chan error
	var g *signin.Guide
	var agreed atomic.Bool // OpenAI has, and the core gets the login
	var near atomic.Bool   // or is about to
	var paused time.Time   // since when this computer may not use an account
	ending := false        // OpenAI had agreed when that was looked at last
	visits := mailVisits{since: time.Now()}
	var closed time.Time
	browse := func() error {
		if private.Load() {
			return errors.New("打不开登录窗口，请重试或联系管理员")
		}
		rest()
		guided = nil
		c.drop()
		if err := c.browse(link); err != nil {
			return errors.New("打不开浏览器，请重试")
		}
		c.set(func(s *signinState) {
			s.Phase, s.Status = "browser", signin.Status{Step: "请在浏览器里登录", Note: browserNote, Ask: true}
		})
		return nil
	}
	if w != nil {
		w.load(link)
	} else if !windowless {
		if w, err = c.open(link); err != nil {
			c.note("打不开登录窗口：" + err.Error())
			w, windowless = nil, true
		}
	}
	if windowless {
		if err = browse(); err != nil {
			return fail("", err)
		}
	}
	if w != nil {
		c.opened(w)
		events, guided = w.events(), make(chan error, 1)
		asked := false
		g = &signin.Guide{Window: w, Private: private.Load, Rules: signinRules(s.Rules), Email: email, Mail: s.Mail, Mailbox: s.Mailbox, Leaving: leaving, Log: c.note, Again: func() { w.load(link) },
			Secret: func(ctx context.Context, field string) (string, time.Duration, error) {
				return c.secret(ctx, s.Flow, field, signin.MailAsk{})
			},
			MailCode: func(ctx context.Context, about signin.MailAsk) (string, time.Duration, error) {
				return c.mailCode(ctx, s.Flow, &visits, about)
			},
			Say: func(status signin.Status) {
				status = waitsForPlace(status)
				if private.Load() {
					status = privateSigninStatus(status)
				}
				agreed.Store(status.Step == signin.StepFinish)
				near.Store(status.Step == signin.StepFinish || status.Step == signin.StepConsent)
				w.say(status)
				if status.Ask && !asked {
					w.show() // it may be behind other windows
				}
				asked = status.Ask
				c.set(func(s *signinState) {
					if s.Phase == "window" {
						s.Status = status
					}
				})
			}}
		result, now := guided, g
		go func() { result <- now.Run(guide) }()
	}

	var asked <-chan signinAnswer
	var askedAt time.Time
	for misses := 0; ; {
		select {
		case <-ctx.Done():
			return fail("", errSigninStopped)
		case event := <-events:
			switch event {
			case signinClosed:
				rest()
				events, closed = nil, time.Now()
				c.set(func(s *signinState) { s.Phase, s.Status = "saving", signin.Status{Step: "正在处理"} })
			case signinCancel:
				go c.cancelledHere() // like the button on the card, which leaves nothing behind
			case signinRetry:
				w.say(signin.Status{Step: "正在重新打开登录页"})
				if private.Load() {
					// Never reuse the old flow, page or fill counters.
					rest()
					if guided != nil {
						<-guided
					}
					return false, g.Showing(), "", errSigninRetry
				}
				g.Retry()
			case signinBrowser:
				if private.Load() {
					continue
				}
				events = nil
				if err := browse(); err != nil {
					return fail("", err)
				}
			default:
				if !private.Load() {
					go c.copyField(ctx, s.Flow, event, email)
				}
			}
		case err := <-guided:
			guided = nil
			var no *signin.Refused
			if !errors.As(err, &no) {
				continue
			}
			if no.Fault == "" {
				return fail("", no)
			}
			missed := no.Fault == signin.FaultMail && s.Mail
			if !missed {
				c.set(func(s *signinState) { s.Phase, s.Status = "saving", signin.Status{Step: "正在处理"} })
				events = nil // on Windows it says that it is closed, also when that was not the person
				c.drop()
			}
			s, err := c.meanwhile(ctx, events, c.later(ctx, "exclusive_login_fail", map[string]any{"flow": s.Flow, "fault": no.Fault}))
			if err != nil {
				return fail("", err)
			}
			over = true
			// The server may still find the account to blame, say for its password.
			if missed && s.NewID == "" && s.Outcome == "" {
				return true, g.Showing(), "", no
			}
			return fail(s.NewID, errors.New(s.Error))
		case <-tick.C:
			// The core may take long, or not answer at all.
			limit := closeLimit
			if agreed.Load() {
				limit = finishLimit
			}
			if !closed.IsZero() && time.Since(closed) > limit {
				return fail("", errSigninClosed)
			}
			if asked == nil {
				asked, askedAt = c.later(ctx, "exclusive_login_status", flow), time.Now()
			}
		case a := <-asked:
			asked = nil
			if a.err != nil {
				if misses++; misses < 6 && ctx.Err() == nil {
					continue
				}
				return fail("", a.err)
			}
			misses = 0
			switch s := a.CardSignin; s.Phase {
			case agent.SigninOpen:
				if s.HideInfo && !private.Swap(true) && w != nil {
					safe := privateSigninStatus(c.current().Status)
					w.say(safe)
					c.set(func(s *signinState) { s.Status = safe })
				}
				if s.Agreed { // also if that happened in the browser
					agreed.Store(true)
					near.Store(true)
				}
				// The page may have done its work before the window was closed.
				if !closed.IsZero() && askedAt.After(closed) && !agreed.Load() {
					return fail("", errSigninClosed)
				}
				if s.Paused == "" {
					paused = time.Time{}
					break
				}
				// Getting the login has its own time, however long the page took to agree.
				if yes := agreed.Load(); paused.IsZero() || yes && !ending {
					paused, ending = time.Now(), yes
				}
				var limit time.Duration
				if near.Load() {
					limit = finishLimit
				} else if c.current().Phase == "browser" {
					limit = pauseGrace // nobody sees how far that is
				}
				if time.Since(paused) >= limit {
					rest()
					if guided != nil { // it must not say anything any more
						select {
						case <-guided:
						case <-time.After(2 * time.Second):
						}
					}
					if !closed.IsZero() { // there is no window left to say it
						return fail("", errors.New(s.Paused))
					}
					return fail("", &signinPaused{flow["flow"].(string), s.Paused})
				}
			case agent.SigninSaving:
				rest()
				closed = time.Time{} // the core goes on by itself
				events = nil
				c.set(func(s *signinState) { s.Phase, s.Status = "saving", signin.Status{Step: "登录成功，正在保存"} })
				c.finish()
			case agent.SigninDone:
				over = true
				return fail("", nil)
			case agent.SigninFailed:
				over = true
				return fail(s.NewID, signinError(s))
			}
		}
	}
}

var (
	errSigninRetry   = errors.New("重新登录")
	errSigninStopped = errors.New("已取消登录")
	errSigninLeft    = errors.New("the program ends")
	errSigninClosed  = errors.New("登录窗口关闭了，还没有登录成功")
)

// opened takes over a window that is on the screen.
func (c *signinController) opened(w signinWindow) {
	c.mu.Lock()
	c.window = w
	c.mu.Unlock()
	c.set(func(s *signinState) { s.Phase, s.Status = "window", signin.Status{Step: "正在打开登录页"} })
}

func (c *signinController) note(text string) {
	if c.log != nil {
		c.log(text)
	}
}

// finish lets the bar of the window arrive before it closes.
func (c *signinController) finish() {
	c.mu.Lock()
	w := c.window
	c.window = nil
	c.mu.Unlock()
	if w != nil {
		w.say(signin.Status{Step: stepSignedIn})
		time.AfterFunc(barTime+180*time.Millisecond, w.close)
	}
}

// drop closes the window, if there is one.
func (c *signinController) drop() {
	c.mu.Lock()
	w := c.window
	c.window = nil
	c.mu.Unlock()
	if w != nil {
		w.close()
	}
}

// copyField serves the copy buttons of the window.
func (c *signinController) copyField(ctx context.Context, flow, field, email string) {
	text, err := email, error(nil)
	if field != "email" {
		var result any
		result, err = c.call(ctx, "exclusive_login_secret", map[string]any{"flow": flow, "field": field, "copy": true})
		if err == nil {
			value, ok := result.(store.ExclusiveSecret)
			if !ok || value.Value == "" {
				return
			}
			text = value.Value
		}
	}
	if err == nil {
		err = c.copy(text, secretClipMax)
	}
	c.mu.Lock()
	w, status := c.window, c.state.Status
	c.mu.Unlock()
	if w == nil {
		return
	}
	if err != nil {
		status.Note = err.Error()
	} else {
		status.Note = map[string]string{"email": "邮箱已复制", "password": "密码已复制，稍后自动清空", "code": "两步码已复制，30 秒内有效"}[field]
	}
	w.say(status)
}
