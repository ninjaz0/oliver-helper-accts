package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

type backgroundState struct {
	// Outdated: the background service is still the program of an earlier version.
	Outdated            bool              `json:"outdated,omitempty"`
	Exit                *agent.ExitStatus `json:"exit,omitempty"`
	RestoreFailed       bool              `json:"restoreFailed,omitempty"`
	Kind                string            `json:"kind"`
	Supported           bool              `json:"supported"`
	SystemStatus        string            `json:"systemStatus"`
	Enabled             bool              `json:"enabled"`
	Connected           bool              `json:"connected"`
	StatusText          string            `json:"statusText"`
	NeedsApprovalAction bool              `json:"needsApprovalAction"`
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
	// The next ones are the part of updateWorld that depends on where the Core
	// runs, see updates.go.
	handOver(ctx context.Context, r agent.UpdateRecord, force bool) error
	abandonHandOver()
	lockForUpdate(ctx context.Context, on bool) error
	// quitSession and keepSession tell a session that its user quits, and that they
	// have thought better of it. They never wait for another operation.
	quitSession(name string, at json.RawMessage) error
	keepSession(name string)
	// works says what is wrong with a Core that is ready: one that cannot read
	// the state on disk goes on without ever writing.
	works() error
}

// readable reports a Core that has understood the state on disk. That a server
// is too old is no fault of this program.
func readable(s agent.LocalSnapshot) error {
	if l := s.View.Lifecycle; l.State == "incompatible" {
		return errors.New(l.ReadOnlyText)
	}
	return nil
}

type quitOption struct {
	Choice  string `json:"choice"`
	Label   string `json:"label"`
	Variant string `json:"variant"`
	Default bool   `json:"default,omitempty"`
}
type quitOptions struct {
	ExpectedVersion string       `json:"expectedVersion,omitempty"`
	Confirm         bool         `json:"confirm"`
	Title           string       `json:"title"`
	Body            string       `json:"body"`
	Hint            string       `json:"hint"`
	Options         []quitOption `json:"options"`
}

func quitChoices(bg backgroundState, s agent.LocalSnapshot) quitOptions {
	l := s.View.Lifecycle
	q := quitOptions{ExpectedVersion: s.Version, Title: "退出 Oliver ACCTS？", Options: []quitOption{}, Hint: l.LongOfflineHint}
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
	var p struct {
		Choice, ExpectedVersion string
		Prompt                  string // the question that this answers
		AcceptPending           bool
	}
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
	// Leaving a failed cleanup behind is only a choice for the same session.
	confirm := p.Choice == "stop_and_quit" || p.Choice == "return_first" || p.Choice == "quit" && p.AcceptPending
	if confirm && (p.ExpectedVersion == "" || p.ExpectedVersion != s.Version) {
		return nil, errors.New("账号状态已变化，请刷新后重新确认退出方式")
	}
	if b.updates.busyUpdating() {
		return nil, errors.New("更新正在进行中")
	}
	exit := agent.ExitStatus{CloudStatus: "not_applicable", SystemStatus: "not_applicable"}
	if p.Choice == "ui_only" {
		exit.SystemStatus = "unchanged"
	}
	if s.Lifecycle.PendingReturn != nil || s.Grant.Mode == "lease" {
		exit.CloudStatus = "unconfirmed"
	}
	pending := func(text string) (any, error) {
		return map[string]any{"quitting": false, "pending": true, "text": text, "exit": exit}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second) // see desktopStart
	defer cancel()
	localCore := bg.Kind == "session" || bg.Kind == "embedded"
	if p.Choice != "ui_only" {
		endedNow(ctx)
	}
	if p.Choice == "quit" || p.Choice == "return_first" {
		// This comes first. However the program ends from here on, the next one
		// does not host by itself.
		if err := b.host.quitSession(quitName(p.Prompt), numbered(ctx, nil)); err != nil && !p.AcceptPending {
			return pending(quitNotSaved)
		}
	}
	switch p.Choice {
	case "quit":
		// After a cleanup that failed the person may leave all the same. The
		// end of the program tries once more, and so does the next start.
		if localCore && !p.AcceptPending && !s.View.Lifecycle.ReadOnly && (q.Confirm || s.Grant.GrantID != "" || s.Lifecycle.DesktopPhase != "") {
			if _, err := b.core.Call(ctx, "prepare_shutdown", nil); err != nil {
				return pending(agent.UserErrorText(err.Error()))
			}
		}
	case "stop_and_quit":
		exit.SystemStatus = "unconfirmed"
		params, _ := json.Marshal(map[string]string{"expectedVersion": p.ExpectedVersion})
		res, err := b.core.Call(ctx, "stop_hosting_if_match", numbered(ctx, params))
		if err != nil {
			return nil, errors.New(agent.UserErrorText(err.Error()))
		}
		r, ok := res.(agent.StopResult)
		if !ok {
			return pending("尚未确认停止")
		}
		exit = r.Exit
		if !r.LocalCleaned {
			return pending("本机清理尚未完成")
		}
		if exit.SystemStatus == "unconfirmed" {
			return pending("本机已停止，请检查系统后台是否已关闭")
		}
		if r.PendingReturn != nil && !p.AcceptPending {
			return pending("本机已停止，账号仍待归还。联网后请重新打开处理")
		}
	case "return_first":
		if s.View.Lifecycle.PendingReturn != nil {
			params, _ := json.Marshal(map[string]string{"expectedVersion": p.ExpectedVersion})
			res, err := b.core.Call(ctx, "retry_pending_return_if_match", params)
			if err != nil {
				return nil, errors.New(agent.UserErrorText(err.Error()))
			}
			r, ok := res.(agent.StopResult)
			if !ok {
				return pending("归还结果待核实")
			}
			exit = r.Exit
			if !r.LocalCleaned {
				return pending("本机文件尚未清理完成，请先处理本机冲突")
			}
			if !r.CloudReturned || r.PendingReturn != nil {
				return pending("归还结果待核实")
			}
		} else {
			params, _ := json.Marshal(map[string]string{"expectedVersion": p.ExpectedVersion})
			if _, err := b.core.Call(ctx, "return_if_match", numbered(ctx, params)); err != nil {
				return pending(agent.UserErrorText(err.Error()))
			}
		}
		exit.CloudStatus = "confirmed"
		if localCore {
			if _, err := b.core.Call(ctx, "prepare_shutdown", nil); err != nil {
				return pending(agent.UserErrorText(err.Error()))
			}
		}
	}
	if localCore && (p.Choice == "quit" && !p.AcceptPending || p.Choice == "return_first") && !s.View.Lifecycle.ReadOnly {
		exit.LocalCleaned = true
	}
	b.host.quit()
	return map[string]any{"quitting": true, "exit": exit}, nil
}

const quitNotSaved = "退出没有存上，再打开时可能会自己上号。请检查磁盘空间后重试"

// quitName is what a question about quitting is called in the session. Every
// window has its own, and keeps it however often that is tried again.
func quitName(prompt string) string { return "asked " + prompt }

// Everything that somebody clicks on gets its number right then. It goes along to
// the Core, however long that takes, and there the order of the clicks counts, not
// that in which they arrive. The numbers of each program begin anew.
var (
	clickRun = rand.Text()
	clicks   atomic.Uint64
)

// lastEnd is the last one that ends hosting. The Core compares as well, but on a
// Mac another one may have taken its place since, which has not heard of it.
var lastEnd atomic.Uint64

func endedNow(ctx context.Context) {
	n, _ := ctx.Value(clickKey{}).(uint64)
	for {
		if was := lastEnd.Load(); n <= was || lastEnd.CompareAndSwap(was, n) {
			return
		}
	}
}

// lastCancel is the same for each card, by its id: when somebody has cancelled it.
var lastCancel sync.Map

func cancelledNow(ctx context.Context, card string) {
	if n, ok := ctx.Value(clickKey{}).(uint64); ok {
		lastCancel.Store(card, n)
	}
}

var (
	errStoppedSince   = errors.New("已停止托管，请重新选择账号")
	errCancelledSince = errors.New("已取消上号")
)

// stillWanted is asked after each wait, before something begins to host, or to
// sign in.
func stillWanted(ctx context.Context, method string, raw json.RawMessage) error {
	n, ok := ctx.Value(clickKey{}).(uint64)
	if !ok || !startsHosting(method, raw) && method != "exclusive_login_start" {
		return nil
	}
	if startsHosting(method, raw) && n < lastEnd.Load() {
		return errStoppedSince
	}
	var p struct{ ID string }
	_ = json.Unmarshal(raw, &p)
	if at, ok := lastCancel.Load(p.ID); ok && n < at.(uint64) {
		return errCancelledSince
	}
	return nil
}

type clickKey struct{}

func clicked(ctx context.Context) context.Context {
	return context.WithValue(ctx, clickKey{}, clicks.Add(1))
}

// numbered adds the number to what the Core is asked for.
func numbered(ctx context.Context, raw json.RawMessage) json.RawMessage {
	n, ok := ctx.Value(clickKey{}).(uint64)
	params := map[string]any{}
	if !ok || len(raw) > 0 && json.Unmarshal(raw, &params) != nil {
		return raw
	}
	if params == nil {
		params = map[string]any{}
	}
	params["run"], params["n"] = clickRun, n
	out, _ := json.Marshal(params)
	return out
}

// endsHosting are the other clicks whose order counts.
func endsHosting(method string, raw json.RawMessage) bool {
	switch method {
	case "stop_hosting", "stop_hosting_if_match", "voluntary_return", "return_if_match", "logout", "logout_if_match", "reset_identity", "restore_personal":
		return true
	case "switch_account", "switch_account_if_match":
		var p struct{ Source string }
		return json.Unmarshal(raw, &p) == nil && p.Source == "personal"
	}
	return false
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
	return method == "set_exclusive_current" || (method == "switch_account" || method == "switch_account_if_match") && p.Source == "cloud"
}

// hostingFor asks for hosting ahead of a choice. Both belong to one click.
func hostingFor(ctx context.Context, intent string, choice json.RawMessage) json.RawMessage {
	var p struct{ ID string }
	_ = json.Unmarshal(choice, &p)
	params := map[string]string{"intent": intent}
	if p.ID != "" {
		params["id"] = p.ID
	}
	raw, _ := json.Marshal(params)
	return numbered(ctx, raw)
}

// startsHosting covers every way to begin hosting. A program that has to be
// updated first refuses them.
func startsHosting(method string, raw json.RawMessage) bool {
	if method == "set_hosting_intent" {
		var p struct{ Intent string }
		return json.Unmarshal(raw, &p) == nil && p.Intent != "stopped"
	}
	return cloudChoice(method, raw)
}

// withHostingIntent lets the Core check the confirmed version before it starts
// hosting. A separate call first would itself make that version stale.
func withHostingIntent(raw json.RawMessage, intent string) (json.RawMessage, error) {
	params := map[string]any{}
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	params["hostingIntent"] = intent
	return json.Marshal(params)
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

var errUpgradeHelper = errors.New("当前后台版本不支持此操作，请升级后台组件并重启后重试")

func requiresCapability(m string) bool {
	switch m {
	case "ip_continue", "stop_hosting_if_match", "retry_pending_return_if_match", "update_preferences_if_match", "login_at_server", "logout_if_match", "return_if_match", "switch_account_if_match", "set_codex_homes_if_match",
		"register", "register_at_server", "announcements", "announcement_read", "shop_get", "shop_buy", "shop_payment", "shop_seen", "shop_payment_link", "can_register":
		return true
	}
	return false
}

func withSystemExit(s agent.LocalSnapshot, system string) agent.LocalSnapshot {
	exit := agent.ExitStatus{LocalCleaned: true, CloudStatus: "unconfirmed"}
	if s.Exit != nil {
		exit = *s.Exit
	}
	exit.SystemStatus = system
	s.Exit = &exit
	return s
}

func withStopExit(r agent.StopResult, system string) agent.StopResult {
	r.Exit.LocalCleaned = r.LocalCleaned
	r.Exit.SystemStatus = system
	if r.PendingReturn != nil {
		r.Exit.CloudStatus = "unconfirmed"
	} else if r.CloudReturned {
		r.Exit.CloudStatus = "confirmed"
	} else if r.Exit.CloudStatus == "" {
		r.Exit.CloudStatus = "unconfirmed"
	}
	return r
}

func requiredMethod(m string) string {
	switch m {
	case "logout":
		return "logout_if_match"
	case "switch_account":
		return "switch_account_if_match"
	case "voluntary_return":
		return "return_if_match"
	case "update_codex_homes":
		return "set_codex_homes_if_match"
	}
	if requiresCapability(m) {
		return m
	}
	return ""
}

const (
	wmEndSession    = 0x16
	sessionCloseApp = 0x1 // An installer wants to replace files, and nobody leaves.
)

// systemEnds reads the message of Windows for that.
func systemEnds(msg uint32, wParam, lParam uintptr) bool {
	return msg == wmEndSession && wParam != 0 && lParam&sessionCloseApp == 0
}
