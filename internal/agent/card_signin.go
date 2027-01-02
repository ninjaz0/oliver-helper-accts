package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// How far a sign-in to an exclusive card has got.
const (
	SigninPreparing = "preparing"
	SigninOpen      = "open"   // the window shows Link
	SigninSaving    = "saving" // OpenAI has agreed
	SigninDone      = "done"
	SigninFailed    = "failed"
)

// cardSigninLimit has room for the longest wait for a code sent by email.
const cardSigninLimit = store.ExclusiveSigninWindow

// CardSignin is what the shell needs to know to show the sign-in window. The
// core does not open any window itself.
type CardSignin struct {
	Flow     string `json:"flow"`
	CardID   string `json:"id"`
	Phase    string `json:"phase"`
	Link     string `json:"link,omitempty"`
	Email    string `json:"email,omitempty"`
	HideInfo bool   `json:"hideInfo,omitempty"`
	// Rules recognise OpenAI's pages, empty for the built-in ones.
	Rules string `json:"rules,omitempty"`
	// Mail says that the server hands out codes that OpenAI sends by email. With
	// a Mailbox it reads them itself, otherwise the administrator enters them.
	Mail    bool   `json:"mail,omitempty"`
	Mailbox bool   `json:"mailbox,omitempty"`
	Error   string `json:"error,omitempty"`
	// Fault is set if OpenAI refused the account itself, and Outcome is what
	// the server did about it.
	Fault   string `json:"fault,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	NewID   string `json:"newId,omitempty"`
	// Accepted: the server agrees, and what is left is to prepare OpenAI's page.
	Accepted bool `json:"accepted,omitempty"`
	// Agreed: OpenAI has, and this computer is getting the login. Not every
	// version of Codex says so.
	Agreed bool `json:"agreed,omitempty"`
	// Kept: OpenAI has given the login, and the server hears of it later.
	Kept bool `json:"kept,omitempty"`
	// Paused is why this computer may not use an account now. The sign-in gets
	// nothing more. One that OpenAI has agreed to is stored all the same.
	Paused string `json:"paused,omitempty"`
}

// A previous server accepts only id. A previous shell must not receive
// credentials for a card whose manual controls it cannot hide.
type signinStartRequest struct {
	ID      string `json:"id"`
	Private bool   `json:"-"`
}

type cardSignin struct {
	private bool
	CardSignin
	remote  string // the server's name for this sign-in
	refused bool   // the password did not work, the emailed code did
	// When the server refused something for the address, and when it was asked
	// since whether that is over.
	pausedAt, pausedAsk sentAt

	mail   mailbox
	resent int    // how often OpenAI has sent another code
	visit  string // whether the shell can look for a code on a website
	plain  int    // how many of the newer questions about codes the server does not know
	ended  bool
	cancel context.CancelFunc
}

// mailbox is the last look for a code sent by email. It can take seconds, and
// the shell has one connection for everything, so nobody waits for it.
type mailbox struct {
	busy bool
	code store.ExclusiveSecret
	err  error
}

var errNotSaved = errors.New("登录成功了，但无法保存到本机，请检查磁盘空间后重试")

var errNoSignin = errors.New("这次登录已经结束，请重新点「一键上号」")

// cardSigninCall serves the shell. None of it waits for a sign-in.
func (c *Core) cardSigninCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var p struct {
		ID              string `json:"id"`
		Flow            string `json:"flow"`
		Field           string `json:"field"`
		Fault           string `json:"fault"`
		PasswordRefused bool   `json:"passwordRefused"`
		Resent          int    `json:"resent"`
		Visit           string `json:"visit"`
		Leaving         bool   `json:"leaving"` // the shell ends, nobody has cancelled. Older ones do not say so.
		// Older shells do not say any of this. Spare: nobody has clicked on this card,
		// it shall only be able to take over. Person: somebody has cancelled, and not
		// only the window is gone.
		Private bool `json:"private"`
		Copy    bool `json:"copy"`
		Spare   bool `json:"spare"`
		Person  bool `json:"person"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil, errors.New("参数格式无效")
	}
	k, at := c.cards, clickOf(raw)
	switch method {
	case "exclusive_login_start":
		if p.ID = strings.TrimSpace(p.ID); p.ID == "" {
			return nil, errors.New("请选择独享账号")
		}
		if !p.Spare {
			if yes, err := c.wants(p.ID, at); err != nil {
				return nil, err
			} else if !yes {
				return nil, errNotNow
			}
		}
		return k.startSignin(p.ID, p.Private)
	case "exclusive_login_status":
		return k.status(p.Flow)
	case "exclusive_login_secret":
		// The manual buttons have no automatic sign-in privileges, even if
		// visibility just changed and the window has not redrawn yet.
		if p.Copy {
			data, err := k.status(p.Flow)
			if err != nil {
				return nil, err
			}
			s := data.(CardSignin)
			if s.HideInfo || s.Phase != SigninOpen {
				return nil, errNoSignin
			}
			body, _ := json.Marshal(map[string]string{"id": s.CardID, "field": p.Field})
			return c.exclusiveSecret(ctx, body)
		}
		return k.signinSecret(ctx, p.Flow, p.Field, p.PasswordRefused, p.Resent, p.Visit)
	case "exclusive_login_fail":
		return k.failSignin(ctx, p.Flow, p.Fault)
	default: // exclusive_login_cancel
		if p.Person {
			err := k.dropSignin(p.Flow, p.ID, at)
			if out, e := k.status(p.Flow); e == nil && err == nil {
				return out, nil
			}
			return CardSignin{Flow: p.Flow, CardID: p.ID, Phase: SigninFailed, Error: "你取消了登录"}, err
		}
		if s := k.find(p.Flow); s != nil {
			k.cancel(s, p.Leaving)
		}
		return k.status(p.Flow)
	}
}

func (k *cardKeeper) startSignin(id string, private bool) (any, error) {
	if !signsInHere {
		return nil, errors.New("请在 macOS 或 Windows 的 Oliver ACCTS 里登录")
	}
	release, err := k.c.enter() // Run waits for it
	if err != nil {
		return nil, err
	}
	k.c.mu.Lock()
	run := k.c.runCtx
	k.c.mu.Unlock()
	ctx, cancel := context.WithTimeout(run, cardSigninLimit)
	s := &cardSignin{private: private, CardSignin: CardSignin{Flow: rand.Text(), CardID: id, Phase: SigninPreparing}, cancel: cancel}
	k.cancelSignin(false)
	k.mu.Lock()
	k.signin = s
	begun := s.CardSignin
	k.mu.Unlock()
	go func() {
		defer release()
		defer cancel()
		err := k.signIn(ctx, s)
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%d 分钟内没有完成登录，请重试", cardSigninLimit/time.Minute)
		}
		if err == nil {
			// The card can be chosen as soon as the window hears about it.
			_, _ = k.c.refreshCloudGrants(run)
		}
		var no *refusal
		if errors.As(err, &no) && no.pause != nil {
			err = errors.New(pauseText(no.pause.Text)) // what to do about it is a button
			k.c.publishSnapshot()
		}
		k.finish(s, func() {
			if s.Phase = SigninDone; err != nil {
				s.Phase, s.Error = SigninFailed, UserErrorText(oauth.SanitizeError(err))
			}
		})
		k.c.triggerGrantsRefresh()
	}()
	return begun, nil
}

func (k *cardKeeper) cancelSignin(leaving bool) {
	k.mu.Lock()
	s := k.signin
	k.mu.Unlock()
	if s != nil {
		k.cancel(s, leaving)
	}
}

// cancel ends a sign-in. Whoever is only leaving, to end or to replace a program,
// does not give up a login that OpenAI has given already: it is still saved.
func (k *cardKeeper) cancel(s *cardSignin, leaving bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if leaving && s.Phase == SigninSaving {
		return
	}
	k.finishLocked(s, func() { s.Phase, s.Error = SigninFailed, "你取消了登录" })
}

// dropSignin is what a person does. The shell may not know the flow yet, and this
// program not any more, for it has started again.
func (k *cardKeeper) dropSignin(flow, card string, at click) error {
	if k.c.wantedSince(card, at) {
		return nil // They have begun with the same card again.
	}
	k.mu.Lock()
	s := k.signin
	k.mu.Unlock()
	if s != nil && s.CardID == card && (flow == "" || flow == s.Flow) {
		k.cancel(s, false)
	}
	return k.c.cancelled(card, at)
}

func (k *cardKeeper) signingIn() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.signin != nil && !k.signin.ended
}

// finish sets the end of a sign-in, unless it has one.
func (k *cardKeeper) finish(s *cardSignin, set func()) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.finishLocked(s, set)
}

func (k *cardKeeper) finishLocked(s *cardSignin, set func()) bool {
	if s.ended {
		return false
	}
	s.ended, s.Link, s.Email = true, "", ""
	set()
	s.cancel()
	return true
}

func (k *cardKeeper) find(flow string) *cardSignin {
	k.mu.Lock()
	defer k.mu.Unlock()
	if s := k.signin; s != nil && s.Flow == flow {
		return s
	}
	return nil
}

func (k *cardKeeper) status(flow string) (any, error) {
	view, _ := k.c.cardView()
	paused := k.restsFor()
	k.mu.Lock()
	defer k.mu.Unlock()
	if s := k.signin; s != nil && s.Flow == flow {
		if s.Paused != "" && k.c.signinClearSince(s.pausedAt) {
			s.Paused = ""
		} else if now := k.c.clock(); s.Paused != "" && now.since(s.pausedAsk) >= pausedAsk {
			s.pausedAsk = now
			k.c.triggerGrantsRefresh()
		}
		if card := view.card(s.CardID); card != nil && card.HideInfo {
			s.HideInfo = true // keep this window private for its entire lifetime
		}
		out := s.CardSignin
		if out.Phase != SigninOpen {
			out.Email = ""
		}
		out.Paused = cmp.Or(paused, out.Paused)
		return out, nil
	}
	return nil, errNoSignin
}

// restsFor is why this computer may not use an account now, empty if it may.
func (k *cardKeeper) restsFor() string {
	k.c.mu.Lock()
	defer k.c.mu.Unlock()
	if p := k.c.pauseLocked(); p != nil {
		return pauseText(p.Text)
	}
	return ""
}

// pausedAsk is how often the server is asked whether a sign-in may go on.
const pausedAsk = 5 * time.Second

// refusedForAddress notes that the server gives this sign-in nothing. It says so
// also for a computer that is not paused, because it used no account before.
// Called with mu held.
func (s *cardSignin) refusedForAddress(err error, now sentAt) {
	var no *refusal
	if errors.As(err, &no) && no.code == "ip_paused" {
		s.Paused, s.pausedAt, s.pausedAsk = pauseText(no.text), now, now
	}
}

// signIn waits until somebody has signed in on OpenAI's page, and stores what
// comes of it.
func (k *cardKeeper) signIn(ctx context.Context, s *cardSignin) (err error) {
	if done, err := k.reportEarlier(ctx, s); done {
		return err
	}
	var start struct {
		Flow, Email, Rules string
		HideInfo           bool
		CanClose           bool
		Mail               bool
		Mailbox            *bool // older servers only hand out codes that they read
	}
	rctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	err = k.c.exclusiveRequest(rctx, http.MethodPost, "login/start", signinStartRequest{ID: s.CardID, Private: s.private}, &start)
	cancel()
	if err != nil {
		return err
	}
	if start.CanClose {
		defer func() {
			if err == nil {
				return // result already closed the flow
			}
			end, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer stop()
			_ = k.c.exclusiveRequest(end, http.MethodPost, "login/close", map[string]string{"id": s.CardID, "flow": start.Flow}, nil)
		}()
	}
	k.mu.Lock()
	s.HideInfo = s.HideInfo || start.HideInfo
	s.Accepted = true
	k.mu.Unlock()
	a, err := k.begin(ctx, k.c.OpenAI, newHiddenCommand)
	if err != nil {
		return err
	}
	defer a.End()
	k.mu.Lock()
	if !s.ended {
		s.Phase, s.Link, s.Email, s.Rules, s.Mail, s.remote = SigninOpen, a.Link, start.Email, start.Rules, start.Mail, start.Flow
		s.Mailbox = start.Mail && (start.Mailbox == nil || *start.Mailbox)
	}
	k.mu.Unlock()
	go func() {
		select {
		case <-ctx.Done():
		case <-a.Agreed:
			k.mu.Lock()
			s.Agreed = true
			k.mu.Unlock()
		}
	}()
	b, err := a.Wait(ctx)
	if err != nil {
		return err
	}
	k.mu.Lock()
	if s.ended {
		k.mu.Unlock()
		k.revoke(ctx, cardLogin{Tokens: CodexAuthTokens{RefreshToken: b.RefreshToken}}) // nobody else will
		return context.Canceled
	}
	s.Phase, s.Link = SigninSaving, ""
	refused := s.refused
	// Until it is on the disk, the end of the program or an update waits for it
	// like for a renewal.
	k.renewals.Add(1)
	k.mu.Unlock()
	saved := sync.OnceFunc(func() { k.renewals.Add(-1) })
	defer saved()

	k.c.mu.Lock()
	device := k.c.cfg.DeviceID
	k.c.mu.Unlock()
	ui := oauth.ExtractUserInfo(b.IDToken, b.AccessToken)
	l := cardLogin{CardID: s.CardID, DeviceID: device, Version: 1, Owed: owedSignIn, Flow: start.Flow, PasswordRefused: refused, AgreedAt: k.c.Now(),
		Tokens: CodexAuthTokens{IDToken: b.IDToken, AccessToken: b.AccessToken, RefreshToken: b.RefreshToken, AccountID: cmp.Or(ui.ChatGPTAccountID, b.ChatGPTAccountID)}}
	if !strings.EqualFold(strings.TrimSpace(ui.Email), start.Email) {
		k.revoke(ctx, l)
		if start.HideInfo || s.private {
			return errors.New("登录的不是这个账号。请重新点「一键上号」")
		}
		return errors.New("登录的不是这个账号。请重新点「一键上号」，在登录页用 " + start.Email + " 登录")
	}
	k.work.Lock()
	defer k.work.Unlock()
	k.mu.Lock()
	over := s.ended
	k.mu.Unlock()
	if over { // cancelled, or its user signed out of ACCTS
		k.revoke(ctx, l)
		return context.Canceled
	}
	// The program may be about to end, or the time is up. The login is there all
	// the same, and goes out later.
	if err = k.files.put(l); err != nil {
		k.revoke(ctx, l)
		return errNotSaved
	}
	saved()
	return k.report(ctx, s, l, 3)
}

// report tells the server about a login that somebody has signed in for. If it
// does not hear that now, the login stays here and goes out later, see pass.
// Called with work held.
func (k *cardKeeper) report(ctx context.Context, s *cardSignin, l cardLogin, tries int) error {
	var answer cardAnswer
	var err error
	for try := range tries {
		if try > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
		// It may have been renewed on the way.
		if now, kept := k.files.get(l.CardID); !kept || now.Owed != owedSignIn {
			break
		} else if answer, err = k.settle(ctx, now); err == nil {
			break
		}
	}
	now, kept := k.files.get(l.CardID)
	if err == nil && kept && (now.Owed == "" || now.Owed == owedRenewal) {
		return nil // the server has it, and at most hears of a newer version later
	}
	if err == nil && answer.Fault != "" {
		k.mu.Lock()
		s.Fault, s.Outcome, s.NewID = answer.Fault, answer.Outcome, answer.NewID
		k.mu.Unlock()
		return errors.New(refusedAccount(answer))
	}
	if err == nil {
		return errors.New("这次登录已经失效，请重新点「一键上号」")
	}
	if kept && now.Owed == owedSignIn && !errors.Is(err, errNotSaved) {
		k.mu.Lock()
		s.Kept = true
		k.mu.Unlock()
		k.c.publishSnapshot()
		return errors.New("登录成功了，但暂时连不上服务器。联网后会自动完成，不用重新登录")
	}
	return err
}

// reportEarlier finishes an earlier sign-in to the same card that the server has
// not heard of. Nobody has to sign in again for that. done is false if there is
// none, or if the server does not take it any more.
func (k *cardKeeper) reportEarlier(ctx context.Context, s *cardSignin) (done bool, err error) {
	if l, ok := k.files.get(s.CardID); !ok || l.Owed != owedSignIn {
		return false, nil
	}
	k.c.mu.Lock()
	device := k.c.cfg.DeviceID
	k.c.mu.Unlock()
	k.work.Lock()
	defer k.work.Unlock()
	l, ok := k.files.get(s.CardID)
	if !ok || l.DeviceID != device || l.Owed == owedEnd {
		return false, nil
	}
	if l.Owed != owedSignIn {
		return true, nil // it has just gone out
	}
	// What the server has by now. Only a list from after the last report says so,
	// and one may just have been under way.
	_, _ = k.c.refreshCloudGrants(ctx)
	err = k.report(ctx, s, l, 1)
	_, kept := k.files.get(s.CardID)
	k.mu.Lock()
	defer k.mu.Unlock()
	return kept || s.Fault != "", err
}

// unreportedWait is for renewing a login and, if the disk does not take it, for
// having the server save it.
var unreportedWait = 25 * time.Second // a variable for tests

// renewUnreported gets new tokens for a login that the server has not heard of
// for so long that its access token has ended, and reports it. It stays one that
// is still to be reported as a sign-in. Called with work held.
func (k *cardKeeper) renewUnreported(ctx context.Context, l cardLogin) (cardAnswer, error) {
	var none cardAnswer
	if v, heard := k.c.cardView(); !heard || v.paused != nil || k.paused(l.CardID) {
		return none, errCardTokens
	}
	// OpenAI replaces the refresh token. Leaving now would lose the new one.
	k.renewals.Add(1)
	saved := sync.OnceFunc(func() { k.renewals.Add(-1) })
	defer saved()
	if ctx.Err() != nil || k.c.handoff.Load() {
		return none, errCardTokens // The program is about to end. The next one does it.
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unreportedWait)
	defer cancel()
	res, err := k.c.OpenAI.Refresh(rctx, l.Tokens.RefreshToken, "")
	if errors.Is(err, oauth.ErrTerminalAuth) {
		k.drop(l.CardID)
		return none, errors.New("这次登录已经失效，请重新点「一键上号」")
	}
	if err != nil {
		k.hold(l.CardID, cardRenewRetry)
		return none, errCardTokens
	}
	l.Version++
	l.Tokens.AccessToken, l.Tokens.RefreshToken = res.Bundle.AccessToken, res.Bundle.RefreshToken
	if res.Bundle.IDToken != "" {
		l.Tokens.IDToken = res.Bundle.IDToken
	}
	for k.files.put(l) != nil {
		// With a full disk, only the server can save it. Without an answer it may
		// have done so. That must not be undone: the next list tells.
		out, err := k.tell(rctx, l)
		if now, kept := k.files.get(l.CardID); out.OK || !kept || now.Version >= l.Version {
			return out, err // it has it, or does not want it
		}
		select {
		case <-rctx.Done():
			return out, errNotSaved
		case <-time.After(2 * time.Second):
		}
	}
	saved()
	if ctx.Err() != nil {
		return none, errCardTokens // The program ends. The report is on the disk.
	}
	return k.tell(ctx, l)
}

// refusedAccount explains what happens after OpenAI refused an account.
func refusedAccount(a cardAnswer) string {
	why := map[string]string{
		signin.FaultPassword: "OpenAI 没有接受密码", signin.FaultCode: "两步验证没有通过", signin.FaultBlocked: "账号已被 OpenAI 停用",
		signin.FaultMissing: "OpenAI 上没有这个账号", signin.FaultMail: "收不到邮箱验证码", signin.FaultPlan: "账号的套餐和购买的不同",
	}[a.Fault]
	then := map[string]string{
		store.FaultReplaced: "已经自动换了一个新账号，剩余时间不变，请重新点「一键上号」",
		store.FaultWaiting:  "正在为你准备新账号，到货后自动补发，剩余时间不变",
	}[a.Outcome]
	return cmp.Or(why, "这个账号登录不了") + "。" + cmp.Or(then, "请联系管理员处理") + "。"
}

// failSignin reports that OpenAI refuses the account itself.
func (k *cardKeeper) failSignin(ctx context.Context, flow, fault string) (any, error) {
	s := k.find(flow)
	if s == nil || !k.finish(s, func() { s.Phase = SigninSaving }) {
		return k.status(flow)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	k.mu.Lock()
	remote, refused := s.remote, s.refused
	k.mu.Unlock()
	var answer cardAnswer
	err := k.c.exclusiveRequest(ctx, http.MethodPost, "login/result", map[string]any{"id": s.CardID, "flow": remote, "fault": fault, "passwordRefused": refused}, &answer)
	k.mu.Lock()
	s.Phase, s.Fault = SigninFailed, fault
	if err != nil {
		s.Error = err.Error()
	} else {
		s.Outcome, s.NewID, s.Error = answer.Outcome, answer.NewID, refusedAccount(answer)
	}
	k.mu.Unlock()
	if _, err := k.c.refreshCloudGrants(ctx); err != nil {
		k.c.triggerGrantsRefresh()
	}
	return k.status(flow)
}

// A lost login is not a rejected password. End before the mail timer can
// report an account fault or replace the card.
func (k *cardKeeper) lostWindowLocked(s *cardSignin, err error) bool {
	var no *refusal
	if !s.private || !s.HideInfo || s.Phase != SigninOpen || s.Agreed {
		return false
	}
	if !errors.As(err, &no) || no.pause != nil || no.code == "ip_paused" || (no.code != "flow_missing" && no.status != http.StatusForbidden) {
		return false
	}
	return k.finishLocked(s, func() { s.Phase, s.Error = SigninFailed, errNoSignin.Error() })
}

// lookForMail asks once.
func (k *cardKeeper) lookForMail(s *cardSignin) {
	k.c.mu.Lock()
	run := k.c.runCtx
	k.c.mu.Unlock()
	ctx, cancel := context.WithTimeout(run, 12*time.Second)
	defer cancel()
	k.mu.Lock()
	body, plain := map[string]any{"id": s.CardID, "field": "mail", "flow": s.remote}, s.plain
	resent := s.resent
	if s.visit == "" && plain == 0 {
		plain = 1
	}
	if plain < 2 {
		body["waits"], body["resent"], body["passwordRefused"] = true, s.resent, s.refused
	}
	if plain < 1 {
		body["visit"] = s.visit
	}
	k.mu.Unlock()
	var out struct {
		Value  string
		WaitMs int64
		Visit  bool
	}
	err := k.c.exclusiveRequest(ctx, http.MethodPost, "secret", body, &out)
	var no *refusal
	old := errors.As(err, &no) && no.status == http.StatusBadRequest && plain < 2
	if old {
		plain, err = plain+1, nil // an older server does not know what it was asked
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.lostWindowLocked(s, err) {
		return
	}
	s.refusedForAddress(err, k.c.clock())
	if s.visit != "" || plain > 1 {
		s.plain = max(s.plain, plain)
	}
	if s.resent != resent { // OpenAI has sent another mail since
		s.mail = mailbox{}
		return
	}
	if err == nil && !old && plain < 2 && out.Value == "" && out.WaitMs <= 0 {
		out.WaitMs = -1 // the time is over, unlike without an answer
	}
	// For a code of an email, the time is how much longer to wait for it.
	s.mail = mailbox{code: store.ExclusiveSecret{Value: out.Value, ExpiresInMs: out.WaitMs, Visit: out.Visit}, err: err}
}

// signinSecret passes one value from the server to the sign-in window. It is
// never stored or logged. A code from the mailbox is empty until it arrives.
func (k *cardKeeper) signinSecret(ctx context.Context, flow, field string, refused bool, resent int, visit string) (any, error) {
	paused := k.restsFor()
	k.mu.Lock()
	s := k.signin
	if s == nil || s.Flow != flow || s.Phase != SigninOpen {
		k.mu.Unlock()
		return nil, errNoSignin
	}
	if paused = cmp.Or(paused, s.Paused); paused != "" {
		s.mail.code, s.mail.err = store.ExclusiveSecret{}, nil
		k.mu.Unlock()
		return nil, errors.New(paused)
	}
	s.refused = s.refused || refused
	if resent > s.resent { // what was found is the code of an older mail
		s.resent, s.mail.code, s.mail.err = resent, store.ExclusiveSecret{}, nil
	}
	if field == "mail" {
		s.visit = visit
	}
	body := map[string]string{"id": s.CardID, "field": field, "flow": s.remote}
	if field == "mail" {
		// What the last look found, and another one if that was nothing.
		found := s.mail
		s.mail.code, s.mail.err = store.ExclusiveSecret{}, nil
		if !found.busy && found.code.Value == "" {
			s.mail.busy = true
			go k.lookForMail(s)
		}
		k.mu.Unlock()
		return found.code, found.err
	}
	k.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var out store.ExclusiveSecret
	err := k.c.exclusiveRequest(ctx, http.MethodPost, "secret", body, &out)
	if err == nil && out.Value == "" {
		err = errors.New("服务器响应无效，请稍后重试")
	}
	if err != nil {
		k.mu.Lock()
		k.lostWindowLocked(s, err)
		s.refusedForAddress(err, k.c.clock())
		k.mu.Unlock()
		return nil, err
	}
	return out, nil
}
