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
const cardSigninLimit = 18 * time.Minute

// CardSignin is what the shell needs to know to show the sign-in window. The
// core does not open any window itself.
type CardSignin struct {
	Flow   string `json:"flow"`
	CardID string `json:"id"`
	Phase  string `json:"phase"`
	Link   string `json:"link,omitempty"`
	Email  string `json:"email,omitempty"`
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
	// Paused is why this computer may not use an account now. The sign-in gets
	// nothing more. One that OpenAI has agreed to is stored all the same.
	Paused string `json:"paused,omitempty"`
}

type cardSignin struct {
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
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil, errors.New("参数格式无效")
	}
	k := c.cards
	switch method {
	case "exclusive_login_start":
		if p.ID = strings.TrimSpace(p.ID); p.ID == "" {
			return nil, errors.New("请选择独享账号")
		}
		return k.startSignin(p.ID)
	case "exclusive_login_status":
		return k.status(p.Flow)
	case "exclusive_login_secret":
		return k.signinSecret(ctx, p.Flow, p.Field, p.PasswordRefused, p.Resent, p.Visit)
	case "exclusive_login_fail":
		return k.failSignin(ctx, p.Flow, p.Fault)
	default: // exclusive_login_cancel
		if s := k.find(p.Flow); s != nil {
			k.finish(s, func() { s.Phase, s.Error = SigninFailed, "你取消了登录" })
		}
		return k.status(p.Flow)
	}
}

func (k *cardKeeper) startSignin(id string) (any, error) {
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
	s := &cardSignin{CardSignin: CardSignin{Flow: rand.Text(), CardID: id, Phase: SigninPreparing}, cancel: cancel}
	k.cancelSignin()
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

func (k *cardKeeper) cancelSignin() {
	k.mu.Lock()
	s := k.signin
	k.mu.Unlock()
	if s != nil {
		k.finish(s, func() { s.Phase, s.Error = SigninFailed, "你取消了登录" })
	}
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
	if s.ended {
		return false
	}
	s.ended, s.Link = true, ""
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
		out := s.CardSignin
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
func (k *cardKeeper) signIn(ctx context.Context, s *cardSignin) error {
	var start struct {
		Flow, Email, Rules string
		Mail               bool
		Mailbox            *bool // older servers only hand out codes that they read
	}
	rctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	err := k.c.exclusiveRequest(rctx, http.MethodPost, "login/start", map[string]string{"id": s.CardID}, &start)
	cancel()
	if err != nil {
		return err
	}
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
	b, err := a.Wait(ctx)
	if err != nil {
		return err
	}
	k.mu.Lock()
	if s.ended {
		k.mu.Unlock()
		return context.Canceled
	}
	s.Phase, s.Link = SigninSaving, ""
	refused := s.refused
	k.mu.Unlock()

	k.c.mu.Lock()
	device := k.c.cfg.DeviceID
	k.c.mu.Unlock()
	ui := oauth.ExtractUserInfo(b.IDToken, b.AccessToken)
	l := cardLogin{CardID: s.CardID, DeviceID: device, Version: 1, Owed: owedSignIn, Flow: start.Flow, PasswordRefused: refused,
		Tokens: CodexAuthTokens{IDToken: b.IDToken, AccessToken: b.AccessToken, RefreshToken: b.RefreshToken, AccountID: cmp.Or(ui.ChatGPTAccountID, b.ChatGPTAccountID)}}
	if !strings.EqualFold(strings.TrimSpace(ui.Email), start.Email) {
		k.revoke(ctx, l)
		return errors.New("登录的不是这个账号。请重新点「一键上号」，在登录页用 " + start.Email + " 登录")
	}
	k.work.Lock()
	defer k.work.Unlock()
	if ctx.Err() != nil { // its user signed out of ACCTS
		k.revoke(ctx, l)
		return ctx.Err()
	}
	if err = k.files.put(l); err != nil {
		k.revoke(ctx, l)
		return errors.New("登录成功了，但无法保存到本机，请检查磁盘空间后重试")
	}
	var answer cardAnswer
	for try := range 3 {
		if try > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
		var no *refusal
		if answer, err = k.settle(ctx, l); err == nil || errors.As(err, &no) && no.final() {
			break
		}
	}
	switch {
	case err == nil && !answer.OK:
		k.mu.Lock()
		s.Fault, s.Outcome, s.NewID = answer.Fault, answer.Outcome, answer.NewID
		k.mu.Unlock()
		return errors.New(refusedAccount(answer))
	case err != nil:
		if _, kept := k.files.get(l.CardID); kept {
			return errors.New("登录成功了，但暂时连不上服务器。联网后会自动完成，不用重新登录")
		}
	}
	return err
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
		s.refusedForAddress(err, k.c.clock())
		k.mu.Unlock()
		return nil, err
	}
	return out, nil
}
