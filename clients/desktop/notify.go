package main

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// notification is one system notification decided by notifyRules.
type notification struct {
	ID    string
	Title string
	Body  string
}

// notifier delivers notifications; platform constructors live in notify_*.go.
type notifier interface {
	notify(n notification)
	status() string
	refresh()
}

// notifyBackend adapts the Wails notifications service without importing it here, so
// the platform wrappers stay testable on every OS.
type notifyBackend struct {
	Start     func() error
	Check     func() (bool, error)
	Changed   func(string)
	Authorize func() (bool, error)
	Send      func(n notification) error
}

type noopNotifier struct{}

func (noopNotifier) notify(notification) {}

func (noopNotifier) status() string { return "unsupported" }
func (noopNotifier) refresh()       {}

// Authorization may change in System Settings. Only delivery may request
// consent, and the slow native prompt must never block a Settings read.
type backendNotifier struct {
	b              notifyBackend
	channelStatus  func() string
	needsConsent   bool
	mu             sync.Mutex
	started, asked bool
	state          atomic.Value
}

func (n *backendNotifier) status() string {
	if v, ok := n.state.Load().(string); ok {
		return v
	}
	return "unknown"
}
func (n *backendNotifier) setStatus(v string) {
	if n.status() == v {
		return
	}
	n.state.Store(v)
	if n.b.Changed != nil {
		n.b.Changed(v)
	}
}
func (n *backendNotifier) ready(prompt bool) bool {
	if !n.started {
		n.started = true
		if n.b.Start != nil && n.b.Start() != nil {
			n.setStatus("unavailable")
			return false
		}
	}
	if n.status() == "unavailable" {
		return false
	}
	if !n.needsConsent {
		if n.channelStatus != nil {
			status := n.channelStatus()
			if status == "disabled" || status == "unavailable" {
				n.setStatus(status)
				return false
			}
			if n.status() != "delivery_failed" {
				n.setStatus(status)
			}
			return true
		}
		if n.status() == "unknown" {
			n.setStatus("available")
		}
		return true
	}
	if n.b.Check != nil {
		ok, err := n.b.Check()
		if err != nil {
			n.setStatus("unknown")
			return false
		}
		if ok {
			n.setStatus("authorized")
			return true
		}
		if !n.asked {
			n.setStatus("not_authorized")
		} else {
			n.setStatus("denied")
		}
	}
	if !n.asked && prompt && n.b.Authorize != nil {
		n.asked = true
		ok, err := n.b.Authorize()
		switch {
		case err != nil:
			n.setStatus("unknown")
		case ok:
			n.setStatus("authorized")
		default:
			n.setStatus("denied")
		}
	}
	return n.status() == "authorized"
}
func (n *backendNotifier) refresh() {
	go func() {
		if !n.mu.TryLock() {
			return
		}
		defer n.mu.Unlock()
		n.ready(false)
	}()
}
func (n *backendNotifier) notify(msg notification) {
	go func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if !n.ready(true) {
			return
		}
		if n.b.Send == nil || n.b.Send(msg) != nil {
			n.setStatus("delivery_failed")
		} else if !n.needsConsent && (n.channelStatus == nil || n.status() == "delivery_failed") {
			n.setStatus("available")
		}
	}()
}

// notifyRules turns snapshots and Core events into notifications, matching the
// v0.1.1 AppStore.maybeNotify behaviour: cert expired / revoked transitions, device
// certificate expiring within 14 days (once per day value), current grant expiring
// within 30 minutes (once per grant).
type notifyRules struct {
	mu                  sync.Mutex
	lastConnection      string
	lastCertDays        int
	certDaysSet         bool
	lastGrantExpiryID   string
	budgetWarnings      map[string]budgetWarning
	lastDesktopFailedAt time.Time
}

type budgetWarning struct {
	resetAt       int64
	threshold     int
	exhaustionSeq int64
	rearmed       bool
	occurrences   int
}

func (r *notifyRules) snapshot(s agent.LocalSnapshot, now time.Time) []notification {
	return r.snapshotWithSequences(s, now, nil)
}
func (r *notifyRules) snapshotWithSequences(s agent.LocalSnapshot, now time.Time, seq map[string]int64) []notification {
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.lastConnection
	r.lastConnection = s.ConnectionState
	if !s.Enrolled || !s.Config.NotifyExpiry {
		return nil
	}
	if s.ConnectionState == "cert_expired" && prev != "cert_expired" {
		return []notification{{ID: "cert-expired", Title: "设备凭证已过期", Body: "本地登录未受影响，请打开 Oliver ACCTS 重新登录。"}}
	}
	if s.ConnectionState == "revoked" && prev != "revoked" {
		return []notification{{ID: "revoked", Title: "登录已失效", Body: "已清除托管登录并恢复原登录。"}}
	}
	var out []notification
	for _, b := range s.Budgets {
		if b.ID == "" || b.State != "enforce" || b.Status != "ok" && b.Status != "waiting" && b.Status != "exhausted" || b.ResetAt > 0 && b.ResetAt <= now.Unix() {
			continue
		}
		// Older agent modules omit the optional exhaustionSeq wire field.
		var wire struct {
			ExhaustionSeq int64 `json:"exhaustionSeq"`
		}
		wire.ExhaustionSeq = seq[b.ID]
		if b.Warning == 100 && wire.ExhaustionSeq == 0 {
			raw, _ := json.Marshal(b)
			_ = json.Unmarshal(raw, &wire)
		}
		seen, send := r.budgetWarning(b, wire.ExhaustionSeq)
		if !send {
			continue
		}
		// Keep account labels and exact usage out of lock-screen notifications.
		n := notification{ID: fmt.Sprintf("budget-%s-%d-%d", b.ID, b.ResetAt, b.Warning), Title: "个人额度提醒", Body: fmt.Sprintf("本期个人额度已使用至少 %d%%。", b.Warning)}
		if b.Warning == 100 {
			n.ID += fmt.Sprintf("-%d-%d", seen.exhaustionSeq, seen.occurrences)
			n.Body = "本期个人额度已用尽，请打开 Oliver ACCTS 查看详情。"
			if b.Limit == 0 {
				n.Body = "个人额度已暂停，请打开 Oliver ACCTS 查看详情。"
			}
		}
		out = append(out, n)
	}
	id := s.Identity
	if s.AuthMode == "mtls" && id.Exists && !id.Expired && id.NotAfter != "" &&
		id.DaysRemaining >= 0 && id.DaysRemaining <= 14 &&
		(!r.certDaysSet || r.lastCertDays != id.DaysRemaining) {
		r.certDaysSet = true
		r.lastCertDays = id.DaysRemaining
		out = append(out, notification{
			ID:    "cert-expiring",
			Title: "设备证书即将过期",
			Body:  fmt.Sprintf("剩余 %d 天，建议尽快续期。", id.DaysRemaining),
		})
	}
	if ends, ok := agent.ParseISO8601(s.CurrentGrantExpiry().EndsAt); ok {
		rem := ends.Sub(now)
		if rem > 0 && rem <= agent.GrantExpiryNotifyWindow && r.lastGrantExpiryID != s.Grant.GrantID {
			r.lastGrantExpiryID = s.Grant.GrantID
			out = append(out, notification{
				ID:    "grant-expiring-" + s.Grant.GrantID,
				Title: "当前授权即将到期",
				Body:  fmt.Sprintf("剩余约 %d 分钟。", max(1, int(rem/time.Minute))),
			})
		}
	}
	return out
}

// event handles non-snapshot Core events (desktop restart failures, P3 list).
func (r *notifyRules) event(name string, now time.Time) []notification {
	if name != "desktop_restart_failed" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if now.Sub(r.lastDesktopFailedAt) < 10*time.Minute {
		return nil
	}
	r.lastDesktopFailedAt = now
	return []notification{{ID: "desktop-restart", Title: "需要重启 ChatGPT", Body: "账号已切换，请手动重启 ChatGPT 桌面端使其生效。"}}
}

// Called with r.mu held. Legacy peers can only prove a top-up if a
// positive balance is observed between two exhausted snapshots.
func (r *notifyRules) budgetWarning(b agent.RemoteBudget, seq int64) (budgetWarning, bool) {
	if r.budgetWarnings == nil {
		r.budgetWarnings = make(map[string]budgetWarning)
	}
	v := r.budgetWarnings[b.ID]
	if v.resetAt > b.ResetAt {
		return v, false
	}
	if v.resetAt != b.ResetAt {
		v = budgetWarning{resetAt: b.ResetAt}
	}
	if v.threshold == 100 && b.Status == "ok" && b.Remaining > 0 && b.Warning < 100 {
		v.rearmed = true
	}
	send := false
	switch b.Warning {
	case 80, 95:
		send = v.threshold < b.Warning
	case 100:
		send = v.threshold < 100 || seq > v.exhaustionSeq || seq == 0 && v.exhaustionSeq == 0 && v.rearmed
		if send {
			v.exhaustionSeq = seq
			v.rearmed = false
			v.occurrences++
		}
	}
	if send {
		v.threshold = b.Warning
	}
	r.budgetWarnings[b.ID] = v
	return v, send
}
