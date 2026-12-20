package main

import (
	"fmt"
	"sync"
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
}

// notifyBackend adapts the Wails notifications service without importing it here, so
// the platform wrappers stay testable on every OS.
type notifyBackend struct {
	Start     func() error
	Authorize func() (bool, error)
	Send      func(n notification) error
}

type noopNotifier struct{}

func (noopNotifier) notify(notification) {}

// backendNotifier lazily starts the backend on first use and permanently disables
// itself if the platform refuses (no bundle identifier, authorization denied, …).
type backendNotifier struct {
	b            notifyBackend
	needsConsent bool

	once     sync.Once
	disabled bool
	mu       sync.Mutex
}

func (n *backendNotifier) notify(msg notification) {
	go func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.once.Do(func() {
			if n.b.Start != nil && n.b.Start() != nil {
				n.disabled = true
				return
			}
			if n.needsConsent && n.b.Authorize != nil {
				if ok, err := n.b.Authorize(); err != nil || !ok {
					n.disabled = true
				}
			}
		})
		if n.disabled || n.b.Send == nil {
			return
		}
		_ = n.b.Send(msg)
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
	lastDesktopFailedAt time.Time
}

func (r *notifyRules) snapshot(s agent.LocalSnapshot, now time.Time) []notification {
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
	if g := s.Grant; g.GrantID != "" && g.EndsAt != "" {
		if ends, ok := agent.ParseISO8601(g.EndsAt); ok {
			rem := ends.Sub(now)
			if rem > 0 && rem <= agent.GrantExpiryNotifyWindow && r.lastGrantExpiryID != g.GrantID {
				r.lastGrantExpiryID = g.GrantID
				out = append(out, notification{
					ID:    "grant-expiring-" + g.GrantID,
					Title: "当前授权即将到期",
					Body:  fmt.Sprintf("剩余约 %d 分钟。", max(1, int(rem/time.Minute))),
				})
			}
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
