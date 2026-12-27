package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const (
	// Keep this boundary shared with the low-quota reminder when integrating 0.7.5.
	trayLowPercent    = 20
	trayHappyPercent  = 60
	trayBlinkDuration = 120 * time.Millisecond
)

func visualForTone(tone string) trayVisual {
	v := trayVisual{tone: normalizeTone(tone)}
	if v.tone == toneRed || v.tone == toneYellow {
		v.face = brand.Attention
	}
	return v
}

// Keep only the identity needed to suppress a blink on switches, never a card
// or a copy of the snapshot. Deadlines are local, derived from the server clock.
type trayReading struct {
	visual      trayVisual
	status      string
	grant       string
	until       time.Time
	revision    uint64
	unavailable bool
}

func readTray(s desktopSnapshot, now time.Time) trayReading {
	r := trayReading{visual: visualForTone(s.View.TrayTone), status: s.View.StatusText, revision: s.HostRevision}
	if r.visual.face == brand.Attention {
		return r
	}
	if s.Stale || s.Busy {
		r.unavailable = true
		return r
	}
	if s.Cached {
		// On Mac the local status remains valid without a connected helper.
		return r
	}
	if !s.Enrolled || s.ActiveAccount.Source != "cloud" {
		r.visual.tone = toneGray
		return r
	}
	g, l := s.Grant, s.Lifecycle
	if s.ConnectionState != "online" || r.visual.tone == toneGray ||
		s.ExclusiveState == nil || s.UserKind != store.UserKindExclusive || g.GrantID == "" || s.ActiveAccount.ID != g.GrantID ||
		g.AccountID == "" || g.AccountID != s.ExclusiveCurrentID || s.PersonalSwitch || s.OfflineWiped || g.OfflineWiped || g.ReturnWiped || g.Returning || g.PausedCloud ||
		l.Intent != "session" && l.Intent != "auto" || l.ExclusiveHold || l.PendingReturn != nil || l.StopProgress != "" || l.DesktopPhase != "" || len(l.Conflicts) > 0 ||
		s.Pause != nil || s.PauseOver || s.View.Pause != nil || s.View.PauseOver || s.View.ExclusivePaused || s.View.ExclusiveSwitching ||
		s.View.Lifecycle.ReadOnly || s.View.SecretsPaused || s.UpdateLocked {
		return r
	}
	var card *store.ExclusiveCard
	for i := range s.ExclusiveAccounts {
		a := &s.ExclusiveAccounts[i]
		if a.ID == g.AccountID {
			if card != nil {
				return r
			}
			card = a
		}
	}
	if card == nil || !card.IsCurrent || card.Status != "assigned" || card.SigninLost || card.QuotaFailed || card.QuotaError != "" {
		return r
	}
	server, ok := agent.ParseISO8601(s.View.ServerTime)
	if !ok || server.IsZero() {
		return r
	}
	face, left := cardFace(*card, server)
	if face == brand.Asleep && s.ExclusiveAutoSwitch && !s.ExclusiveAllExhausted {
		return r // wait for the replacement account to be installed
	}
	if face != brand.Plain {
		r.grant = g.GrantID
		r.visual.face = face
		r.until = now.Add(left)
	}
	return r
}

func cardFace(a store.ExclusiveCard, server time.Time) (brand.Face, time.Duration) {
	sampled, ok := agent.ParseISO8601(a.QuotaUpdatedAt)
	if !ok || sampled.After(server) || a.PlanType != "plus" && a.PlanType != "pro" {
		return brand.Plain, 0
	}
	until := sampled.Add(45 * time.Minute)
	for _, t := range []string{a.QuotaValidUntil, a.EndsAt} {
		deadline, ok := agent.ParseISO8601(t)
		if !ok || !deadline.After(server) {
			return brand.Plain, 0
		}
		if deadline.Before(until) {
			until = deadline
		}
	}
	left := 100.0
	for _, seconds := range []int64{18000, 604800} {
		if a.PlanType == "pro" && seconds == 18000 {
			continue
		}
		found := false
		for _, w := range a.Quota {
			if w.Seconds != seconds {
				continue
			}
			if found || !(w.Remaining >= 0 && w.Remaining <= 100) {
				return brand.Plain, 0
			}
			found = true
			left = min(left, w.Remaining)
			if w.ResetAt != "" || w.Remaining <= trayLowPercent {
				reset, ok := agent.ParseISO8601(w.ResetAt)
				if !ok {
					return brand.Plain, 0
				}
				if reset.Before(until) {
					until = reset
				}
			}
		}
		if !found {
			return brand.Plain, 0
		}
	}
	ttl := until.Sub(server)
	switch {
	case ttl <= 0:
		return brand.Plain, 0
	case left == 0:
		return brand.Asleep, ttl
	case left <= trayLowPercent:
		return brand.Sleepy, ttl
	case left >= trayHappyPercent:
		return brand.Happy, ttl
	default:
		return brand.Awake, ttl
	}
}

// Only this small view crosses into the webview. Its serial also orders
// preference changes and expiry events that have no new core revision.
type trayView struct {
	Serial  uint64 `json:"serial"`
	Enabled bool   `json:"enabled"`
	Image   string `json:"image,omitempty"`
}

func (v trayVisual) panelImage() string {
	if v.face == brand.Plain {
		return ""
	}
	dot := brand.DotCobalt
	if v.face == brand.Attention {
		dot = toneBadge(v.tone)
	}
	img := brand.FaceIcon(66, 0, v.face, inkWhite, dot)
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(brand.PNG(img))
}

// Owned by the shell event queue. Timer callbacks only enqueue a recheck,
// never a frame, so they cannot bring back a replaced account or hide an alert.
type trayMoods struct {
	reading    trayReading
	blinkUntil time.Time
	timer      *time.Timer
	deadline   time.Time
}

func (m *trayMoods) observe(r trayReading, now time.Time, enabled bool, reduce func() bool) {
	prev := m.reading
	if r.revision <= prev.revision {
		return
	}
	if r.unavailable {
		// A failed local read is not evidence that a warning has been resolved.
		r = trayReading{revision: r.revision, visual: visualForTone(prev.visual.tone), status: prev.status}
	}
	m.reading = r
	if r.visual == prev.visual && r.grant == prev.grant {
		return
	}
	m.blinkUntil = time.Time{}
	if enabled && r.grant != "" && r.grant == prev.grant && trayRemaining(prev.until, now) > 0 && trayRemaining(r.until, now) > 0 && !reduce() {
		m.blinkUntil = now.Add(trayBlinkDuration)
	}
}

// The monotonic clock can pause during sleep. The shorter of both clocks
// prevents sleep or a backwards wall clock adjustment from extending a face.
func trayRemaining(until, now time.Time) time.Duration {
	return min(until.Sub(now), until.Round(0).Sub(now.Round(0)))
}

func (m *trayMoods) frame(now time.Time, enabled bool) (trayVisual, time.Time) {
	r := &m.reading
	v := r.visual
	if r.grant == "" {
		return v, time.Time{}
	}
	if trayRemaining(r.until, now) <= 0 {
		r.visual.face = brand.Plain
		r.grant = ""
		m.blinkUntil = time.Time{}
		return r.visual, time.Time{}
	}
	if !enabled {
		m.blinkUntil = time.Time{}
		v.face = brand.Plain
		return v, time.Time{}
	}
	if trayRemaining(m.blinkUntil, now) > 0 {
		v.face = brand.Blink
		if m.blinkUntil.Before(r.until) {
			return v, m.blinkUntil
		}
	}
	return v, r.until
}

func (m *trayMoods) schedule(deadline time.Time, refresh func()) {
	if m.deadline.Equal(deadline) {
		return
	}
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.deadline = deadline
	if !deadline.IsZero() {
		m.timer = time.AfterFunc(trayRemaining(deadline, time.Now()), refresh)
	}
}

// An empty opt-out marker keeps this machine's preference independent of the
// background agent, the signed-in account and the notification switches.
type trayPreference struct {
	mu      sync.Mutex
	path    string
	enabled bool
	changed func()
}

func newTrayPreference(dir string, changed func()) *trayPreference {
	path := filepath.Join(dir, "tray-mood.off")
	_, err := os.Lstat(path)
	return &trayPreference{path: path, enabled: os.IsNotExist(err), changed: changed}
}

func (p *trayPreference) get() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.enabled
}

func (p *trayPreference) set(enabled bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.enabled == enabled {
		return nil
	}
	if enabled {
		if err := os.Remove(p.path); err != nil && !os.IsNotExist(err) {
			return err
		}
	} else {
		f, err := os.OpenFile(p.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil && !os.IsExist(err) {
			return err
		}
		if f != nil {
			f.Close()
		}
	}
	p.enabled = enabled
	if p.changed != nil {
		p.changed()
	}
	return nil
}
