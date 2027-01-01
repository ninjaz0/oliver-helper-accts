package main

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const (
	quotaLowPercent = 20
	fiveHours       = 18000
	oneWeek         = 604800
)

type quotaReminders struct {
	dir      string
	last     quotaReading  // only accessed by next, in snapshot order
	prepared chan struct{} // only accessed by the shell event queue
	revision atomic.Uint64
	ledger   sync.Mutex // serialize short file operations, never held while asking for permission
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
			if found != nil || !(w.Remaining >= 0 && w.Remaining <= 100) || !reset.After(q.now) && (w.ResetAt != "" || w.Remaining <= quotaLowPercent) {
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
	send       bool
	reading    quotaReading
	low, empty []quotaWindow
	recover    []quotaWindow
}

func (r *quotaReminders) observe(s desktopSnapshot, out notifier) {
	// Keep disk access off the shell event queue. Prepare snapshots in order,
	// but let the next one invalidate a delivery while the OS asks for consent.
	prev, done := r.prepared, make(chan struct{})
	r.prepared = done
	go func() {
		if prev != nil {
			<-prev
		}
		send := r.next(s, out)
		close(done)
		if send != nil {
			send()
		}
	}()
}

func (r *quotaReminders) next(s desktopSnapshot, out notifier) func() {
	q, prev := currentQuota(s), r.last
	first := q.account == "" || prev.account != q.account || q.session != prev.session || !prev.complete
	if !q.complete {
		r.revision.Add(1)
		if first && prev.complete {
			r.prepare(quotaChange{}) // stopped, disabled, disconnected or switched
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
	change := quotaChange{reading: q}
	if first {
		// Keep a pending low from a restart only if the first reading still
		// supports it. The first sync never sends a notification.
		if prev.complete {
			r.prepare(quotaChange{}) // connection or identity changed
		} else {
			r.prepare(change)
		}
		return nil
	}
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
			case w.left > 0 && w.left <= quotaLowPercent && old.left > quotaLowPercent:
				change.low = append(change.low, w)
			}
		}
	}
	// A pending warning must previously have been low. Ordinary readings
	// above the threshold need no file or permission checks.
	if len(change.low)+len(change.empty)+len(change.recover) == 0 &&
		!slices.ContainsFunc(prev.windows, func(w quotaWindow) bool { return w.left > 0 && w.left <= quotaLowPercent }) {
		return nil
	}
	n, ok := out.(*backendNotifier)
	if !ok || n.b.Send == nil {
		return nil
	}
	change.send = true
	started := time.Now()
	plan := r.prepare(change)
	if plan.msg.ID == "" {
		return nil
	}
	valid := func() bool {
		elapsed := time.Now().Round(0).Sub(started.Round(0))
		return r.revision.Load() == rev && elapsed >= 0 && elapsed < time.Minute && q.now.Add(elapsed).Before(q.until)
	}
	return func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		allowed := valid() && n.quotaAllowed()
		r.ledger.Lock()
		defer r.ledger.Unlock()
		// A newer reading owns the queue now. It can still deliver a low
		// that remains true, or discard it after a reset or a change of user.
		if r.revision.Load() != rev {
			return
		}
		if !allowed || !valid() {
			if plan.lowIndex >= 0 {
				plan.before[plan.lowIndex].PendingLow = false
				_ = plan.before.Save(r.dir)
			}
			return
		}
		if plan.reserved.Save(r.dir) != nil {
			return
		}
		if !valid() || n.b.Send(plan.msg) != nil {
			// Restore pending lows. Failed empty alerts cannot earn a recovery.
			_ = plan.before.Save(r.dir)
			return
		}
		if len(plan.alerts) > 0 {
			for _, i := range plan.alerts {
				plan.reserved[i].AwaitingRecovery = true
			}
			_ = plan.reserved.Save(r.dir)
		}
	}
}

func (n *backendNotifier) quotaAllowed() bool {
	if n.needsConsent {
		return n.ready(true)
	}
	// Windows exposes the actual permission only via WinRT.
	return n.start() && n.channelStatus != nil && n.channelStatus() == "authorized"
}

type quotaPlan struct {
	msg              notification
	before, reserved agent.QuotaReminderLog
	alerts           []int
	lowIndex         int
}

func cycleIndex(log *agent.QuotaReminderLog, account string, w quotaWindow) int {
	for i, m := range *log {
		if m.Account == account && w.matches(m.Seconds, m.Reset) {
			return i
		}
	}
	*log = append(*log, agent.QuotaReminderCycle{Account: account, Seconds: w.seconds, Reset: w.reset.Unix()})
	return len(*log) - 1
}

// Update the queue in observation order, before waiting for the system dialog.
// Reserve only the chosen message, and only after permission is granted.
func (r *quotaReminders) prepare(c quotaChange) quotaPlan {
	r.ledger.Lock()
	defer r.ledger.Unlock()
	log, err := agent.LoadQuotaReminderLog(r.dir)
	if err != nil {
		return quotaPlan{}
	}
	q := c.reading
	log = slices.DeleteFunc(log, func(m agent.QuotaReminderCycle) bool { return m.Reset < q.now.Unix()-oneWeek })
	dirty := false
	for i, m := range log {
		if !m.PendingLow {
			continue
		}
		if m.Account != q.account || !slices.ContainsFunc(q.windows, func(w quotaWindow) bool {
			return w.matches(m.Seconds, m.Reset) && w.left > 0 && w.left <= quotaLowPercent
		}) {
			log[i].PendingLow = false
			dirty = true
		}
	}
	for _, w := range c.low {
		i := cycleIndex(&log, q.account, w)
		if !log[i].Low && !log[i].Empty {
			log[i].PendingLow = true
			dirty = true
		}
	}
	var plan quotaPlan
	if c.send {
		plan = c.choose(log)
		plan.before = log
	}
	if dirty && log.Save(r.dir) != nil {
		return quotaPlan{}
	}
	return plan
}

func (c quotaChange) choose(log agent.QuotaReminderLog) quotaPlan {
	q := c.reading
	plan := quotaPlan{reserved: slices.Clone(log), lowIndex: -1}
	if q.empty() {
		var selected quotaWindow
		for _, w := range c.empty {
			i := cycleIndex(&plan.reserved, q.account, w)
			m := &plan.reserved[i]
			if m.Empty {
				continue
			}
			m.Empty = true
			plan.alerts = append(plan.alerts, i)
			if plan.msg.ID == "" || w.reset.After(selected.reset) {
				selected = w
				plan.msg = q.message(*m, w)
			}
		}
		return plan
	}
	for i, m := range log {
		if m.Account == q.account && m.AwaitingRecovery && slices.ContainsFunc(c.recover, func(w quotaWindow) bool { return w.matches(m.Seconds, m.Reset) }) {
			plan.reserved[i].AwaitingRecovery = false
			plan.msg = notification{ID: quotaID(m, "back"), Title: "额度已恢复"}
		}
	}
	if plan.msg.ID != "" {
		return plan
	}
	best := -1
	var selected quotaWindow
	for i, m := range log {
		if m.Account != q.account || !m.PendingLow || m.Low || m.Empty {
			continue
		}
		for _, w := range q.windows {
			if w.matches(m.Seconds, m.Reset) && (best < 0 || w.left < selected.left) {
				best, selected = i, w
			}
		}
	}
	if best >= 0 {
		plan.lowIndex = best
		plan.reserved[best].PendingLow = false
		plan.reserved[best].Low = true
		plan.msg = q.message(log[best], selected)
	}
	return plan
}

func quotaID(m agent.QuotaReminderCycle, kind string) string {
	return fmt.Sprintf("quota-%s-%d-%d-%s", m.Account, m.Seconds, m.Reset, kind)
}
