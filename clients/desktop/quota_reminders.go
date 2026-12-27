package main

import (
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const (
	fiveHours = 18000
	oneWeek   = 604800
)

type quotaReminders struct {
	dir      string
	last     quotaReading // owned by the shell event queue
	revision atomic.Uint64
}

type quotaWindow struct {
	seconds int64
	reset   time.Time
	left    float64
}

type quotaReading struct {
	complete                 bool
	account                  string
	session                  int64
	now, sampled, until, end time.Time
	windows, blocked         []quotaWindow
	forecast                 *store.QuotaForecast
}

func (w quotaWindow) matches(seconds, reset int64) bool {
	delta := w.reset.Unix() - reset
	return w.seconds == seconds && delta >= -300 && delta <= 300
}

func (q quotaReading) empty() bool {
	return slices.ContainsFunc(q.windows, func(w quotaWindow) bool { return w.left == 0 })
}

// A selection already includes the server's automatic switch. Wait until that
// selection is installed here, or until the server has exhausted its alternatives.
func currentQuota(s desktopSnapshot) (q quotaReading) {
	g, l := s.Grant, s.Lifecycle
	if s.Stale || s.Cached || s.Busy || !s.Enrolled || !s.Config.NotifyExpiry || s.Config.QuotaRemindersOff ||
		s.Config.TenantID == "" || s.ConnectionState != "online" || s.QuotaSessionAt == 0 ||
		s.ExclusiveState == nil || s.UserKind != store.UserKindExclusive || s.ExclusiveCurrentID == "" ||
		s.ActiveAccount.Source != "cloud" || g.GrantID == "" || s.ActiveAccount.ID != g.GrantID || g.AccountID != s.ExclusiveCurrentID ||
		s.PersonalSwitch || s.OfflineWiped || g.OfflineWiped || g.Returning || g.ReturnWiped || g.PausedCloud ||
		l.Intent != "auto" && l.Intent != "session" || l.ExclusiveHold || l.PendingReturn != nil || l.StopProgress != "" ||
		s.UpdateLocked || s.Pause != nil || s.PauseOver || s.View.Pause != nil || s.View.PauseOver || s.View.ExclusivePaused || s.View.ExclusiveSwitching || s.View.SecretsPaused {
		return
	}
	i := slices.IndexFunc(s.ExclusiveAccounts, func(a store.ExclusiveCard) bool { return a.ID == g.AccountID })
	if i < 0 {
		return
	}
	a := s.ExclusiveAccounts[i]
	if a.Status != "assigned" || a.SigninLost || a.PlanType != "plus" && a.PlanType != "pro" {
		return
	}
	q.account = store.HashSHA256(s.Config.ServerURL + "\x00" + s.Config.TenantID + "\x00" + a.ID)
	q.session = s.QuotaSessionAt
	q.now, _ = agent.ParseISO8601(s.View.ServerTime)
	q.sampled, _ = agent.ParseISO8601(a.QuotaUpdatedAt)
	q.until, _ = agent.ParseISO8601(a.QuotaValidUntil)
	q.end, _ = agent.ParseISO8601(a.EndsAt)
	// A reset can temporarily remove a window. Keep the previous observation
	// until the next complete reading, never infer a recovery from the clock.
	if a.QuotaError != "" || a.QuotaFailed || q.now.IsZero() || q.sampled.After(q.now) || q.now.Sub(q.sampled) >= 45*time.Minute ||
		!q.until.After(q.now) || !q.end.After(q.now) {
		return
	}
	for _, seconds := range []int64{fiveHours, oneWeek} {
		if seconds == fiveHours && a.PlanType == "pro" {
			continue
		}
		var found *quotaWindow
		for _, w := range a.Quota {
			if w.Seconds != seconds {
				continue
			}
			reset, _ := agent.ParseISO8601(w.ResetAt)
			if found != nil || !(w.Remaining >= 0 && w.Remaining <= 100) || !reset.After(q.now) && (w.ResetAt != "" || w.Remaining <= 20) {
				return
			}
			found = &quotaWindow{seconds, reset, w.Remaining}
		}
		if found == nil {
			return
		}
		if !found.reset.IsZero() && found.reset.Before(q.until) {
			q.until = found.reset
		}
		q.windows = append(q.windows, *found)
	}
	if s.ExclusiveAutoSwitch && q.empty() && !s.ExclusiveAllExhausted {
		return
	}
	if a.AutoCandidate && q.now.Sub(q.sampled) < 15*time.Minute {
		q.forecast = a.QuotaForecast
	}
	if q.end.Before(q.until) {
		q.until = q.end
	}
	q.complete = true
	return
}

type quotaChange struct {
	reading    quotaReading
	low, empty []quotaWindow
	recover    []quotaWindow
}

func (r *quotaReminders) observe(s desktopSnapshot, out notifier) {
	if send := r.next(s, out); send != nil {
		go send()
	}
}

func (r *quotaReminders) next(s desktopSnapshot, out notifier) func() {
	q, prev := currentQuota(s), r.last
	first := q.account == "" || prev.account != q.account || q.session != prev.session || !prev.complete
	if !q.complete {
		r.revision.Add(1)
		if first {
			r.last = quotaReading{}
		}
		return nil
	}
	if !first && !q.sampled.After(prev.sampled) {
		return nil
	}
	// Track the entire period of unavailability: Plus may reset one window
	// while the other is still empty. A new session must not inherit an old
	// recovery if it first saw the account usable or blocked by a new cycle.
	if q.empty() {
		if !first {
			q.blocked = prev.blocked
		}
		for _, w := range q.windows {
			if w.left == 0 && !slices.ContainsFunc(q.blocked, func(b quotaWindow) bool { return b.matches(w.seconds, w.reset.Unix()) }) {
				q.blocked = append(q.blocked, w)
			}
		}
	}
	r.last = q
	rev := r.revision.Add(1)
	if first {
		return nil
	}
	change := quotaChange{reading: q}
	if !q.empty() {
		change.recover = prev.blocked
	}
	for _, w := range q.windows {
		for _, old := range prev.windows {
			if old.seconds != w.seconds {
				continue
			}
			switch {
			case w.left == 0 && old.left > 0:
				change.empty = append(change.empty, w)
			case !q.empty() && w.left <= 20 && old.left > 20:
				change.low = append(change.low, w)
			}
		}
	}
	n, ok := out.(*backendNotifier)
	if !ok || len(change.low)+len(change.empty) == 0 && len(change.recover) == 0 {
		return nil
	}
	// Native permission checks can block. Do not delay snapshots or wait behind
	// a prompt and then notify about an account that has already been replaced.
	started := time.Now()
	return func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if rev != r.revision.Load() || !n.quotaAllowed() || n.b.Send == nil {
			return
		}
		change.deliver(r.dir, func(msg notification) bool {
			elapsed := time.Now().Round(0).Sub(started.Round(0))
			return rev == r.revision.Load() && elapsed >= 0 && elapsed < time.Minute && q.now.Add(elapsed).Before(q.until) && n.b.Send(msg) == nil
		})
	}
}

// A quota reminder is optional. Neither ask for permission nor publish a
// settings warning. Windows exposes the actual permission only via WinRT.
func (n *backendNotifier) quotaAllowed() bool {
	if !n.start() {
		return false
	}
	if !n.needsConsent {
		return n.channelStatus != nil && n.channelStatus() == "authorized"
	}
	if n.b.Check == nil {
		return false
	}
	allowed, err := n.b.Check()
	return err == nil && allowed
}

// The log is serialized by the notification backend lock. Save the reservation
// before delivery. Only a successful empty notification can earn a recovery.
func (c quotaChange) deliver(dir string, send func(notification) bool) {
	log, err := agent.LoadQuotaReminderLog(dir)
	if err != nil {
		return
	}
	q := c.reading
	log = slices.DeleteFunc(log, func(m agent.QuotaReminderCycle) bool { return m.Reset < q.now.Unix()-oneWeek })
	var msg notification
	var alerts []int
	if len(c.recover) > 0 {
		for i, m := range log {
			if m.Account == q.account && m.AwaitingRecovery && slices.ContainsFunc(c.recover, func(w quotaWindow) bool { return w.matches(m.Seconds, m.Reset) }) {
				log[i].AwaitingRecovery = false
				msg = notification{ID: quotaID(m, "back"), Title: "额度已恢复"}
			}
		}
	}
	if msg.ID == "" {
		windows := c.low
		empty := len(c.empty) > 0
		if empty {
			windows = c.empty
		}
		var selected quotaWindow
		for _, w := range windows {
			i := slices.IndexFunc(log, func(m agent.QuotaReminderCycle) bool {
				return m.Account == q.account && w.matches(m.Seconds, m.Reset)
			})
			if i < 0 {
				i = len(log)
				log = append(log, agent.QuotaReminderCycle{Account: q.account, Seconds: w.seconds, Reset: w.reset.Unix()})
			}
			mark := &log[i]
			if mark.Empty || !empty && mark.Low {
				continue
			}
			if empty {
				mark.Empty = true
				alerts = append(alerts, i)
			} else {
				mark.Low = true
			}
			if msg.ID == "" || empty && w.reset.After(selected.reset) || !empty && w.left < selected.left {
				selected = w
				msg = q.message(*mark, w)
			}
		}
	}
	if msg.ID == "" || log.Save(dir) != nil || !send(msg) || len(alerts) == 0 {
		return
	}
	for _, i := range alerts {
		log[i].AwaitingRecovery = true
	}
	_ = log.Save(dir)
}

func quotaID(m agent.QuotaReminderCycle, kind string) string {
	return fmt.Sprintf("quota-%s-%d-%d-%s", m.Account, m.Seconds, m.Reset, kind)
}
