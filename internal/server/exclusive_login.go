package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// Exclusive cards that are signed in to on their owner's computer. The computer
// renews that login and reads the quota. The server has a backup, which it only
// uses when the administrator asks for it, and to revoke it in the end.

const (
	// A client names what it can do in this header when it reads its state.
	featuresHeader     = "X-ACCTS-Features"
	featureClientLogin = "client-login"
	featureHiddenInfo  = "hidden-info"
	featureCoveredMail = "covered-mail"

	// ownLoginGrace is how many seconds a computer may go on with its own login
	// without hearing from the server. It never lasts beyond the service.
	ownLoginGrace = 24 * 60 * 60

	// How long the code of a sign-in can be read from the mailbox.
	signinTTL = 20 * time.Minute
)

func clientLoginSupported(r *http.Request) bool { return hasFeature(r, featureClientLogin) }

// signinFlow is a sign-in that is under way on a computer. OpenAI may send a
// code by email, and only a later mail than seen has it.
type signinFlow struct {
	id, card    string
	resumed     bool // mail polling resumed after a server restart
	coveredMail bool
	private     bool   // the shell can sign in without offering to copy credentials
	device      string // its name
	start       time.Time
	seen        inbox.Mail
	used        []usedCode
	closed      bool // the website has nothing for this account
	// compared is closed once seen is known, or blind: it never will be. It is nil
	// if nobody looks for it anymore.
	compared chan struct{}
	blind    bool
	replied  time.Time // when the computer heard that the sign-in goes on
	owner    store.MailSource
	mail     mailWait
}

// signinFlows has the latest sign-in of each computer.
type signinFlows struct {
	mu   sync.Mutex
	open map[string]signinFlow
	news chan struct{} // closed when the administrator may see something else
	over bool
}

func (s *signinFlows) set(device string, f signinFlow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		s.open = map[string]signinFlow{}
	}
	for id, old := range s.open {
		if f.start.Sub(old.start) > signinTTL {
			delete(s.open, id)
		}
	}
	s.open[device] = f
	s.changedLocked()
}

// usedCode is a code that the computer has got.
type usedCode struct {
	code string
	at   time.Time
	sent int // how often the computer had a new mail sent before
}

// saw notes what the latest mail was when a sign-in began. If the answer took so
// long that the mail is from after the computer went on, it is the one that the
// sign-in waits for, and says nothing about the time before.
func (s *signinFlows) saw(device, id string, m inbox.Mail, err error) {
	s.change(func(d string, f *signinFlow) bool {
		if d != device || f.id != id {
			return false
		}
		late := !f.replied.IsZero() && m.Sent().After(f.replied)
		if f.blind, f.closed = err != nil || late, errors.Is(err, inbox.ErrClosed); !f.blind {
			f.seen = m
		}
		return true
	})
}

// reply notes that the computer goes on now, and returns the sign-in as it is.
func (s *signinFlows) reply(device string, f signinFlow, now time.Time) signinFlow {
	s.change(func(d string, at *signinFlow) bool {
		if d != device || at.id != f.id {
			return false
		}
		at.replied = now
		f = *at
		return true
	})
	return f
}

// compare waits until it is known what the latest mail was when the sign-in f
// began, and returns that sign-in as it is then.
func (s *signinFlows) compare(ctx context.Context, device string, f signinFlow) (signinFlow, bool) {
	if f.compared != nil {
		select {
		case <-f.compared:
		case <-ctx.Done():
			return f, false
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if at, ok := s.open[device]; ok && at.id == f.id {
		return at, true
	}
	return f, true
}

// isNew tells whether a mail has the code that this sign-in waits for.
func (f *signinFlow) isNew(m inbox.Mail) bool {
	if !m.Since(f.seen, f.start) {
		return false
	}
	// Since allows for clocks that differ. Without a mail to compare with, that
	// would take the code of a sign-in that was a moment ago. Some links give no
	// time at all.
	if f.blind && m.Sent().Before(f.start) && (f.owner.Kind == inbox.Proof || !m.Sent().IsZero()) {
		return false
	}
	if f.owner.Kind != inbox.Proof {
		return true
	}
	for _, u := range slices.Backward(f.used) {
		if u.code == m.Code() {
			// OpenAI has refused it. Only if it was asked for another mail since then,
			// and sent the same code once more, that may be good.
			return f.mail.sent > u.sent && m.Sent().After(u.at)
		}
	}
	return true
}

// readsMail reports whether the server gets the codes of a method by itself.
func readsMail(kind string) bool {
	return inbox.MethodOf(kind).Read != nil
}

// mailAnswerIn is how long a computer waits for what a mailbox says. It is a
// variable for tests.
var mailAnswerIn = 8 * time.Second

// untilGone is for requests to others: nobody waits for those when the server
// ends.
func (s *Server) untilGone(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	stop := context.AfterFunc(s.gone, cancel)
	return ctx, func() { stop(); cancel() }
}

func (s *Server) readInbox(ctx context.Context, from store.MailSource) (inbox.Mail, error) {
	return inbox.MethodOf(from.Kind).Read(ctx, s.inbox, from.Box())
}

// beginSignin looks for the latest mail before a sign-in goes on. Without it, only
// its time tells an old code from a new one.
func (s *Server) beginSignin(ctx context.Context, device string, f signinFlow, from store.MailSource) signinFlow {
	ctx, cancel := s.untilGone(ctx, mailAnswerIn)
	defer cancel()
	fresh := inbox.MethodOf(from.Kind).Fresh
	if fresh == nil {
		switch {
		case !readsMail(from.Kind):
		case from.Kind == inbox.Link && inbox.CountsFromOpening(from.URL):
			f.blind = true // most sign-ins need no code
		default:
			var err error
			f.seen, err = s.readInbox(ctx, from)
			f.blind = err != nil
		}
		s.signins.set(device, f)
		return f
	}
	// An answer that comes too late for the computer is still about the time
	// before, and must not pass for a new mail.
	id, compared := f.id, make(chan struct{})
	f.compared = compared
	s.signins.set(device, f)
	go func() {
		ctx, cancel := s.untilGone(context.Background(), time.Minute)
		defer cancel()
		m, err := fresh(ctx, s.inbox, from.Box())
		s.signins.saw(device, id, m, err)
		close(compared)
	}()
	f, _ = s.signins.compare(ctx, device, f)
	return s.signins.reply(device, f, s.store.Now())
}

func (s *Server) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	const often = "登录过于频繁，请过几分钟再试"
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok || !s.admit(w, often, usageQuota{"exclusive-start:" + d.ID, 60, 10 * time.Minute}) {
		return
	}
	// A start that the address prevents does not count as a sign-in.
	quota := usageQuota{"exclusive-login:" + d.ID, 6, 10 * time.Minute}
	if wait := s.usageLimits.full(quota); wait > 0 {
		tooFrequent(w, often, wait)
		return
	}
	// Only the start: what is under way has to end properly, or the client takes
	// the refusal for the last word and drops the login.
	if s.refuseSignin(w, r, d, body.ID) || !s.admit(w, often, quota) {
		return
	}
	private := hasFeature(r, featureHiddenInfo)
	covered := private && hasFeature(r, featureCoveredMail)
	start, err := s.store.StartDeviceLoginForClient(d.TenantID, d.ID, body.ID, private, covered)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	f := signinFlow{private: private, coveredMail: covered, id: start.Flow, card: body.ID, device: d.Name, start: s.store.Now()}
	f = s.beginSignin(r.Context(), d.ID, f, start.Mail)
	// Codes that no mailbox gives come from the administrator.
	reply := map[string]any{"flow": f.id, "email": start.Email, "plan": start.Plan, "mail": true, "mailbox": readsMail(start.Mail.Kind) && !f.closed}
	if private {
		reply["canClose"] = true
	}
	if start.HideInfo {
		reply["hideInfo"] = true
	}
	if start.Rules != "" {
		reply["rules"] = start.Rules
	}
	writeJSON(w, http.StatusOK, reply)
}

// Closing the window ends access to login fields. It must not invalidate
// a login that is awaiting upload after a network interruption.
func (s *Server) handleLoginClose(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID   string `json:"id"`
		Flow string `json:"flow"`
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok {
		return
	}
	if err := s.store.CloseSigninWindow(d.ID, body.ID, body.Flow); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.signins.end(func(device string, f signinFlow) bool {
		return d.ID == device && f.card == body.ID && f.id == body.Flow
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// deviceTokens is a login on its way between a computer and the server. Who it
// belongs to is read from the tokens.
type deviceTokens struct {
	Version      int64  `json:"version"`
	AccessToken  string `json:"accessToken,omitempty"`
	RefreshToken string `json:"refreshToken,omitempty"`
	IDToken      string `json:"idToken,omitempty"`
}

func (deviceTokens) String() string   { return "[REDACTED deviceTokens]" }
func (deviceTokens) GoString() string { return "[REDACTED deviceTokens]" }

func (t deviceTokens) input() store.DeviceLoginInput {
	ui := oauth.ExtractUserInfo(t.IDToken, t.AccessToken)
	return store.DeviceLoginInput{Version: t.Version, Email: ui.Email, AccountID: ui.ChatGPTAccountID, UserID: ui.ChatGPTUserID, PlanType: ui.PlanType, ATExpiresAt: ui.Exp,
		Bundle: vault.TokenBundle{AuthMode: "chatgpt", AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, IDToken: t.IDToken, ChatGPTAccountID: ui.ChatGPTAccountID}}
}

// handleLoginResult takes the end of a sign-in: a login, or why OpenAI refused
// the account.
func (s *Server) handleLoginResult(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
		deviceTokens
		PasswordRefused bool   `json:"passwordRefused"`
		Fault           string `json:"fault"`
		Flow            string `json:"flow"`
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok || !s.admit(w, "登录过于频繁，请过几分钟再试", usageQuota{"exclusive-result:" + d.ID, 20, 10 * time.Minute}) {
		return
	}
	fail := func() (store.FaultOutcome, error) {
		return s.store.FailDeviceLogin(d.TenantID, d.ID, body.ID, body.Flow, body.Fault)
	}
	if body.Fault == "" {
		in := body.input()
		in.PasswordRefused = body.PasswordRefused
		err := s.store.SaveDeviceLogin(d.TenantID, d.ID, body.ID, body.Flow, in)
		if err == nil {
			s.coord.WakeLoginChecks()
			s.signins.end(func(device string, f signinFlow) bool { return device == d.ID && f.id == body.Flow })
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		if !errors.Is(err, store.ErrPlanMismatch) {
			writeSigninErr(w, err)
			return
		}
		body.Fault = signin.FaultPlan
		fail = func() (store.FaultOutcome, error) {
			return s.store.RefusePlan(d.TenantID, d.ID, body.ID, body.Flow)
		}
	}
	if body.Fault == signin.FaultMail && body.PasswordRefused {
		// The code was only the way around it. But a computer that may not use an
		// account gets no code, and a client up to 0.7.1 takes that for a missing
		// one. This must not cost the account.
		if hold, _, err := s.ipRefusal(r.Context(), d); err == nil && hold == nil && s.confirmPasswordRefusal(d.ID, body.ID, body.Flow) {
			body.Fault = signin.FaultPassword
		}
	}
	out, err := fail()
	if err != nil {
		writeSigninErr(w, err)
		return
	}
	s.signins.end(func(device string, f signinFlow) bool { return device == d.ID && f.id == body.Flow })
	if out.Outcome == store.FaultLater {
		// Clients show this text instead of saying that the account is no good.
		writeCodedErr(w, http.StatusConflict, "mail_late", "还没收到邮箱验证码，请稍后再点一次「一键上号」", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": false, "fault": body.Fault, "outcome": out.Outcome, "newId": out.CardID})
}

// A missing code during a server restart is not evidence of a bad password.
// Keep the normal handling for accounts with visible details.
func (s *Server) confirmPasswordRefusal(device, card, flow string) bool {
	a, err := s.store.Exclusive(card)
	if err != nil || !a.HideInfo {
		return err == nil
	}
	s.signins.mu.Lock()
	defer s.signins.mu.Unlock()
	f, ok := s.signins.open[device]
	return ok && f.card == card && f.id == flow && !f.resumed && !f.mail.asked.IsZero()
}

// writeSigninErr gives every last word about a login a code. Without one the
// computer takes the refusal for that of a gateway or a proxy, and keeps the
// login to report it once more.
func writeSigninErr(w http.ResponseWriter, err error) {
	status, text := storeErrorResponse(err)
	if store.DenialCode(err) == "" && status >= 400 && status < 500 {
		writeCodedErr(w, status, "signin_refused", text, nil)
		return
	}
	writeStoreErr(w, err)
}

// handleLoginTokens stores what a computer got when it renewed its login.
func (s *Server) handleLoginTokens(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
		deviceTokens
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok || !s.admit(w, "上传过于频繁，请稍后再试", usageQuota{"exclusive-tokens:" + d.ID, 30, 10 * time.Minute}) {
		return
	}
	if err := s.store.RenewDeviceLogin(d.TenantID, d.ID, body.ID, body.input()); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.coord.WakeLoginChecks()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleLoginFetch gives a computer its own login back after the server renewed
// it.
func (s *Server) handleLoginFetch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID   string `json:"id"`
		Have int64  `json:"have"`
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok || !s.admit(w, "读取过于频繁，请稍后再试", usageQuota{"exclusive-fetch:" + d.ID, 30, 10 * time.Minute}) {
		return
	}
	version, b, err := s.store.DeviceLoginTokens(d.TenantID, d.ID, body.ID, body.Have)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deviceTokens{Version: version, AccessToken: b.AccessToken, RefreshToken: b.RefreshToken, IDToken: b.IDToken})
}

// handleLoginLost records that OpenAI ended a computer's login.
func (s *Server) handleLoginLost(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID      string `json:"id"`
		Version int64  `json:"version"`
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok {
		return
	}
	if err := s.store.LoseDeviceLogin(d.TenantID, d.ID, body.ID, body.Version); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleExclusiveQuota takes a reading that a computer made with its own login.
func (s *Server) handleExclusiveQuota(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID      string              `json:"id"`
		Plan    string              `json:"plan"`
		Quota   store.QuotaSnapshot `json:"quota"`
		Problem string              `json:"problem"`
		ReadAt  int64               `json:"readAt"` // by the server's clock, in milliseconds
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok || !s.admit(w, "上报过于频繁，请稍后再试", usageQuota{"exclusive-quota:" + d.ID, 60, time.Minute}) {
		return
	}
	body.Quota.ReadAt = body.ReadAt
	suspicious, err := s.store.SaveDeviceQuota(d.TenantID, d.ID, body.ID, body.Plan, body.Quota, body.Problem)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	// A computer can report anything, so the server looks for itself before it
	// takes the card out of use.
	if suspicious {
		if ok, _ := s.usageLimits.allow(usageQuota{"exclusive-verify:" + body.ID, 1, 10 * time.Minute}); ok {
			if err = s.coord.VerifyOwnPlan(r.Context(), body.ID, d.ID); err != nil && r.Context().Err() == nil {
				writeStoreErr(w, err)
				return
			}
		}
	}
	s.coord.QuotaArrived(body.ID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---------- administration ----------

func (s *Server) handleClientLogin(w http.ResponseWriter, r *http.Request, a authCtx) {
	if r.Method == http.MethodPut {
		var body struct {
			Mode  *string `json:"mode"`
			Rules *string `json:"rules"`
			// A page from before the list of websites may still send this.
			Site json.RawMessage `json:"mailSite"`
		}
		if !decodeStrict(w, r, &body, "请检查登录设置", 128<<10) {
			return
		}
		if body.Rules != nil {
			rules := strings.TrimSpace(*body.Rules)
			if rules != "" {
				if _, err := signin.ParseRules([]byte(rules)); err != nil {
					writeErr(w, http.StatusBadRequest, err.Error())
					return
				}
			}
			if err := s.store.SetSigninRules(rules, a.actor()); err != nil {
				writeStoreErr(w, err)
				return
			}
		}
		if body.Mode != nil {
			if err := s.store.SetClientLogin(*body.Mode, a.actor()); err != nil {
				writeStoreErr(w, err)
				return
			}
		}
	}
	set, err := s.store.ClientLoginSettings()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		store.ClientLoginSettings
		BuiltinRules string `json:"builtinRules"`
	}{set, string(signin.BuiltinRules())})
}

func (s *Server) handleExclusiveEdit(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.secureExclusiveIntake(r) {
		writeErr(w, http.StatusForbidden, "请通过 HTTPS 修改独享账号")
		return
	}
	var body store.ExclusiveEdit
	if !decodeStrictJSON(w, r, &body, "请检查要修改的资料") {
		return
	}
	id := r.PathValue("id")
	if err := s.store.EditExclusive(id, body, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
	// If nothing was changed, sign-ins go on.
	s.signins.end(func(device string, f signinFlow) bool {
		if f.card != id {
			return false
		}
		_, err := s.store.SigninBegan(device, id, f.id)
		return errors.Is(err, store.ErrNotFound)
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleOwnLogin(w http.ResponseWriter, r *http.Request, a authCtx) {
	card, login := r.PathValue("id"), r.PathValue("login")
	var err error
	if r.Method == http.MethodDelete {
		err = s.store.EndDeviceLogin(card, login, a.actor())
	} else {
		err = s.coord.RenewOwnLogin(r.Context(), card, login, a.actor())
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
