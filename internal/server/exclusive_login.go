package server

import (
	"context"
	"errors"
	"net/http"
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

	// ownLoginGrace is how many seconds a computer may go on with its own login
	// without hearing from the server. It never lasts beyond the service.
	ownLoginGrace = 24 * 60 * 60

	// How long the code of a sign-in can be read from the mailbox.
	signinTTL = 20 * time.Minute
)

func clientLoginSupported(r *http.Request) bool {
	for f := range strings.SplitSeq(r.Header.Get(featuresHeader), ",") {
		if strings.TrimSpace(f) == featureClientLogin {
			return true
		}
	}
	return false
}

// signinFlow is a sign-in that is under way on a computer. OpenAI may send a
// code by email, and only a later mail than seen has it.
type signinFlow struct {
	id, card string
	start    time.Time
	seen     inbox.Mail
}

// signinFlows has the latest sign-in of each computer.
type signinFlows struct {
	mu   sync.Mutex
	open map[string]signinFlow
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
}

func (s *signinFlows) get(device, id, card string, now time.Time) (signinFlow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.open[device]
	return f, ok && f.id == id && f.card == card && now.Sub(f.start) <= signinTTL
}

func (s *signinFlows) saw(device, id string, m inbox.Mail) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.open[device]; ok && f.id == id {
		f.seen = m
		s.open[device] = f
	}
}

func (s *Server) readInbox(ctx context.Context, link, address string) (inbox.Mail, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return inbox.Read(ctx, s.inbox, link, address)
}

func (s *Server) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	d, ok := s.agentExclusiveCard(w, r, &body, &body.ID)
	if !ok || !s.admit(w, "登录过于频繁，请过几分钟再试", usageQuota{"exclusive-login:" + d.ID, 6, 10 * time.Minute}) {
		return
	}
	start, err := s.store.StartDeviceLogin(d.TenantID, d.ID, body.ID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	f := signinFlow{id: start.Flow, card: body.ID, start: s.store.Now()}
	if start.Inbox != "" {
		// Without the latest mail, only its time tells an old code from a new one.
		f.seen, _ = s.readInbox(r.Context(), start.Inbox, start.Email)
	}
	s.signins.set(d.ID, f)
	reply := map[string]any{"flow": f.id, "email": start.Email, "plan": start.Plan, "mail": start.Inbox != ""}
	if start.Rules != "" {
		reply["rules"] = start.Rules
	}
	writeJSON(w, http.StatusOK, reply)
}

// mailCode returns the code that OpenAI sent by email during a sign-in, or an
// empty one while it has not arrived. Each code is handed out once: if OpenAI
// refuses it, a newer mail has the right one.
func (s *Server) mailCode(w http.ResponseWriter, r *http.Request, d store.Device, card, flow string) {
	if !s.admit(w, "查看过于频繁，请稍后再试", usageQuota{"exclusive-mail:" + d.ID, 40, time.Minute}) {
		return
	}
	link, address, err := s.store.ExclusiveInbox(d.TenantID, d.ID, card)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	f, ok := s.signins.get(d.ID, flow, card, s.store.Now())
	if !ok {
		writeCodedErr(w, http.StatusConflict, "flow_missing", "这次登录已经过期，请重新开始", nil)
		return
	}
	m, err := s.readInbox(r.Context(), link, address)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	var out store.ExclusiveSecret
	if m.Since(f.seen, f.start) {
		if err = s.store.RecordAudit(d.TenantID, store.DeviceOwner(d.ID), "exclusive.mail_code", "exclusive", card, "设备读取了邮箱验证码"); err != nil {
			writeStoreErr(w, err)
			return
		}
		s.signins.saw(d.ID, flow, m)
		out.Value = m.Code()
	}
	writeJSON(w, http.StatusOK, out)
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
	if body.Fault == "" {
		in := body.input()
		in.PasswordRefused = body.PasswordRefused
		err := s.store.SaveDeviceLogin(d.TenantID, d.ID, body.ID, body.Flow, in)
		if err == nil {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		if !errors.Is(err, store.ErrPlanMismatch) {
			writeStoreErr(w, err)
			return
		}
		body.Fault = signin.FaultPlan
	}
	out, err := s.store.FailDeviceLogin(d.TenantID, d.ID, body.ID, body.Flow, body.Fault)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": false, "fault": body.Fault, "outcome": out.Outcome, "newId": out.CardID})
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
			Mode    *string   `json:"mode"`
			Testers *[]string `json:"testers"`
			Rules   *string   `json:"rules"`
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
			var testers []string
			if body.Testers != nil {
				testers = append([]string{}, *body.Testers...)
			}
			if err := s.store.SetClientLogin(*body.Mode, testers, a.actor()); err != nil {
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
	if err := s.store.EditExclusive(r.PathValue("id"), body, a.actor()); err != nil {
		writeStoreErr(w, err)
		return
	}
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
