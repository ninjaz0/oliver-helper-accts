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
}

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
}

// pauseLocked is like addressLocked. Called with mu held.
func (c *Core) pauseLocked() *AddressPause {
	if c.pause == nil || c.addressRead.IsZero() || c.NowMono().Sub(c.addressRead) > addressAge {
		return nil
	}
	return c.pause
}

// hearAddressLocked takes over what the server said, and reports whether that
// shows. Called with mu held.
func (c *Core) hearAddressLocked(q *AddressQuality, p *AddressPause, at time.Time) bool {
	wasQ, wasP := c.addressLocked(), c.pauseLocked()
	if c.pause != nil && p == nil {
		c.pauseOver = true
	} else if p != nil {
		c.secretEpoch++
		c.pauseOver = false
	}
	c.address, c.pause, c.addressRead = q, p, at
	return !reflect.DeepEqual(wasQ, q) || !reflect.DeepEqual(wasP, p)
}

// continueAddress tells the server that the user goes on with an address of a
// low score, after reading what that means. It names what was on the screen.
func (c *Core) continueAddress(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		CardID string `json:"cardId"`
		HeldAt int64  `json:"heldAt"`
	}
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
	if c.address == nil || c.addressRead.IsZero() || c.NowMono().Sub(c.addressRead) > addressAge {
		return nil
	}
	return c.address
}

// shownPause leaves out a pause that changes nothing: this computer would not
// use an account anyway. Starting to do so says why it is refused.
func (s LocalSnapshot) shownPause() *AddressPause {
	idle := s.ConnectionState == "disconnected" && !strings.HasPrefix(s.Lifecycle.DesktopPhase, "waiting_")
	if !s.Enrolled || idle || s.PersonalSwitch || s.ConnectionState == "revoked" || s.ConnectionState == "login_required" || s.ConnectionState == "cert_expired" {
		return nil
	}
	return s.Pause
}

func (s LocalSnapshot) returnsAfterPause() bool {
	return s.PauseOver && s.Lifecycle.DesktopPhase == "waiting_install"
}

func pauseNotice(p *AddressPause) DesktopNotice {
	return DesktopNotice{ID: "ip_pause", Priority: NoticePriorityPaused, Tone: "warn", Icon: "alert-triangle", Text: strings.TrimSuffix(p.Text, "。") + "。"}
}
