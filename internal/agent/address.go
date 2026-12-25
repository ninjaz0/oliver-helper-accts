package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"
)

// AddressQuality is what the server knows about the address that this computer
// reaches it from. It never says the address itself.
type AddressQuality struct {
	Place string `json:"place,omitempty"`
	Score *int   `json:"score,omitempty"`
	Grade string `json:"grade,omitempty"`
	Type  string `json:"type,omitempty"`
	Low   bool   `json:"low,omitempty"` // below what is accepted
	// Asking: there is no score yet, but one will come. Soon: within seconds.
	Asking bool `json:"asking,omitempty"`
	Soon   bool `json:"soon,omitempty"`
}

// addressSoon is when to ask again for a score that comes within seconds.
const addressSoon = 3 * time.Second

// addressAge is how long that may be shown without hearing from the server. By
// then the computer may well be in another network.
const addressAge = 2 * time.Minute

// AddressPause is why this computer may not use an account now. The texts come
// from the server and are ready to show.
type AddressPause struct {
	Rule string `json:"rule"`
	Text string `json:"text"`
	// The rest is for going on in spite of a low score, where that is allowed.
	CanContinue bool   `json:"canContinue,omitempty"`
	Title       string `json:"title,omitempty"`
	Notice      string `json:"notice,omitempty"`
	CardID      string `json:"cardId,omitempty"`
	HeldAt      int64  `json:"heldAt,omitempty"`
	Line        int    `json:"line,omitempty"` // the lowest accepted score that Notice names
}

// A monotonic clock can stop in sleep and the wall clock can be set back.
func (c *Core) addressFreshLocked() bool {
	at, now := c.addressRead, c.clock()
	return !at.mono.IsZero() && max(now.mono.Sub(at.mono), now.wall.Sub(at.wall)) < addressAge
}

// pauseLocked is like addressLocked. Called with mu held.
func (c *Core) pauseLocked() *AddressPause {
	if c.pause == nil || !c.addressFreshLocked() {
		return nil
	}
	return c.pause
}

// hearAddressLocked takes over what the server said, and reports whether that
// shows. Called with mu held.
func (c *Core) hearAddressLocked(q *AddressQuality, p *AddressPause, at sentAt) bool {
	wasQ, wasP := c.addressLocked(), c.pauseLocked()
	wasOver := c.pauseOver && c.addressFreshLocked()
	if p != nil {
		c.secretEpoch++
	}
	// The server may have nothing to say about an address that it has just
	// accepted, and the computer may have slept through the end of the pause.
	c.pauseOver = p == nil && (c.pause != nil || c.pauseOver)
	c.address, c.pause, c.addressRead = q, p, at
	c.addressEnds = c.Now().Round(0).Add(addressAge - c.clock().wall.Sub(at.wall))
	return wasOver != c.pauseOver || !reflect.DeepEqual(wasQ, q) || !reflect.DeepEqual(wasP, p)
}

// signinPauseLocked is why the server refuses a sign-in here, though nothing is
// paused. Called with mu held.
func (c *Core) signinPauseLocked() *AddressPause {
	if at, now := c.signinHeard, c.clock(); c.signinPause == nil || now.since(at) >= addressAge {
		return nil
	}
	return c.signinPause
}

// hearSigninLocked takes over what the server said about that. It says nothing
// if it is an older one, and an empty text if nothing is wrong. An answer to a
// question from before the latest refusal does not count. Called with mu held.
func (c *Core) hearSigninLocked(p *AddressPause, at sentAt) (changed bool) {
	if at.mono.Before(c.signinHeard.mono) {
		return false
	}
	was := c.signinPauseLocked()
	c.signinTold = p != nil
	if p != nil && p.Text == "" {
		p = nil
	}
	c.signinPause, c.signinHeard = p, at
	return !reflect.DeepEqual(was, p)
}

// signinClearSince reports that the server has nothing against a sign-in any
// more, as it said after that moment.
func (c *Core) signinClearSince(at sentAt) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.signinTold && c.signinPause == nil && c.signinHeard.mono.After(at.mono)
}

type addressConsent struct {
	CardID string `json:"cardId"`
	HeldAt int64  `json:"heldAt"`
	Line   int    `json:"line,omitempty"`
	Signin bool   `json:"signin,omitempty"` // the answer to a refused sign-in
}

// askedLocked reports whether that is what the user is asked now. A window of
// 0.7.2, which may still run during an update, does not name the line. Called
// with mu held.
func (a addressConsent) askedLocked(c *Core) bool {
	p := c.pauseLocked()
	if a.Signin {
		p = c.signinPauseLocked()
	}
	return p != nil && p.Rule == "score" && p.CanContinue && p.CardID == a.CardID && p.HeldAt == a.HeldAt && (a.Line == 0 || a.Line == p.Line)
}

// continueAddress tells the server that the user goes on with an address of a
// low score, after reading what that means. It names what was on the screen.
func (c *Core) continueAddress(ctx context.Context, raw json.RawMessage) (any, error) {
	var p addressConsent
	if json.Unmarshal(raw, &p) != nil || strings.TrimSpace(p.CardID) == "" || p.HeldAt <= 0 {
		return nil, errors.New("状态已变化，请刷新后重试")
	}
	rctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err := c.deviceRequest(rctx, http.MethodPost, "ip/continue", p, nil); err != nil {
		return nil, err
	}
	if _, err := c.refreshCloudGrants(ctx); err != nil {
		c.triggerGrantsRefresh()
	}
	return c.publishSnapshot(), nil
}

// addressLocked returns what is still worth showing. Called with mu held.
func (c *Core) addressLocked() *AddressQuality {
	if c.address == nil || !c.addressFreshLocked() {
		return nil
	}
	return c.address
}

// shownPause leaves out a pause that changes nothing: this computer would not
// use an account anyway. Starting to do so says why it is refused.
func (s LocalSnapshot) shownPause() *AddressPause {
	idle := s.ConnectionState == "disconnected" && !strings.HasPrefix(s.Lifecycle.DesktopPhase, "waiting_")
	if !s.Enrolled || idle || s.PersonalSwitch || s.refused() {
		return nil
	}
	return s.Pause
}

func (s LocalSnapshot) returnsAfterPause() bool {
	return s.PauseOver && s.Lifecycle.DesktopPhase == "waiting_install"
}

func pauseNotice(p *AddressPause) DesktopNotice {
	return DesktopNotice{ID: "ip_pause", Priority: NoticePriorityPaused, Tone: "warn", Icon: "alert-triangle", Text: pauseText(p.Text)}
}

func pauseText(s string) string { return strings.TrimSuffix(s, "。") + "。" }
