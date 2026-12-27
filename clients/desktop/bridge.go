package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/appinstall"
	"github.com/ninjaz0/oliver-helper-accts/internal/report"
)

// coreCaller is the part of *agent.Core the bridge needs; tests substitute a fake.
type coreCaller interface {
	Call(ctx context.Context, method string, params json.RawMessage) (any, error)
}

// shellHost is implemented by the Wails shell (app.go) and by fakes in tests. Every
// method may be called from any goroutine.
type shellHost interface {
	desktopState() desktopState
	uiReady(window string, width, height int)
	resizePopover(height int)
	openWindow(window, tab, section string) error
	closeWindow(window string) error
	openURL(rawURL string) error
	// pickDirectory returns "" when the user cancels.
	pickDirectory() (string, error)
	// saveFile asks for a destination and writes data; "" means cancelled.
	saveFile(defaultName string, data []byte) (string, error)
	revealPath(path string) error
	launchAtLogin() (enabled, supported bool, err error)
	setLaunchAtLogin(enabled bool) error
	applyTheme(theme string)
	setBackground(context.Context, bool) (backgroundState, error)
	openLoginItems() error
	trustedWindow(context.Context) bool
	quit()
	quitSession(name string, at json.RawMessage) error
	keepSession(name string)
}

// desktopState is returned by get_desktop_state.
type desktopState struct {
	TrayMood trayView `json:"trayMood"`
	serverTarget
	LaunchAtLoginStatus    string            `json:"launchAtLoginStatus"`
	NotificationStatus     string            `json:"notificationStatus"`
	NotificationScope      []string          `json:"notificationScope"`
	ThemeSessionOnly       bool              `json:"themeSessionOnly"`
	PreferencesWritable    bool              `json:"preferencesWritable"`
	PreferencesReason      string            `json:"preferencesReason,omitempty"`
	Background             backgroundState   `json:"background"`
	Runtime                runtimeInfo       `json:"runtime"`
	LaunchAtLogin          bool              `json:"launchAtLogin"`
	LaunchAtLoginSupported bool              `json:"launchAtLoginSupported"`
	Theme                  string            `json:"theme"`
	Backdrop               string            `json:"backdrop"`
	Backdrops              map[string]string `json:"backdrops"`
	Platform               string            `json:"platform"`
	Update                 updateState       `json:"update"`
	CoreError              string            `json:"coreError,omitempty"`
	// Signin is the sign-in to an exclusive card that is under way, or how the
	// last one ended.
	Signin signinState `json:"signin"`
	// Install is how installing ChatGPT is getting on, see install.go.
	Install appinstall.State `json:"install"`
	Codex   appinstall.State `json:"codex"`
}

// Window names shared with the frontend's data-window attribute.
const (
	windowPopover  = "popover"
	windowSettings = "settings"
	windowLogin    = "login"
)

// Popover height bounds (docs §6.1: content-driven). The main button
// comes last and must not be cut off, so there is room for all notices at once. A
// lower screen makes the panel scroll..
const (
	minPopoverHeight = 220
	maxPopoverHeight = 820
)

const diagnosticsFileName = "oliver-accts-diagnostics.json"

// shellMethods are the desktop-shell operations the WebView may invoke in addition
// to agent.CoreMethods. Anything not listed here or in agent.CoreMethods is rejected
// before it reaches any code path.
var shellMethods = map[string]bool{
	"checkup":                   true,
	"cancel_checkup":            true,
	"record_ui_error":           true,
	"get_background_state":      true,
	"set_background_hosting":    true,
	"open_login_items_settings": true,
	"get_quit_options":          true,
	"probe_components":          true,
	"get_desktop_state":         true,
	"ui_ready":                  true,
	"resize_popover":            true,
	"open_window":               true,
	"close_window":              true,
	"open_external":             true,
	"copy_secret":               true,
	"start_card_signin":         true,
	"show_card_signin":          true,
	"stop_card_signin":          true,
	"cancel_card_signin":        true,
	"install_chatgpt":           true,
	"install_codex":             true,
	"pick_codex_home":           true,
	"export_diagnostics_file":   true,
	"reveal_export":             true,
	"shop_pay_in_browser":       true,
	"get_launch_at_login":       true,
	"set_tray_mood":             true,
	"set_launch_at_login":       true,
	"set_appearance":            true,
	"check_update_now":          true,
	"apply_update_now":          true,
	"quit_app":                  true,
	"stay":                      true,
}

// isBridgeMethod reports whether the WebView may call method.
func isBridgeMethod(method string) bool {
	switch method {
	case "hello", "prepare_shutdown", "checkup_state",
		// The shell updates by itself, see updates.go.
		"prepare_update", "set_update_lock",
		// Only this shell drives a sign-in, see signin.go.
		// Goes from the core to the browser, see shop_pay_in_browser.
		"shop_payment_link",
		"exclusive_login_start", "exclusive_login_status", "exclusive_login_secret", "exclusive_login_fail", "exclusive_login_cancel":
		return false
	}
	return shellMethods[method] || agent.IsAllowedCoreMethod(method)
}

// Bridge is the single Wails-bound service ("main.Bridge.Call"). It is the only
// entry point from JavaScript into Go: a strict method whitelist in front of the
// platform host plus a handful of desktop-shell operations. Core results are the
// sanitized snapshot/view and Core errors are already passed through
// oauth.SanitizeError. The one exception is exclusive_secret, which returns a
// password or a current code of the user's own card to a trusted app window.
type Bridge struct {
	jobs    checkupJobs
	core    coreCaller
	host    shellHost
	updates *updateController
	runtime runtimeInfo
	clip    *secretClipboard
	signin  *signinController
	install installJob // ChatGPT, nil on Linux
	codex   installJob // the Codex command line

	trayPref *trayPreference
	trayRead func(trayReading)

	revision     atomic.Uint64
	sessionTheme string
	mu           sync.Mutex
	lastExport   string
	fallback     agent.Reporter
	uiErrors     []report.UIError
	prefill      *feedbackPrefill
}

func newBridge(core coreCaller, host shellHost, updates *updateController, rt runtimeInfo) *Bridge {
	b := &Bridge{core: core, host: host, updates: updates, runtime: rt, clip: newSecretClipboard()}
	b.signin = &signinController{core: settledCore{core, b}, open: openSigninWindow, browse: host.openURL,
		copy: func(text string, ttl time.Duration) error { return b.clip.copy(text, ttl) }}
	return b
}

// Typed Wails entry points share the same authorization and validation as Call.
func (b *Bridge) LoginAtServer(ctx context.Context, serverURL, username, password string) (any, error) {
	raw, _ := json.Marshal(map[string]string{"serverUrl": serverURL, "username": username, "password": password})
	return b.Call(ctx, "login_at_server", raw)
}
func (b *Bridge) GetReportOutbox(ctx context.Context) (any, error) {
	return b.Call(ctx, "get_report_outbox", nil)
}
func (b *Bridge) DeleteQueuedReport(ctx context.Context, clientReportID string) (any, error) {
	raw, _ := json.Marshal(map[string]string{"id": clientReportID})
	return b.Call(ctx, "delete_queued_report", raw)
}

// Call is invoked from JavaScript as Call.ByName("main.Bridge.Call", method, params).
func (b *Bridge) Call(ctx context.Context, method string, params json.RawMessage) (result any, err error) {
	defer b.recoverCall(&result, &err)
	ctx = clicked(ctx)
	if !isBridgeMethod(method) {
		return nil, fmt.Errorf("未知操作: %q", truncateForError(method))
	}
	params = normalizeParams(params)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Never send a new parameter to an old method that might ignore it.
	if method == "login" && hasKey(params, "serverUrl") {
		method = "login_at_server"
	}
	if required := requiredMethod(method); required != "" && required != method && (hasKey(params, "expectedVersion") || hasKey(params, "expectedHomes")) {
		method = required
	}
	switch method {
	case "announcements", "announcement_read", "register", "register_at_server", "shop_buy", "shop_pay_in_browser",
		"login", "switch_account", "voluntary_return", "update_codex_homes", "login_at_server",
		"stop_hosting_if_match", "retry_pending_return_if_match", "update_preferences_if_match",
		"logout_if_match", "return_if_match", "switch_account_if_match", "set_codex_homes_if_match",
		"retry_crash_report", "delete_queued_report", "get_report_outbox", "preview_report", "submit_report", "dismiss_crash",
		"set_exclusive_current", "set_exclusive_auto_switch", "exclusive_secret", "copy_secret", "refresh_exclusive", "ip_continue",
		"start_card_signin", "show_card_signin", "stop_card_signin", "cancel_card_signin", "install_chatgpt", "install_codex",
		"update_preferences", "set_background_hosting", "set_hosting_intent", "stop_hosting", "retry_pending_return",
		"checkup", "retry_desktop", "quit_app", "apply_update_now", "logout", "reset_identity":
		if !b.host.trustedWindow(ctx) {
			return nil, errors.New("请从应用窗口确认操作")
		}
	}
	switch method {
	case "set_tray_mood", "retry_crash_report", "get_report_outbox", "delete_queued_report", "record_ui_error", "get_pending_crashes",
		"preview_report", "submit_report", "dismiss_crash", "set_appearance", "set_launch_at_login",
		"get_snapshot", "export_diagnostics", "export_diagnostics_file", "reveal_export",
		"checkup", "cancel_checkup", "probe_components", "get_desktop_state", "get_background_state", "get_quit_options", "get_launch_at_login",
		"install_chatgpt", "install_codex", "ui_ready", "resize_popover", "open_window", "close_window", "open_external", "quit_app", "stay":
	// open_external only hands a validated https URL to the browser; read-only users
	// need it to reach the portal and the installer the read-only text points them to.
	default:
		if l := b.snapshot().View.Lifecycle; l.ReadOnly {
			return nil, errors.New(l.ReadOnlyText)
		}
	}
	if agent.IsReportMethod(method) {
		res, err := b.feedback(ctx, method, params)
		if err != nil {
			return nil, errors.New(agent.UserErrorText(err.Error()))
		}
		return res, nil
	}
	if endsHosting(method, params) {
		endedNow(ctx)
		var p struct{ Cancel string }
		if json.Unmarshal(params, &p) == nil && p.Cancel != "" {
			// The installation of this card is given up. It stays away also when they go
			// on with another one, and the core hears of that before it can stop.
			if err := b.signin.cancelCard(ctx, "", p.Cancel); err != nil && err.Error() == agent.CancelNotSaved {
				return nil, err // Anything else goes for stopping as well, which says so.
			}
			params = nil
		}
	}
	seq := b.revision.Add(1)
	if shellMethods[method] {
		result, err = b.callShell(ctx, method, params)
	} else {
		result, err = b.callCore(ctx, method, params)
	}
	if err != nil {
		if method == "get_snapshot" && b.trayRead != nil {
			b.trayRead(trayReading{revision: seq, unavailable: true})
		}
		return nil, err
	}
	switch method {
	case "request_swap", "restore_personal":
		return b.presentEnvelope(result, seq)
	case "export_diagnostics":
		return projectDiagnostic(result)
	}
	result = b.presentResult(result, seq)
	if snap, ok := result.(desktopSnapshot); ok && b.trayRead != nil && method == "get_snapshot" {
		b.trayRead(readTray(snap, time.Now()))
	}
	return result, nil
}

func (b *Bridge) callCore(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if method == "ip_continue" || startsHosting(method, params) {
		if err := b.updates.allowHosting(); err != nil {
			return nil, err
		}
	}
	if err := b.settle(ctx, method, params); err != nil {
		return nil, err
	}
	// A sign-in to a card, and how the last one ended, belongs to one user. It
	// names an account, so the next one must not see it.
	switch method {
	case "login", "login_at_server", "register", "register_at_server":
		b.signin.stop()
	}
	if err := stillWanted(ctx, method, params); err != nil {
		return nil, err
	}
	if startsHosting(method, params) || endsHosting(method, params) {
		params = numbered(ctx, params)
	}
	res, err := b.core.Call(ctx, method, params)
	if err == nil && (method == "logout" || method == "logout_if_match" || method == "reset_identity") {
		b.signin.stop()
	}
	if err != nil {
		switch method {
		case "login", "login_at_server", "register", "register_at_server":
			return nil, errors.New(agent.LoginErrorText(err.Error()))
		}
		// Never show raw transport errors or URLs; Chinese copy passes through.
		if text := agent.UserErrorText(err.Error()); text != err.Error() {
			return nil, errors.New(text)
		}
		return nil, err
	}
	if method == "update_preferences" {
		if snap, ok := res.(agent.LocalSnapshot); ok && hasKey(params, "theme") {
			b.setTheme(normalizeTheme(snap.Config.Theme), false)
		}
	}
	return res, nil
}

func (b *Bridge) callShell(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case "record_ui_error":
		return b.recordUI(params)
	case "get_background_state":
		return b.host.desktopState().Background, nil
	case "get_quit_options":
		return quitChoices(b.host.desktopState().Background, b.snapshot()), nil
	case "set_background_hosting":
		var p struct{ Enabled *bool }
		if decodeParams(params, &p) != nil || p.Enabled == nil {
			return nil, errors.New("参数格式无效")
		}
		if b.updates.busyUpdating() {
			return nil, errors.New("更新正在进行中")
		}
		if err := b.updates.allowHosting(); err != nil && *p.Enabled {
			return nil, err
		}
		if !*p.Enabled {
			endedNow(ctx)
		}
		return b.host.setBackground(ctx, *p.Enabled)
	case "open_login_items_settings":
		if err := b.host.openLoginItems(); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	case "copy_secret":
		var p struct {
			Text  string `json:"text"`
			TTLMs int64  `json:"ttlMs"`
		}
		if decodeParams(params, &p) != nil {
			return nil, errCopy
		}
		ttl := time.Duration(min(p.TTLMs, secretClipMax.Milliseconds())) * time.Millisecond
		if err := b.clip.copy(p.Text, ttl); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	case "start_card_signin":
		var p struct {
			ID string `json:"id"`
		}
		if decodeParams(params, &p) != nil {
			return nil, errors.New("请选择独享账号")
		}
		if err := b.updates.allowHosting(); err != nil {
			return nil, err
		}
		if err := b.signin.startAt(ctx, p.ID); err != nil {
			return nil, err
		}
		return b.signin.current(), nil
	case "show_card_signin":
		b.signin.show()
		return b.signin.current(), nil
	case "stop_card_signin":
		b.signin.stop()
		return b.signin.current(), nil
	case "cancel_card_signin":
		if err := b.signin.cancelled(ctx); err != nil {
			return nil, errors.New(agent.UserErrorText(err.Error()))
		}
		return b.signin.current(), nil
	case "install_chatgpt":
		return b.installCall(b.install, params)
	case "install_codex":
		return b.installCall(b.codex, params)
	case "checkup", "cancel_checkup":
		return b.checkup(ctx, method, params)
	case "probe_components":
		rows, at := agent.ProbeDesktopComponents()
		return map[string]any{"components": rows, "inventoryAt": at}, nil
	case "get_desktop_state":
		return b.desktopState(), nil

	case "ui_ready":
		var p struct {
			Window string `json:"window"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
		}
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if !validWindow(p.Window) {
			return nil, errors.New("未知窗口")
		}
		b.host.uiReady(p.Window, max(0, p.Width), max(0, p.Height))
		return map[string]bool{"ok": true}, nil

	case "resize_popover":
		var p struct {
			Height int `json:"height"`
		}
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		h := clampPopoverHeight(p.Height)
		b.host.resizePopover(h)
		return map[string]int{"height": h}, nil

	case "open_window":
		var p struct {
			Window  string           `json:"window"`
			Tab     string           `json:"tab"`
			Section string           `json:"section"`
			Prefill *feedbackPrefill `json:"prefill"`
		}
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if !validWindow(p.Window) {
			return nil, errors.New("未知窗口")
		}
		switch p.Tab {
		case "", "accounts", "shop", "env", "general":
		default:
			return nil, errors.New("未知页面")
		}
		switch p.Section {
		case "checkup-error":
			if p.Window != windowSettings || p.Tab != "env" {
				return nil, errors.New("请在环境页开始体检")
			}
		case "feedback":
			if p.Window != windowSettings {
				return nil, errors.New("请在设置中反馈问题")
			}
			p.Tab = "general"
			b.mu.Lock()
			b.prefill = p.Prefill
			b.mu.Unlock()
		case "", "update", "maintenance":
		default:
			if p.Window == windowSettings && p.Tab == "accounts" && announcementSection.MatchString(p.Section) {
				break
			}
			// The order that the shop shall offer to renew.
			if p.Tab != "shop" || !renewSection.MatchString(p.Section) {
				return nil, errors.New("未知分区")
			}
		}
		return map[string]bool{"ok": true}, b.host.openWindow(p.Window, p.Tab, p.Section)

	case "close_window":
		var p struct {
			Window string `json:"window"`
		}
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if !validWindow(p.Window) {
			return nil, errors.New("未知窗口")
		}
		return map[string]bool{"ok": true}, b.host.closeWindow(p.Window)

	case "open_external":
		var p struct {
			Target string `json:"target"`
			URL    string `json:"url"`
		}
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		switch p.Target {
		case "openai_status":
			p.URL = "https://status.openai.com/"
		case "announcement":
			if !strings.HasPrefix(p.URL, "https://") {
				return nil, errors.New("链接地址无效")
			}
		case "":
		default:
			return nil, errors.New("链接地址无效")
		}
		u, err := validateExternalURL(p.URL)
		if err != nil {
			return nil, err
		}
		if err := b.host.openURL(u); err != nil {
			return nil, errors.New("无法打开浏览器")
		}
		return map[string]bool{"ok": true}, nil

	case "shop_pay_in_browser":
		var p struct {
			No string `json:"no"`
		}
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(p)
		res, err := b.core.Call(ctx, "shop_payment_link", raw)
		if err != nil {
			return nil, errors.New(agent.UserErrorText(err.Error()))
		}
		var link struct {
			URL string `json:"url"`
		}
		raw, _ = json.Marshal(res)
		_ = json.Unmarshal(raw, &link)
		u, err := validateExternalURL(link.URL)
		if err != nil {
			return nil, errors.New("付款链接无效，请重新发起")
		}
		if err := b.host.openURL(u); err != nil {
			return nil, errors.New("无法打开浏览器")
		}
		return map[string]bool{"ok": true}, nil

	case "pick_codex_home":
		path, err := b.host.pickDirectory()
		if err != nil {
			return nil, err
		}
		return map[string]any{"path": path, "cancelled": path == ""}, nil

	case "export_diagnostics_file":
		res, err := b.core.Call(ctx, "export_diagnostics", json.RawMessage(`{}`))
		if err != nil {
			return nil, err
		}
		safe, err := projectDiagnostic(res)
		if err != nil {
			return nil, err
		}
		data, err := json.MarshalIndent(safe, "", "  ")
		if err != nil {
			return nil, errors.New("生成诊断信息失败")
		}
		data = append(data, '\n')
		path, err := b.host.saveFile(diagnosticsFileName, data)
		if err != nil {
			return nil, err
		}
		if path == "" {
			return map[string]any{"saved": false, "cancelled": true, "path": ""}, nil
		}
		b.mu.Lock()
		b.lastExport = path
		b.mu.Unlock()
		return map[string]any{"saved": true, "cancelled": false, "path": path}, nil

	case "reveal_export":
		b.mu.Lock()
		path := b.lastExport
		b.mu.Unlock()
		if path == "" {
			return nil, errors.New("还没有导出过诊断文件")
		}
		return map[string]bool{"ok": true}, b.host.revealPath(path)

	case "get_launch_at_login":
		enabled, supported, err := b.host.launchAtLogin()
		if err != nil {
			return nil, err
		}
		return map[string]any{"enabled": enabled, "supported": supported, "status": loginItemStatus(enabled, supported, err)}, nil

	case "set_tray_mood":
		if b.trayPref == nil || !b.host.trustedWindow(ctx) {
			return nil, errors.New("请从应用窗口确认操作")
		}
		var p struct {
			Enabled *bool `json:"enabled"`
		}
		if decodeParams(params, &p) != nil || p.Enabled == nil {
			return nil, errors.New("参数格式无效")
		}
		if err := b.trayPref.set(*p.Enabled); err != nil {
			return nil, errors.New("无法保存图标设置，请重试")
		}
		return map[string]bool{"enabled": *p.Enabled}, nil
	case "set_launch_at_login":
		var p struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if p.Enabled == nil {
			return nil, errors.New("参数格式无效")
		}
		if err := b.host.setLaunchAtLogin(*p.Enabled); err != nil {
			return nil, err
		}
		enabled, supported, err := b.host.launchAtLogin()
		if err != nil {
			return nil, err
		}
		return map[string]any{"enabled": enabled, "supported": supported, "status": loginItemStatus(enabled, supported, err)}, nil

	case "set_appearance":
		var p struct {
			Mode string `json:"mode"`
		}
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		mode := strings.ToLower(strings.TrimSpace(p.Mode))
		switch mode {
		case "system", "light", "dark":
		default:
			return nil, errors.New("不支持的外观主题")
		}
		if snap := b.snapshot(); snap.View.Lifecycle.ReadOnly {
			// A local appearance change cannot write through an incompatible peer.
			b.setTheme(mode, true)
			snap.Config.Theme = mode
			return snap, nil
		}
		raw, _ := json.Marshal(map[string]string{"theme": mode})
		res, err := b.core.Call(ctx, "update_preferences", raw)
		if err != nil {
			return nil, err
		}
		b.setTheme(mode, false)
		return res, nil

	case "check_update_now":
		st, err := b.updates.check(ctx)
		if err != nil {
			return nil, err
		}
		return st, nil

	case "apply_update_now":
		// It goes on by itself. This only spares the wait after a failure.
		b.updates.hurry()
		return b.updates.state(), nil

	case "quit_app":
		return b.quitApp(ctx, params)

	case "stay":
		var p struct{ Prompt string }
		if decodeParams(params, &p) != nil {
			return nil, errors.New("参数格式无效")
		}
		b.host.keepSession(quitName(p.Prompt))
		return map[string]bool{"ok": true}, nil
	}
	return nil, fmt.Errorf("未知操作: %q", truncateForError(method))
}

var announcementSection = regexp.MustCompile("^(announcements|announcement:ann_[a-f0-9]{24})$")
var renewSection = regexp.MustCompile(`^renew:ord_[A-Za-z0-9]{1,64}$`)

func validWindow(name string) bool {
	return name == windowPopover || name == windowSettings || name == windowLogin
}

func clampPopoverHeight(h int) int {
	return min(maxPopoverHeight, max(minPopoverHeight, h))
}

// normalizeTheme maps the persisted preference to system | light | dark.
func normalizeTheme(t string) string {
	switch t = strings.ToLower(strings.TrimSpace(t)); t {
	case "light", "dark":
		return t
	default:
		return "system"
	}
}

// normalizeParams turns a missing or null payload into an empty object so every
// Core method sees well-formed JSON.
func normalizeParams(p json.RawMessage) json.RawMessage {
	t := bytes.TrimSpace(p)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return json.RawMessage(`{}`)
	}
	return p
}

func decodeParams(p json.RawMessage, v any) error {
	if err := json.Unmarshal(p, v); err != nil {
		return errors.New("参数格式无效")
	}
	return nil
}

func hasKey(p json.RawMessage, key string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(p, &m) != nil {
		return false
	}
	for k := range m {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// withRuntimeParams fills appPath, currentVersion, currentBuild and hostPid for
// check_update / apply_update unless the caller provided them.
func withRuntimeParams(p json.RawMessage, rt runtimeInfo) (json.RawMessage, error) {
	m := map[string]any{}
	if t := bytes.TrimSpace(p); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		if err := json.Unmarshal(t, &m); err != nil {
			return nil, errors.New("参数格式无效")
		}
	}
	setDefault := func(k string, v any) {
		if cur, ok := m[k]; !ok || cur == nil || cur == "" {
			m[k] = v
		}
	}
	setDefault("appPath", rt.AppPath)
	setDefault("currentVersion", rt.Version)
	setDefault("currentBuild", rt.Build)
	setDefault("hostPid", rt.PID)
	return json.Marshal(m)
}

// validateExternalURL only lets https:// links (or http:// on loopback, for local
// development servers) reach the system browser. file:, javascript:, data:, custom
// schemes, credentials in the URL and control characters are rejected.
func validateExternalURL(raw string) (string, error) {
	invalid := errors.New("链接地址无效")
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return "", invalid
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", invalid
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return "", invalid
	}
	host := u.Hostname()
	if host == "" {
		return "", invalid
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !isLoopbackHost(host) {
			return "", invalid
		}
	default:
		return "", invalid
	}
	u.Scheme = strings.ToLower(u.Scheme)
	return u.String(), nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func truncateForError(s string) string {
	r := []rune(s)
	if len(r) > 40 {
		r = append(r[:40], '…')
	}
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return -1
		}
		return c
	}, string(r))
}

func (b *Bridge) setTheme(mode string, sessionOnly bool) {
	b.mu.Lock()
	b.sessionTheme = ""
	if sessionOnly {
		b.sessionTheme = mode
	}
	b.mu.Unlock()
	b.host.applyTheme(mode)
}
