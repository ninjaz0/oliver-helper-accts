package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
	"github.com/ninjaz0/oliver-helper-accts/internal/mailsite"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// OpenAI may want the code of an email during a sign-in. The server reads it
// from the account's mailbox if it has a link to one. Otherwise, and if nothing
// arrives there, an administrator sees who waits and enters the code. It only
// ever is in memory, for one sign-in on one computer, until that fetches it.

const (
	// How long a computer waits for a code. A client that does not say that the
	// server decides gives up by itself, and starts anew after each code.
	mailWaitTime = 10 * time.Minute
	// An older one needs a few seconds to use a code that it has fetched, so the
	// last ones of its two minutes do not count.
	mailWaitOld = 110 * time.Second
	// The mailbox has this long before the administrator is asked.
	mailBoxFirst = 30 * time.Second
	// The website of inbox.Proof takes a few seconds for an answer and is asked
	// every 10, so this is enough for four or five. The administrator always gets
	// half of the time that is left, which is less for an older client.
	mailProofFirst = time.Minute
	// Asking it once more only helps if there is time for the answer as well.
	mailProofAnswer = 5 * time.Second
	// A computer asks every few seconds. It does not say when it stops.
	mailSilence = 20 * time.Second
	// Too many wrong codes could lock the account.
	mailTries = 3
	// A computer that can look for the code itself has this long before the
	// administrator is asked, and may get what it needs for that so often.
	mailVisitFirst = store.MailVisitWindow
	mailVisits     = store.MailVisitLimit
	// With a code, a sign-in needs a few more steps. Until this is over nobody can
	// say that it did not succeed.
	mailUse = 2 * time.Minute
	// How long a page's question for who waits stays open.
	mailHold = 20 * time.Second
)

// mailWait is what a sign-in's need for a code has come to.
type mailWait struct {
	asked, polled, until time.Time // asked is zero while it does not need one
	seen                 bool      // the administrator is asked
	code                 string    // entered, and not fetched yet
	tries                int       // codes that were entered
	sent                 int       // times that the computer had a new mail sent
	wrong, resent        bool      // what became of the latest code, or mail
	refused              bool      // OpenAI did not accept the password
	canVisit             bool      // the page asked for a visit and has not given up
	visits               int       // times that the computer got what a visit needs
	visited              time.Time // when it did so last, unless it says that nothing came of that
	gave                 time.Time // when the computer got the latest code
}

type mailAsk struct {
	Refused bool
	Waits   bool // for as long as the server says
	Resent  int
	Visit   string // "able" to look on a website, or "failed" to
}

func (f *signinFlow) waiting(now time.Time) bool {
	return !f.mail.asked.IsZero() && now.Before(f.mail.until) && now.Sub(f.mail.polled) <= mailSilence && now.Sub(f.start) <= signinTTL
}

// ask notes that a computer needs a code. The flow it returns has the one that
// was entered for it, if any.
func (s *signinFlows) ask(device, id string, box store.MailSource, in mailAsk, now time.Time) (signinFlow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.open[device]
	if !ok || f.id != id || f.card != box.Card || now.Sub(f.start) > signinTTL || box.HideInfo && (!f.private || now.Sub(f.start) >= store.ExclusiveSigninWindow) {
		return f, false
	}
	m := &f.mail
	f.owner = box
	news := m.asked.IsZero() || in.Refused != m.refused
	if m.asked.IsZero() {
		m.asked = now
		if m.until.IsZero() || !in.Waits {
			m.until = now.Add(mailWaitTime)
			if !in.Waits {
				m.until = now.Add(mailWaitOld)
			}
		}
	}
	if now.Sub(m.until) > mailSilence {
		m.code = ""
	}
	m.polled, m.refused = now, in.Refused
	m.canVisit = in.Visit == "able"
	if in.Visit == "failed" {
		m.visited = time.Time{}
	}
	if in.Resent > m.sent {
		// What was entered before belongs to the older mail.
		m.sent, m.resent, m.wrong, m.code, news = in.Resent, true, false, "", true
	}
	s.open[device] = f
	if news {
		s.changedLocked()
	}
	return f, true
}

// visit allows a computer to get what it needs for the website, while it waits.
func (s *signinFlows) visit(device, id, card string, hidden bool, now time.Time) (ok bool) {
	s.change(func(d string, f *signinFlow) bool {
		if d != device || f.id != id || f.card != card || f.owner.Kind != inbox.Visit || !f.waiting(now) || f.mail.visits >= mailVisits {
			return false
		}
		if hidden && (!f.coveredMail || !f.owner.HideInfo || !f.mail.canVisit || f.mail.code != "" || now.Sub(f.start) >= store.ExclusiveSigninWindow || now.Sub(f.mail.asked) >= mailVisitFirst) {
			return false
		}
		f.mail.visits++
		f.mail.visited = now
		ok = true
		return true
	})
	return ok
}

// busy says whether a sign-in to a card goes on: it waits, or has just got a code.
// A computer does not say that it has found one on the website, so it may have.
// coded only counts those with a code.
func (s *signinFlows) busy(card string, coded bool, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.open {
		if f.card == card && (f.mail.code != "" && f.waiting(now) || now.Sub(f.mail.gave) < mailUse || now.Sub(f.mail.visited) < mailVisitFirst+mailUse || !coded && f.waiting(now)) {
			return true
		}
	}
	return false
}

// close notes that the website has nothing for the account of a sign-in.
func (s *signinFlows) close(device, id string) {
	s.change(func(d string, f *signinFlow) bool {
		if d != device || f.id != id || f.closed {
			return false
		}
		f.closed = true
		return true
	})
}

// enterable: the administrator is asked, or could be faster than the
// website.
func (f *signinFlow) enterable() bool { return f.mail.seen || f.owner.Kind == inbox.Proof }

// readFirst is how long the mailbox has before the administrator is asked.
func (f *signinFlow) readFirst() time.Duration {
	if f.owner.Kind == inbox.Proof {
		return min(mailProofFirst, f.mail.until.Sub(f.mail.asked)/2)
	}
	return mailBoxFirst
}

// needPerson puts a sign-in in front of the administrator.
func (s *signinFlows) needPerson(device, id string) (first bool) {
	s.change(func(d string, f *signinFlow) bool {
		if d != device || f.id != id || f.mail.asked.IsZero() || f.mail.seen {
			return false
		}
		f.mail.seen, first = true, true
		return true
	})
	return first
}

// add brings a sign-in back, unless its computer has begun another one.
func (s *signinFlows) add(device string, f signinFlow) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		s.open = map[string]signinFlow{}
	}
	if _, taken := s.open[device]; taken {
		return false
	}
	s.open[device] = f
	return true
}

// entered says whether the administrator has entered a code meanwhile.
func (s *signinFlows) entered(device, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.open[device]
	return ok && f.id == id && f.mail.code != ""
}

// hand ends the wait for a code, until the page asks for another one, and returns
// the code for the computer: that of the administrator, or else the one of m.
func (s *signinFlows) hand(device, id string, m inbox.Mail, now time.Time) string {
	code := m.Code()
	s.change(func(d string, f *signinFlow) bool {
		if d != device || f.id != id {
			return false
		}
		w := &f.mail
		entered := w.code != ""
		if entered {
			code = w.code
		} else if code == "" {
			return false // it was forgotten a moment ago
		} else {
			f.seen = m
		}
		f.used = append(f.used, usedCode{code, now, w.sent})
		// Asking again after this means that OpenAI did not take it.
		w.asked, w.seen, w.code, w.resent, w.wrong, w.gave = time.Time{}, entered, "", false, entered, now
		return true
	})
	return code
}

// enter takes a code from the administrator, for the computer to fetch. Without
// a code it only says whether one would be taken.
func (s *signinFlows) enter(id, code string, now time.Time) (f signinFlow, problem string) {
	problem = "这次登录已经结束，请等客户再点一次「一键上号」"
	s.change(func(_ string, at *signinFlow) bool {
		if at.id != id || !at.enterable() || !at.waiting(now) {
			return false
		}
		if at.mail.tries >= mailTries {
			problem = fmt.Sprintf("这次登录已经填过 %d 次，请让客户取消后再点一次「一键上号」", mailTries)
			return false
		}
		if f, problem = *at, ""; code == "" {
			return false
		}
		at.mail.tries++
		at.mail.code = code
		return true
	})
	if problem == "" && code != "" {
		time.AfterFunc(mailSilence, func() { s.forget(id, code) })
	}
	return f, problem
}

// forget drops a code that nobody came for.
func (s *signinFlows) forget(id, code string) {
	s.change(func(_ string, f *signinFlow) bool {
		if f.id != id || f.mail.code != code {
			return false
		}
		f.mail.code = ""
		return true
	})
}

// end forgets the sign-ins that match.
func (s *signinFlows) end(over func(device string, f signinFlow) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for device, f := range s.open {
		if over(device, f) {
			delete(s.open, device)
		}
	}
	s.changedLocked()
}

func (s *signinFlows) change(with func(device string, f *signinFlow) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for device, f := range s.open {
		if with(device, &f) {
			s.open[device] = f
			s.changedLocked()
		}
	}
}

// changedLocked wakes the pages that wait for news.
func (s *signinFlows) changedLocked() {
	if s.news != nil {
		close(s.news)
		s.news = nil
	}
}

// shut lets go of them for good.
func (s *signinFlows) shut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.over = true
	s.changedLocked()
}

// mailWaiting is one line for the administrator.
type mailWaiting struct {
	Flow            string `json:"flow"`
	CardID          string `json:"cardId"`
	Customer        string `json:"customer"`
	Email           string `json:"email"`
	Device          string `json:"device"`
	Site            string `json:"site,omitempty"` // to look for the code at
	SiteName        string `json:"siteName,omitempty"`
	OrderID         string `json:"orderId,omitempty"` // it can get another account
	Until           int64  `json:"until"`             // by the server's clock, in milliseconds
	Wrong           bool   `json:"wrong,omitempty"`
	Resent          bool   `json:"resent,omitempty"`
	PasswordRefused bool   `json:"passwordRefused,omitempty"`
	Auto            bool   `json:"auto,omitempty"` // the server still looks for it
}

// waits lists who needs a code now, the shortest time left first. news is closed
// once there may be another answer, and nil if the server ends.
func (s *signinFlows) waits(now time.Time) (list []mailWaiting, news <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list = []mailWaiting{}
	for _, f := range s.open {
		if m := f.mail; f.enterable() && m.code == "" && f.waiting(now) {
			site := ""
			if f.owner.Kind == inbox.Site || f.owner.Kind == inbox.Visit || f.owner.Kind == inbox.Proof {
				site = f.owner.URL
			}
			list = append(list, mailWaiting{Site: site, SiteName: f.owner.Website.Name, Flow: f.id, CardID: f.card, Customer: f.owner.Customer, Email: f.owner.Address, Device: f.device, OrderID: f.owner.Order,
				Until: m.until.UnixMilli(), Wrong: m.wrong, Resent: m.resent, PasswordRefused: m.refused, Auto: !m.seen})
		}
	}
	slices.SortFunc(list, func(a, b mailWaiting) int { return cmp.Or(cmp.Compare(a.Until, b.Until), cmp.Compare(a.Flow, b.Flow)) })
	if s.over {
		return list, nil
	}
	if s.news == nil {
		s.news = make(chan struct{})
	}
	return list, s.news
}

// mailAnswer is empty while no code has arrived.
type mailAnswer struct {
	Value string `json:"value"`
	// WaitMs is how much longer the computer shall wait.
	WaitMs int64 `json:"waitMs"`
	// Visit: it shall look for the code on the website itself.
	Visit bool `json:"visit,omitempty"`
}

func (mailAnswer) String() string   { return "[REDACTED mailAnswer]" }
func (mailAnswer) GoString() string { return "[REDACTED mailAnswer]" }

// mailCode returns the code that OpenAI sent by email during a sign-in, or an
// empty one while it has not arrived. Each code is handed out once: if OpenAI
// refuses it, a newer mail has the right one.
func (s *Server) mailCode(w http.ResponseWriter, r *http.Request, d store.Device, card, flow string, in mailAsk) {
	if !s.admit(w, "查看过于频繁，请稍后再试", usageQuota{"exclusive-mail:" + d.ID, 40, time.Minute}) {
		return
	}
	box, err := s.store.ExclusiveInbox(d.TenantID, d.ID, card)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	now := s.store.Now()
	if box.HideInfo {
		window, e := s.store.SigninMailWindow(d.ID, card, flow)
		if e != nil {
			writeCodedErr(w, http.StatusConflict, "flow_missing", "这次登录已经结束，请重新点「一键上号」", nil)
			return
		}
		// A rejected code starts another wait, not another visit window.
		if in.Visit == "able" && now.Sub(window.Asked) >= mailVisitFirst {
			in.Visit = "failed"
		}
		// Rebuild only the wait. A restart cannot extend it, grant another
		// visit, or revive a window closed on this or another card.
		s.signins.add(d.ID, signinFlow{id: flow, card: card, device: d.Name, start: window.Began.Add(time.Second), resumed: true, private: true, coveredMail: window.CoveredMail, blind: true,
			mail: mailWait{asked: window.Asked, until: window.Asked.Add(mailWaitTime), visits: window.Visits}})
	}
	f, ok := s.signins.ask(d.ID, flow, box, in, now)
	if !ok && !box.HideInfo {
		// This server may have been started since, and the page of OpenAI still waits.
		// The time is noted in seconds. A mail from the same one is from before.
		if began, err := s.store.SigninBegan(d.ID, card, flow); err == nil && s.signins.add(d.ID, signinFlow{id: flow, card: card, device: d.Name, start: began.Add(time.Second), blind: true}) {
			f, ok = s.signins.ask(d.ID, flow, box, in, now)
		}
	}
	if !ok {
		writeCodedErr(w, http.StatusConflict, "flow_missing", "这次登录已经过期，请重新开始", nil)
		return
	}
	var out mailAnswer
	var found inbox.Mail
	reading := false
	if f.mail.code == "" && readsMail(box.Kind) && !f.closed {
		ctx, cancel := s.untilGone(r.Context(), mailAnswerIn)
		m, err := inbox.Mail{}, error(inbox.Later{})
		known := false
		if f, known = s.signins.compare(ctx, d.ID, f); f.closed {
			err = inbox.ErrClosed
		} else if known {
			m, err = s.readInbox(ctx, box)
		}
		cancel()
		var later inbox.Later
		switch {
		case err == nil && f.isNew(m):
			found = m
		case errors.Is(err, inbox.ErrClosed):
			s.signins.close(d.ID, flow)
		case err == nil:
			reading = now.Sub(f.mail.asked) < f.readFirst()
		case errors.As(err, &later):
			reading = now.Sub(f.mail.asked)+later.In()+mailProofAnswer < f.readFirst()
		}
		// It says nothing about the mailbox that this server ends.
		reading = reading || s.gone.Err() != nil
	}
	entered := s.signins.entered(d.ID, flow)
	if !entered && box.Kind == inbox.Visit && (!box.HideInfo || f.coveredMail) && f.mail.canVisit && f.mail.visits < mailVisits && now.Sub(f.mail.asked) < mailVisitFirst {
		out.Visit, reading = true, true
	}
	if entered || found.Code() != "" {
		if err = s.store.RecordAudit(d.TenantID, store.DeviceOwner(d.ID), "exclusive.mail_code", "exclusive", card, "设备读取了邮箱验证码"); err != nil {
			writeStoreErr(w, err)
			return
		}
		out.Value = s.signins.hand(d.ID, flow, found, s.store.Now())
	} else if !reading {
		if s.signins.needPerson(d.ID, flow) {
			// Without this note the sign-in only is not listed later on.
			if err = s.store.NoteMailWait(card, d.Name); err != nil {
				log.Printf("mail wait: %s", oauth.SanitizeError(err))
			}
		}
	}
	out.WaitMs = max(0, f.mail.until.Sub(s.store.Now()).Milliseconds())
	writeJSON(w, http.StatusOK, out)
}

// mailVisit hands out what a computer needs to look for the code on the website:
// only for an account of this channel, only to the computer that is signing in to
// it, and only while OpenAI's page waits for the code.
func (s *Server) mailVisit(w http.ResponseWriter, d store.Device, card, flow string) {
	from, err := s.store.ExclusiveInbox(d.TenantID, d.ID, card)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	site := from.Website.Rules
	if from.Kind != inbox.Visit || !s.signins.visit(d.ID, flow, card, from.HideInfo, s.store.Now()) {
		writeCodedErr(w, http.StatusConflict, "no_visit", "现在不能从取件网站取验证码", nil)
		return
	}
	job := mailsite.Job{Site: site, HideInfo: from.HideInfo}
	coveredFlow := ""
	if from.HideInfo {
		coveredFlow = flow
	}
	if job.Email, job.Password, job.Secret, err = s.store.MailVisit(d.TenantID, d.ID, card, coveredFlow, site.NeedsPassword(), site.NeedsSecret()); err != nil {
		writeStoreErr(w, err)
		return
	}
	raw, err := json.Marshal(job)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, store.ExclusiveSecret{Value: string(raw)})
}

// ---------- administration ----------

// handleMailWaits answers at once if the page does not know yet who waits, and
// otherwise when that changes. Browsers slow down the timers of a page in the
// background, but not an answer.
func (s *Server) handleMailWaits(w http.ResponseWriter, r *http.Request, a authCtx) {
	known, limit, waited := r.URL.Query().Get("known"), time.After(mailHold), false
	for {
		list, news := s.signins.waits(s.store.Now())
		var key strings.Builder
		for _, m := range list {
			fmt.Fprintf(&key, "%s.%d.%t.%t.%t.%t,", m.Flow, m.Until, m.Wrong, m.Resent, m.PasswordRefused, m.Auto)
		}
		is := "none"
		if key.Len() > 0 {
			is = store.HashSHA256(key.String())[:16]
		}
		answer := func() {
			if waited { // the session may have ended meanwhile
				if role, _, _, err := s.store.LookupSession(a.session); err != nil || role != "platform" {
					writeErr(w, http.StatusUnauthorized, "登录会话无效或已过期，请重新登录")
					return
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"known": is, "waiting": list})
		}
		if is != known || news == nil {
			answer()
			return
		}
		waited = true
		select {
		case <-news:
		case <-time.After(time.Second): // a computer that stopped asking is no news
		case <-limit:
			answer()
			return
		case <-r.Context().Done():
			return
		}
	}
}

// handleMailCheck asks the website whether it has the mailbox of an account. The
// account is saved already, so without an answer there is nothing to undo.
func (s *Server) handleMailCheck(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.admit(w, "查看过于频繁，请稍后再试", usageQuota{"mail-check:" + a.session, 30, time.Minute}) {
		return
	}
	box, err := s.store.ExclusiveMailbox(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if box.Kind != inbox.Proof {
		writeCodedErr(w, http.StatusConflict, "no_mail_check", "这个账号的取码渠道不能查取件记录", nil)
		return
	}
	var out struct {
		Matched *bool `json:"matched"` // null if the website did not say
	}
	ctx, cancel := s.untilGone(r.Context(), 20*time.Second)
	defer cancel()
	if ok, err := inbox.Registered(ctx, s.inbox, box.Box()); err == nil {
		out.Matched = &ok
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMailEnter(w http.ResponseWriter, r *http.Request, a authCtx) {
	if !s.secureExclusiveIntake(r) {
		writeErr(w, http.StatusForbidden, "请通过 HTTPS 填写验证码")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if !decodeStrictJSON(w, r, &body, "请输入 6 位数字的验证码") {
		return
	}
	code := strings.Join(strings.FieldsFunc(body.Code, func(c rune) bool { return c == ' ' || c == '-' || c == ' ' }), "")
	if len(code) != 6 || strings.Trim(code, "0123456789") != "" {
		writeErr(w, http.StatusBadRequest, "请输入 6 位数字的验证码")
		return
	}
	flow, now := r.PathValue("flow"), s.store.Now()
	f, problem := s.signins.enter(flow, "", now)
	if problem == "" {
		if err := s.store.RecordAudit(f.owner.Tenant, a.actor(), "exclusive.mail_enter", "exclusive", f.card, "为电脑「"+f.device+"」的登录填写了邮箱验证码"); err != nil {
			writeStoreErr(w, err)
			return
		}
		_, problem = s.signins.enter(flow, code, now)
	}
	if problem != "" {
		writeCodedErr(w, http.StatusConflict, "mail_over", problem, nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
