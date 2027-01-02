package main

import (
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Deadlines are local, derived from the server clock. A zero deadline
// means no current reading, distinct from a valid empty gauge.
type trayReading struct {
	tone        string
	status      string
	percent     int
	until       time.Time
	revision    uint64
	unavailable bool
}

func readTray(s desktopSnapshot, now time.Time) trayReading {
	r := trayReading{tone: normalizeTone(s.View.TrayTone), status: s.View.StatusText, revision: s.HostRevision}
	if r.tone == toneRed || r.tone == toneYellow {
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
		r.tone = toneGray
		return r
	}
	g, l := s.Grant, s.Lifecycle
	if s.ConnectionState != "online" || r.tone == toneGray ||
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
	left, ttl := cardQuota(*card, server)
	if ttl <= 0 || left == 0 && s.ExclusiveAutoSwitch && !s.ExclusiveAllExhausted {
		return r
	}
	r.until = now.Add(ttl)
	if left > 0 {
		// A positive fraction must never be drawn as exhausted.
		r.percent = max(1, int(math.Round(left)))
	}
	return r
}

func cardQuota(a store.ExclusiveCard, server time.Time) (float64, time.Duration) {
	sampled, ok := agent.ParseISO8601(a.QuotaUpdatedAt)
	if !ok || sampled.After(server) || a.PlanType != "plus" && a.PlanType != "pro" {
		return 0, 0
	}
	until := sampled.Add(45 * time.Minute)
	for _, t := range []string{a.QuotaValidUntil, a.EndsAt} {
		deadline, ok := agent.ParseISO8601(t)
		if !ok || !deadline.After(server) {
			return 0, 0
		}
		if deadline.Before(until) {
			until = deadline
		}
	}
	left := 100.0
	for _, seconds := range []int64{fiveHours, oneWeek} {
		if a.PlanType == "pro" && seconds == fiveHours {
			continue
		}
		found := false
		for _, w := range a.Quota {
			if w.Seconds != seconds {
				continue
			}
			if found || !(w.Remaining >= 0 && w.Remaining <= 100) {
				return 0, 0
			}
			found = true
			left = min(left, w.Remaining)
			if w.ResetAt != "" || w.Remaining <= quotaLowPercent {
				reset, ok := agent.ParseISO8601(w.ResetAt)
				if !ok {
					return 0, 0
				}
				if reset.Before(until) {
					until = reset
				}
			}
		}
		if !found {
			return 0, 0
		}
	}
	return left, until.Sub(server)
}

// Only this small view crosses into the webview. Its serial also orders
// preference changes and expiry events that have no new core revision.
type trayView struct {
	Serial  uint64 `json:"serial"`
	Enabled bool   `json:"enabled"`
	Image   string `json:"image,omitempty"`
}

// Owned by the shell event queue. Timer callbacks only enqueue a recheck,
// never a frame, so they cannot bring back a replaced account or hide an alert.
type trayGauge struct {
	reading  trayReading
	timer    *time.Timer
	deadline time.Time
}

func (m *trayGauge) observe(r trayReading) {
	prev := m.reading
	if r.revision <= prev.revision {
		return
	}
	if r.unavailable {
		// A failed local read is not evidence that a warning has been resolved.
		r = trayReading{revision: r.revision, tone: prev.tone, status: prev.status}
	}
	m.reading = r
}

// The monotonic clock can pause during sleep. The shorter of both clocks
// prevents sleep or a backwards wall clock adjustment from extending a reading.
func trayRemaining(until, now time.Time) time.Duration {
	return min(until.Sub(now), until.Round(0).Sub(now.Round(0)))
}

func (m *trayGauge) frame(now time.Time, enabled bool) (trayVisual, time.Time) {
	r := &m.reading
	if !r.until.IsZero() && trayRemaining(r.until, now) <= 0 {
		r.until = time.Time{}
	}
	if enabled && !r.until.IsZero() {
		return trayVisual{tone: toneGauge, percent: r.percent}, r.until
	}
	return visualForTone(r.tone), time.Time{}
}

func (m *trayGauge) schedule(deadline time.Time, refresh func()) {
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
