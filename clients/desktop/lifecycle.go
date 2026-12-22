package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type backgroundState struct {
	Kind                string `json:"kind"`
	Supported           bool   `json:"supported"`
	SystemStatus        string `json:"systemStatus"`
	Enabled             bool   `json:"enabled"`
	Connected           bool   `json:"connected"`
	StatusText          string `json:"statusText"`
	NeedsApprovalAction bool   `json:"needsApprovalAction"`
}

type desktopCore interface {
	coreCaller
	Snapshot() agent.LocalSnapshot
	Run(context.Context) error
	WaitReady(context.Context) error
	Subscribe(func(string, any)) func()
	background() backgroundState
	setBackground(context.Context, bool) (backgroundState, error)
	openLoginItems() error
}

type quitOption struct {
	Choice  string `json:"choice"`
	Label   string `json:"label"`
	Variant string `json:"variant"`
	Default bool   `json:"default,omitempty"`
}
type quitOptions struct {
	Confirm bool         `json:"confirm"`
	Title   string       `json:"title"`
	Body    string       `json:"body"`
	Hint    string       `json:"hint"`
	Options []quitOption `json:"options"`
}

func quitChoices(bg backgroundState, s agent.LocalSnapshot) quitOptions {
	l := s.View.Lifecycle
	q := quitOptions{Title: "退出 Oliver ACCTS？", Options: []quitOption{}, Hint: l.LongOfflineHint}
	if bg.Kind == "service" || bg.Enabled && bg.Kind != "session" {
		q.Confirm = true
		q.Body = "仅退出界面后，后台仍会保持托管。"
		if !bg.Connected {
			q.Body = "尚未连接后台，仅退出界面不会更改托管设置。"
		} else if s.Lifecycle.Intent == "stopped" {
			q.Body = "托管已停用，仅退出界面不会更改系统后台设置。"
		}
		if !l.ReadOnly {
			q.Options = append(q.Options, quitOption{"stop_and_quit", "停止托管并退出", "danger-ghost", false})
		}
		q.Options = append(q.Options, quitOption{"ui_only", "仅退出界面", "primary", true})
	} else if l.State == "hosting" || l.PendingReturn != nil || s.ActiveAccount.Source == "cloud" || l.State == "stopping" || l.State == "conflict" && s.Grant.GrantID != "" {
		q.Confirm = true
		q.Body = "退出将暂停托管。"
		if l.State == "conflict" {
			q.Body = "托管已暂停，本机冲突仍需处理。"
		} else if !l.ReadOnly && (l.PendingReturn != nil && l.PendingReturn.CanRetry || l.PendingReturn == nil && s.Grant.Mode == "lease") {
			q.Options = append(q.Options, quitOption{"return_first", "先归还再退出", "danger-ghost", false})
		}
		q.Options = append(q.Options, quitOption{"quit", "退出", "primary", true})
	}
	return q
}
func (b *Bridge) snapshot() agent.LocalSnapshot {
	if c, ok := b.core.(interface{ Snapshot() agent.LocalSnapshot }); ok {
		return c.Snapshot()
	}
	return agent.LocalSnapshot{}
}
func (b *Bridge) quitApp(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct{ Choice string }
	if err := decodeParams(raw, &p); err != nil {
		return nil, err
	}
	if p.Choice == "" {
		p.Choice = "quit"
	}
	s := b.snapshot()
	bg := b.host.desktopState().Background
	q := quitChoices(bg, s)
	valid := !q.Confirm && p.Choice == "quit"
	for _, option := range q.Options {
		if option.Choice == p.Choice {
			valid = true
		}
	}
	if !valid {
		return nil, errors.New("请重新确认退出方式")
	}
	if b.updates.busyUpdating() {
		return nil, errors.New("更新正在进行中")
	}
	pending := func(text string) (any, error) {
		return map[string]any{"quitting": false, "pending": true, "text": text}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	localCore := bg.Kind == "session" || bg.Kind == "embedded"
	switch p.Choice {
	case "quit":
		if localCore && !s.View.Lifecycle.ReadOnly && (q.Confirm || s.Grant.GrantID != "" || s.Lifecycle.DesktopPhase != "") {
			if _, err := b.core.Call(ctx, "prepare_shutdown", nil); err != nil {
				return pending(agent.UserErrorText(err.Error()))
			}
		}
	case "stop_and_quit":
		if _, err := b.host.setBackground(ctx, false); err != nil {
			return pending("尚未确认停止")
		}
	case "return_first":
		if s.View.Lifecycle.PendingReturn != nil {
			res, err := b.core.Call(ctx, "retry_pending_return", nil)
			r, ok := res.(agent.StopResult)
			if err != nil || !ok {
				return pending("归还结果待核实")
			}
			if !r.LocalCleaned {
				return pending("本机文件尚未清理完成，请先处理本机冲突")
			}
			if !r.CloudReturned || r.PendingReturn != nil {
				return pending("归还结果待核实")
			}
		} else if _, err := b.core.Call(ctx, "voluntary_return", nil); err != nil {
			return pending("归还结果待核实")
		}
		if localCore {
			if _, err := b.core.Call(ctx, "prepare_shutdown", nil); err != nil {
				return pending(agent.UserErrorText(err.Error()))
			}
		}
	}
	b.host.quit()
	return map[string]bool{"quitting": true}, nil
}

var errUnsupported = errors.New("当前系统不支持独立后台")

// Only these explicit account actions may start hosting. Login, launching
// the tray and refreshing a snapshot must never select a cloud account.
func cloudChoice(method string, raw json.RawMessage) bool {
	if method == "connect" {
		return true
	}
	var p struct{ Source, ID string }
	if json.Unmarshal(raw, &p) != nil || p.ID == "" {
		return false
	}
	return method == "set_exclusive_current" || method == "switch_account" && p.Source == "cloud"
}

// choiceIntent is the hosting intent the macOS shell records before an
// explicit cloud choice, or "" when none is needed. A session child needs
// the session intent; an enabled background service whose intent is stopped (for
// example after keeping the local login in a conflict) needs auto again, but
// only while hosting may be enabled (no conflict or pending return).
func choiceIntent(method string, raw json.RawMessage, hostMode, serviceStatus string, s agent.LocalSnapshot) string {
	if !cloudChoice(method, raw) {
		return ""
	}
	switch {
	case hostMode == "session" && s.Lifecycle.Intent != "session":
		return "session"
	case hostMode == "background" && serviceStatus == "enabled" && s.Lifecycle.Intent == "stopped" && s.View.Lifecycle.CanEnableHosting:
		return "auto"
	}
	return ""
}
