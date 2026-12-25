package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/ipwatch"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// A client signs in to a card on the page of OpenAI itself. That is where a bad
// address does the most harm, so the rules are asked before it gets what it
// needs for that. Nothing is in use yet and there is no grant, so this is no
// pause: it only refuses, and remembers what the user of a card has to answer.

// ipSigninAsk is a sign-in that was refused for a low score. Its user may go on
// with that very card on that computer, on the portal.
type ipSigninAsk struct {
	tenant, card string
	addr         netip.Addr
	score, line  int   // as the user reads them
	at           int64 // what the answer names
	latest       int64 // the last time it was asked
}

// ipSigninAskLife is how long the portal offers that.
const ipSigninAskLife = 30 * time.Minute

// refuseSignin is refuseIP for the start of a sign-in. It waits a few seconds
// for what it has to know, and what it does not learn in time is no reason to
// refuse.
func (s *Server) refuseSignin(w http.ResponseWriter, r *http.Request, d store.Device, card string) (refused bool) {
	if s.refuseIP(w, r, d) {
		return true
	}
	i := s.ip
	ctx, cancel := context.WithTimeout(r.Context(), ipHoldBackWait)
	defer cancel()
	defer func() {
		i.mu.Lock()
		delete(i.signing, d.ID)
		if !refused && i.asked[d.ID].card == card {
			delete(i.asked, d.ID) // it goes on without an answer
		}
		i.mu.Unlock()
	}()
	for {
		hold, line, wait, err := s.judgeSignin(ctx, d, card)
		if r.Context().Err() != nil {
			return true // nobody is there any more
		}
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("登录前没能核对 IP，照常登录: %s", oauth.SanitizeError(err))
			}
			return false
		}
		if hold != nil {
			v := ipRefused(hold, line)
			text := v.Text
			if hold.Rule == store.IPScore {
				// Clients up to 0.7.2 only show this text.
				text = fmt.Sprintf("当前 IP 评分 %d，低于 %d。换 IP，或在网页首页点「继续使用」后再上号", hold.Score, line)
				v = signinQuestion(hold.Score, line, card, hold.HeldAt)
			}
			writeIPRefusal(w, text, v)
			return true
		}
		if !wait {
			return false
		}
		select {
		case <-ctx.Done():
			return r.Context().Err() != nil
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// judgeSignin says why a computer may not sign in to a card now, or that more
// has to be known. Neither means that it may.
func (s *Server) judgeSignin(ctx context.Context, d store.Device, card string) (hold *store.IPHold, line int, wait bool, err error) {
	if !s.egress.collecting() {
		return nil, 0, false, nil
	}
	now := s.store.Now()
	rules, err := s.store.IPRules()
	if err != nil {
		return nil, 0, false, err
	}
	blocked := s.ipBlocked(now)
	region := rules.Region == store.IPPause && blocked[store.IPRegion] == ""
	score := rules.Score == store.IPPause && blocked[store.IPScore] == ""
	if !region && !score {
		return nil, 0, false, nil
	}
	passes, err := s.store.IPPasses()
	if _, exempt := passes[d.TenantID]; err != nil || exempt {
		return nil, 0, false, err
	}
	info, err := s.store.IPDevice(ctx, d.ID)
	if err != nil {
		return nil, 0, false, err
	}
	c, err := s.lookAtIP(ctx, info, rules, now)
	if err != nil {
		return nil, 0, false, err
	}
	i := s.ip
	i.mu.Lock()
	i.doubt(c)
	i.mu.Unlock()
	if !c.Fresh {
		return nil, 0, true, nil
	}
	if region && c.Region.Now == ipwatch.Hit {
		return &store.IPHold{Rule: store.IPRegion, Country: c.ISO, Place: ipCustomerLabel(c.Place.Place.Country)}, rules.Line, false, nil
	}
	if !score || c.Lookup != nil && c.Score.Now != ipwatch.Hit {
		return nil, 0, false, nil
	}
	if waived, err := s.store.IPWaived(d.TenantID, d.ID, card); err != nil || waived {
		return nil, 0, false, err
	}
	charged, err := s.egress.store.Charged(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	switch {
	case !i.canScore(now, len(charged)):
		return nil, 0, false, nil
	case c.confirmedScore(now):
		ask := ipSigninAsk{tenant: d.TenantID, card: card, addr: c.Addr, score: *c.Lookup.Score, line: rules.Line, at: now.Unix(), latest: now.Unix()}
		if was, ok := i.asked[d.ID]; ok && was.card == ask.card && was.addr == ask.addr && was.score == ask.score && was.line == ask.line && now.Unix()-was.at < int64(ipSigninAskLife/time.Second)/2 {
			ask.at = was.at // the question may be on screen
		}
		i.asked[d.ID] = ask
		return &store.IPHold{Rule: store.IPScore, Score: ask.score, HeldAt: ask.at}, rules.Line, false, nil
	case !i.atOnce(c, charged):
		return nil, 0, false, nil
	}
	i.signing[d.ID] = true
	i.nudge()
	return nil, 0, true, nil
}

// signinAsk returns what the user of a computer may answer now. The question is
// about one address, and ends with it.
func (i *ipServer) signinAsk(device string, rules store.IPRules, now time.Time) (ipSigninAsk, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	a, ok := i.asked[device]
	if !ok {
		return a, false
	}
	c := i.now[device] // it may be from before the question
	age := now.Unix() - a.at
	if age < 0 || age > int64(ipSigninAskLife/time.Second) || rules.Score != store.IPPause || a.line != rules.Line || c != nil && c.Seen.Unix() >= a.latest && c.Addr != a.addr {
		delete(i.asked, device)
		return a, false
	}
	return a, true
}

// signinQuestion is what the user of a card has to answer.
func signinQuestion(score, line int, card string, at int64) ipPauseView {
	v := ipPauseOf([]store.IPHold{{Rule: store.IPScore, Score: score, HeldAt: at}}, line, card, "")
	v.Signin, v.Text = true, fmt.Sprintf("当前 IP 评分 %d，低于 %d。换 IP 后再上号", score, line)
	return v
}

// signinAsksOf adds these questions to the pauses that a user sees on the
// portal. Clients get them apart, see ipSigninOf: up to 0.7.2 they would take
// them for a pause and rest.
func (s *Server) signinAsksOf(tenant string, out map[string]ipPauseView) map[string]ipPauseView {
	i := s.ip
	i.mu.Lock()
	var ids []string
	for id, a := range i.asked {
		if a.tenant == tenant {
			ids = append(ids, id)
		}
	}
	i.mu.Unlock()
	if len(ids) == 0 {
		return out
	}
	rules, err := s.store.IPRules()
	if err != nil {
		return out
	}
	for _, id := range ids {
		if _, paused := out[id]; paused {
			continue
		}
		a, ok := i.signinAsk(id, rules, s.store.Now())
		if !ok {
			continue
		}
		if out == nil {
			out = map[string]ipPauseView{}
		}
		out[id] = signinQuestion(a.score, a.line, a.card, a.at)
	}
	return out
}

// continueSignin records that a user goes on with a sign-in, if that is what
// they were asked. The score and the address are those of the question.
func (s *Server) continueSignin(in ipContinueRequest, tenant, actor string) error {
	rules, err := s.store.IPRules()
	if err != nil {
		return err
	}
	a, ok := s.ip.signinAsk(in.DeviceID, rules, s.store.Now())
	if !ok || a.tenant != tenant || a.card != in.CardID || a.at != in.HeldAt || in.Line != 0 && in.Line != a.line {
		if waived, err := s.store.IPWaived(tenant, in.DeviceID, in.CardID); err != nil || waived {
			return err // the second click
		}
		return store.ErrIPChanged
	}
	err = s.store.ContinueIPSignin(store.IPContinue{DeviceID: in.DeviceID, TenantID: tenant, CardID: a.card, HeldAt: a.at, Addr: a.addr, Actor: actor}, a.score, a.line)
	if err != nil {
		return err
	}
	s.ip.mu.Lock()
	if s.ip.asked[in.DeviceID] == a {
		delete(s.ip.asked, in.DeviceID)
	}
	s.ip.mu.Unlock()
	return nil
}
