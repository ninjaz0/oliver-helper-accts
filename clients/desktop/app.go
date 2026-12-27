//go:build darwin || windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/appinstall"
)

const (
	appName     = "Oliver ACCTS"
	appBundleID = agent.BundleID

	popoverWidth         = 336
	popoverInitialHeight = 380
	popoverCornerRadius  = 12 // --r-window (macOS)

	// firstFrameFallback shows a window even if the page never reports ui_ready (§7.2).
	firstFrameFallback = 500 * time.Millisecond
	// trayClickAfterBlur: a tray click that arrives right after the popover hid itself
	// on focus loss is the click that caused the blur; it must not reopen the popover.
	trayClickAfterBlur = 300 * time.Millisecond
	// blurGraceAfterShow ignores focus-loss noise while a window is being activated.
	blurGraceAfterShow = 150 * time.Millisecond
)

// shellWindow tracks one lazily created, never destroyed WebView window.
type shellWindow struct {
	name        string
	w           *application.WebviewWindow
	targetW     int // intended client size (DIP)
	targetH     int
	ready       bool // the page reported its first rendered frame
	pendingShow bool
	shownOnce   bool
	fallback    *time.Timer
}

// Shell is the Wails desktop shell: tray, windows, appearance, notifications and the
// connection to the platform host.
type Shell struct {
	app       *application.App
	core      desktopCore
	bridge    *Bridge
	updates   *updateController
	job       *appinstall.Job // ChatGPT
	codex     *appinstall.Job // its command line
	runtime   runtimeInfo
	autostart autostarter
	notifier  notifier
	rules     notifyRules
	quota     quotaReminders
	queue     *eventQueue

	coreCtx    context.Context
	coreCancel context.CancelFunc
	coreDone   chan struct{}
	coreReady  chan struct{}
	accepted   chan struct{} // closed once this is the program to stay

	feedbackPending bool
	winMu           sync.Mutex // serializes window creation
	mu              sync.Mutex
	windows         map[string]*shellWindow
	theme           string // applied preference: system | light | dark
	coreErr         string

	tray         *application.SystemTray
	trayTone     string
	trayTemplate bool
	trayMu       sync.Mutex

	popHeight    int
	popAnchor    *popoverAnchor
	popAtLaunch  bool // next reveal uses the launch spot, not the tray anchor
	lastBlurHide time.Time
	lastReveal   time.Time

	quitting     atomic.Bool
	pendingQuit  string // protected by mu
	shutdownOnce sync.Once
	start        updateStart   // what an update left for this program
	shown        chan struct{} // closed once a page works
	shownOnce    sync.Once
	stopWatch    chan struct{}
}

func run() int {
	rt := currentRuntimeInfo()
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法定位配置目录:", err)
		return 1
	}
	dir := filepath.Join(cfgDir, agent.DataFolder)
	in := newInstaller(dir)
	start, err := in.recoverUpdate(rt.AppPath, rt.Build)
	if errors.Is(err, errUpdateRuns) {
		return 0
	}
	if err != nil {
		in.log("recovery: %v", err)
	}
	core, err := newDesktopCore(dir, rt)
	if err != nil {
		fmt.Fprintln(os.Stderr, "初始化失败:", err)
		return 1
	}
	s := &Shell{
		core:      core,
		quota:     quotaReminders{dir: dir},
		runtime:   rt,
		queue:     newEventQueue(),
		windows:   map[string]*shellWindow{},
		coreDone:  make(chan struct{}),
		coreReady: make(chan struct{}),
		accepted:  make(chan struct{}),
		stopWatch: make(chan struct{}),
		popHeight: popoverInitialHeight,
		trayTone:  toneGray,
		shown:     make(chan struct{}),
		start:     start,
		theme:     normalizeTheme(core.Snapshot().Config.Theme),
	}
	s.coreCtx, s.coreCancel = context.WithCancel(context.Background())
	s.updates = newUpdateController(shellWorld{s, dir}, in, rt, func(st updateState) {
		s.queue.push(pushEvent{Event: "update_state", Data: st})
	})
	s.bridge = newBridge(core, s, s.updates, rt)
	s.bridge.clip.warn = func() { s.queue.push(pushEvent{"clipboard_warning", map[string]string{"message": clipboardWarning}}) }
	s.bridge.signin.changed = func(st signinState) { s.queue.push(pushEvent{"card_signin", st}) }
	s.bridge.signin.log = func(text string) {
		_ = agent.ProcessLog(s.bridge.fallback.Dir, "desktop").Line("INFO", "signin", text)
	}
	s.job, s.codex = newInstallJobs(s)
	s.bridge.install, s.bridge.codex = s.job, s.codex
	s.bridge.signin.ended = func() {
		// The window has covered or replaced the page that started it.
		if sw := s.window(windowSettings); !s.quitting.Load() && (sw == nil || !sw.w.IsVisible()) {
			s.openMainUI()
		}
	}
	s.queue.prepareSnapshot = func(data any) any {
		result := s.bridge.presentResult(data, s.bridge.revision.Add(1))
		if snap, ok := result.(desktopSnapshot); ok && rt.Platform == "mac" && !core.background().Connected {
			snap.Cached = true
			return snap
		}
		return result
	}
	s.bridge.fallback.Dir = filepath.Join(cfgDir, agent.DataFolder)

	bindings := map[string]func(application.Window){}
	if platformName == "mac" {
		bindings["Cmd+Q"] = func(application.Window) { go s.requestQuit() }
	}
	s.app = application.New(application.Options{
		KeyBindings: bindings,
		Name:        appName,
		Description: "Oliver ACCTS 桌面端",
		Icon:        brand.PNG(brand.TileIcon(256)),
		Services:    []application.Service{application.NewService(s.bridge)},
		Assets: application.AssetOptions{
			Handler:        newAssetHandler(),
			Middleware:     securityHeaders,
			DisableLogging: true,
		},
		Logger:   slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, agent.ProcessLog(s.bridge.fallback.Dir, "desktop")), &slog.HandlerOptions{Level: slog.LevelInfo})),
		LogLevel: slog.LevelInfo,
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: appBundleID,
			OnSecondInstanceLaunch: func(d application.SecondInstanceData) {
				if !hasSilentArg(d.Args) {
					go s.openMainUI()
				}
			},
		},
		Mac: application.MacOptions{
			ActivationPolicy: application.ActivationPolicyAccessory,
			ApplicationShouldTerminateAfterLastWindowClosed: false,
		},
		Windows: application.WindowsOptions{
			DisableQuitOnLastWindowClosed: true,
			WndProcInterceptor: func(_ uintptr, msg uint32, wParam, lParam uintptr) (uintptr, bool) {
				if systemEnds(msg, wParam, lParam) {
					s.userLeaves()
				}
				return 0, false
			},
		},

		ShouldQuit: func() bool {
			if !s.quitting.Load() && userQuitEvent() {
				go s.requestQuit()
				return false
			}
			if !s.quitting.Load() && systemEndEvent() {
				s.userLeaves()
			}
			s.shutdownCore()
			return true
		},
		OnShutdown: s.shutdownCore,
	})
	s.autostart = newAutostart(s.app.Autostart)
	s.notifier = newNotifier(wailsNotifyBackend(func(status string) {
		s.queue.push(pushEvent{"notification_status", map[string]string{"status": status}})
	}, func() {
		s.bridge.mu.Lock()
		s.bridge.prefill = &feedbackPrefill{Kind: "crash", Category: "crash"}
		s.bridge.mu.Unlock()
		_ = s.openWindow(windowSettings, "general", "feedback")
	}))

	s.core.Subscribe(func(event string, data any) {
		s.queue.push(pushEvent{Event: event, Data: data})
	})
	go s.runCore()

	s.app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		s.onStarted()
	})
	s.app.Event.OnApplicationEvent(events.Common.ThemeChanged, func(*application.ApplicationEvent) {
		go s.onSystemThemeChanged()
	})
	// Opening the app again while it runs (Finder, Launchpad, Spotlight, `open`)
	// arrives as applicationShouldHandleReopen, not as a second instance. Wails'
	// default listener would show every hidden window at its last position; the
	// hook cancels that and shows the main panel instead.
	s.app.Event.RegisterApplicationEventHook(events.Mac.ApplicationShouldHandleReopen, func(e *application.ApplicationEvent) {
		e.Cancel()
		go s.openMainUI()
	})
	watchLaunchEvent()

	if err := s.app.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		s.shutdownCore()
		return 1
	}
	s.shutdownCore()
	return 0
}

// wailsNotifyBackend adapts the Wails notifications service. It is started manually
// (not registered as a Service) so none of its methods are bound to JavaScript.
func wailsNotifyBackend(changed func(string), feedback func()) notifyBackend {
	ns := notifications.New()
	ns.OnNotificationResponse(func(r notifications.NotificationResult) {
		if r.Error == nil && r.Response.ID == "crash-report" {
			go feedback()
		}
	})
	return notifyBackend{
		Start: func() error {
			return ns.ServiceStartup(context.Background(), application.ServiceOptions{})
		},
		Changed:   changed,
		Check:     ns.CheckNotificationAuthorization,
		Authorize: ns.RequestNotificationAuthorization,
		Send: func(n notification) error {
			return ns.SendNotification(notifications.NotificationOptions{ID: n.ID, Title: n.Title, Body: n.Body})
		},
	}
}

// runCore owns the platform host until shutdown and reports readiness or lock failures.
func (s *Shell) runCore() {
	go func() {
		err := s.core.WaitReady(s.coreCtx)
		switch {
		case err == nil:
			close(s.coreReady)
			s.queue.push(pushEvent{Event: "background_state", Data: s.core.background()})
			s.queue.push(pushEvent{Event: "snapshot", Data: s.core.Snapshot()})
		case errors.Is(err, agent.ErrCoreLocked):
			s.setCoreError(agent.ErrCoreLocked.Error())
		}
	}()
	defer close(s.coreDone)
	if !s.showUpdate() {
		return
	}
	go s.acceptUpdate()
	if err := s.core.Run(s.coreCtx); err != nil && s.coreCtx.Err() == nil {
		msg := err.Error()
		if !errors.Is(err, agent.ErrCoreRunning) {
			msg = agent.ErrCoreLocked.Error()
		}
		s.setCoreError(msg)
	}
}

func (s *Shell) setCoreError(msg string) {
	s.mu.Lock()
	s.coreErr = msg
	s.mu.Unlock()
	s.queue.push(pushEvent{Event: "core_error", Data: map[string]string{"message": msg}})
}

func (s *Shell) coreError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.coreErr
}

// onStarted runs once the native application is up.
func (s *Shell) onStarted() {
	go s.queue.run(s.deliver)
	applyNativeTheme(s.currentTheme(), nil)
	s.ensureWindow(windowPopover, nil) // warm the popover so the first click is instant
	s.setupTray()
	go s.checkCrashes()
	drillSignin(s)
	go s.updates.run(s.coreCtx, s.accepted, s.coreReady)
	go followInstall(s.coreCtx, s.job, shellWorld{s: s}.windowOpen)
	go followInstall(s.coreCtx, s.codex, shellWorld{s: s}.windowOpen)
	go watchAccessibility(s.stopWatch, s.broadcastEnv)
	go migrateAutostart(s.autostart)
	// A hand-started launch shows the main panel: the tray icon may be hidden
	// by the notch, a menu bar manager or the Windows overflow area.
	if revealOnLaunch(os.Args, launchedAtLogin()) {
		go s.openMainUI()
	}
}

// deliver applies shell-side effects of a Core event and forwards it to every window.
func (s *Shell) deliver(ev pushEvent) {
	switch ev.Event {
	case "snapshot":
		if snap, ok := ev.Data.(desktopSnapshot); ok {
			s.onSnapshot(snap)
		}
	case "update_state", "core_error":
	default:
		for _, n := range s.rules.event(ev.Event, time.Now()) {
			s.notifier.notify(n)
		}
	}
	s.app.Event.Emit("core:push", ev)
}

func (s *Shell) onSnapshot(snap desktopSnapshot) {
	s.quota.observe(snap, s.notifier)
	s.updates.follow(snap.ClientUpdate)
	s.setTrayTone(snap.View.TrayTone, snap.View.StatusText)
	for _, n := range s.rules.snapshot(snap.LocalSnapshot, time.Now()) {
		s.notifier.notify(n)
	}
	s.bridge.mu.Lock()
	override := s.bridge.sessionTheme
	s.bridge.mu.Unlock()
	if t := normalizeTheme(snap.Config.Theme); override == "" && !snap.ThemeSessionOnly && t != s.currentTheme() {
		s.applyTheme(t)
	}
}

// ---------- tray ----------

func (s *Shell) setupTray() {
	s.trayMu.Lock()
	defer s.trayMu.Unlock()
	s.tray = s.newTray(s.trayTone)
}

// newTray creates and configures a tray for tone. Requires trayMu.
func (s *Shell) newTray(tone string) *application.SystemTray {
	tray := s.app.SystemTray.New()
	tray.SetTooltip(appName)
	s.applyTrayIcons(tray, tone)
	tray.OnClick(func() { go s.togglePopover() })
	if trayRightClickMenu {
		menu := application.NewMenu()
		menu.Add("打开主面板").OnClick(func(*application.Context) { go s.openPopover() })
		menu.Add("设置…").OnClick(func(*application.Context) { go s.openWindow(windowSettings, "", "") })
		menu.AddSeparator()
		menu.Add("退出").OnClick(func(*application.Context) { go s.requestQuit() })
		tray.SetMenu(menu)
		tray.OnRightClick(func() { tray.OpenMenu() })
	} else {
		tray.OnRightClick(func() { go s.togglePopover() })
	}
	if popoverAnchorsToTray {
		if sw := s.window(windowPopover); sw != nil {
			tray.AttachWindow(sw.w).WindowOffset(trayWindowOffset).WindowDebounce(200 * time.Millisecond)
		}
	}
	return tray
}

// applyTrayIcons sets the icons for tone on tray. Requires trayMu.
func (s *Shell) applyTrayIcons(tray *application.SystemTray, tone string) {
	set := renderTrayIcons(tone, platformName, s.app.Env.IsDarkMode())
	if set.Template {
		tray.SetTemplateIcon(set.Icon)
	} else {
		tray.SetIcon(set.Icon)
	}
	if set.DarkIcon != nil {
		tray.SetDarkModeIcon(set.DarkIcon)
	}
	s.trayTemplate = set.Template
}

func (s *Shell) setTrayTone(tone, status string) {
	tone = normalizeTone(tone)
	s.trayMu.Lock()
	defer s.trayMu.Unlock()
	if s.tray == nil {
		s.trayTone = tone
		return
	}
	if status != "" {
		s.tray.SetTooltip(appName + " · " + status)
	}
	if tone == s.trayTone {
		return
	}
	s.trayTone = tone
	s.refreshTrayLocked()
}

// refreshTrayLocked re-renders the current tone. Wails cannot turn a macOS status
// item image back from template mode, so going from a template (normal) icon to a
// badged colour icon recreates the status item.
func (s *Shell) refreshTrayLocked() {
	next := renderTrayIcons(s.trayTone, platformName, s.app.Env.IsDarkMode())
	if trayTemplateCapable && s.trayTemplate && !next.Template {
		old := s.tray
		s.tray = s.newTray(s.trayTone)
		old.Destroy()
		return
	}
	s.applyTrayIcons(s.tray, s.trayTone)
}

// ---------- windows ----------

func (s *Shell) window(name string) *shellWindow {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.windows[name]
}

func (s *Shell) currentTheme() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.theme
}

// pageURL builds e.g. /popover.html?platform=mac&theme=system&backdrop=translucent.
func (s *Shell) pageURL(name string, extra url.Values) string {
	q := url.Values{}
	q.Set("platform", platformName)
	q.Set("theme", s.currentTheme())
	q.Set("backdrop", detectBackdrop(name))
	for k, v := range extra {
		q[k] = v
	}
	return "/" + name + ".html?" + q.Encode()
}

// canvasColour is the native background behind solid windows (§7.1).
func (s *Shell) canvasColour() application.RGBA {
	dark := false
	switch s.currentTheme() {
	case "dark":
		dark = true
	case "system":
		dark = s.app.Env.IsDarkMode()
	}
	if dark {
		return application.NewRGB(0x11, 0x13, 0x18)
	}
	return application.NewRGB(0xF4, 0xF6, 0xF9)
}

// clearNativeBackground reports windows whose NSWindow background must stay clear
// (the macOS popover draws its own rounded fill), so theme sync must not repaint it.
func clearNativeBackground(name string) bool {
	return platformName == "mac" && name == windowPopover
}

func windowsTheme(theme string) application.Theme {
	switch theme {
	case "dark":
		return application.Dark
	case "light":
		return application.Light
	}
	return application.SystemDefault
}

func (s *Shell) windowOptions(name string, extra url.Values) application.WebviewWindowOptions {
	translucent := detectBackdrop(name) == backdropTranslucent
	o := application.WebviewWindowOptions{
		Name:                       name,
		URL:                        s.pageURL(name, extra),
		Hidden:                     true,
		DisableResize:              true,
		DevToolsEnabled:            devToolsEnabled,
		DefaultContextMenuDisabled: !devToolsEnabled,
		ZoomControlEnabled:         false,
		BackgroundColour:           s.canvasColour(),
		BackgroundType:             application.BackgroundTypeSolid,
	}
	o.Windows.Theme = windowsTheme(s.currentTheme())
	o.Windows.BackdropType = application.None
	o.Mac.Backdrop = application.MacBackdropNormal
	if translucent {
		o.BackgroundType = application.BackgroundTypeTranslucent
		o.Mac.Backdrop = application.MacBackdropTranslucent
		o.Windows.BackdropType = application.Mica
	}
	switch name {
	case windowPopover:
		o.Title = appName
		o.Width, o.Height = popoverWidth, popoverInitialHeight
		o.Frameless = true
		o.AlwaysOnTop = true
		o.Windows.HiddenOnTaskbar = true
		o.Mac.WindowLevel = application.MacWindowLevelFloating
		o.Mac.CornerRadius = popoverCornerRadius
		if platformName == "mac" {
			// The popover is a rounded panel: keep the NSWindow itself clear so its
			// square frame never shows behind the clipped corners. With "Reduce
			// transparency" the opaque fill comes from the page (.popover background).
			o.BackgroundColour = application.NewRGBA(0, 0, 0, 0)
			if !translucent {
				o.BackgroundType = application.BackgroundTypeTransparent
				o.Mac.Backdrop = application.MacBackdropTransparent
			}
		}
		o.Mac.CollectionBehavior = application.MacWindowCollectionBehaviorCanJoinAllSpaces |
			application.MacWindowCollectionBehaviorFullScreenAuxiliary |
			application.MacWindowCollectionBehaviorIgnoresCycle
	case windowSettings:
		o.Title = "Oliver ACCTS 设置"
		o.Width, o.Height = 640, 460
		o.MaximiseButtonState = application.ButtonDisabled
		o.FullscreenButtonState = application.ButtonDisabled
		o.Mac.TitleBar = application.MacTitleBarHiddenInset
		// Use AppKit's compact spacing to center the controls over the rail.
		o.Mac.TitleBar.ToolbarStyle = application.MacToolbarStyleUnifiedCompact
		o.Mac.TabbingMode = application.MacWindowTabbingModeDisallowed
	case windowLogin:
		o.Title = "登录 Oliver ACCTS"
		o.Width, o.Height = 360, 424
		o.MaximiseButtonState = application.ButtonDisabled
		o.Mac.TitleBar = application.MacTitleBarHidden
		o.Mac.TabbingMode = application.MacWindowTabbingModeDisallowed
		if platformName == "mac" {
			o.MinimiseButtonState = application.ButtonHidden
			o.MaximiseButtonState = application.ButtonHidden
			o.FullscreenButtonState = application.ButtonHidden
		}
	}
	return o
}

// ensureWindow lazily creates a hidden window; windows are never destroyed.
func (s *Shell) ensureWindow(name string, extra url.Values) *shellWindow {
	s.winMu.Lock()
	defer s.winMu.Unlock()
	if sw := s.window(name); sw != nil {
		return sw
	}
	opts := s.windowOptions(name, extra)
	sw := &shellWindow{name: name, targetW: opts.Width, targetH: opts.Height}
	sw.w = s.app.Window.NewWithOptions(opts)
	sw.w.OnWindowEvent(events.Common.WindowFocus, func(*application.WindowEvent) { s.notifier.refresh() })
	sw.w.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if s.quitting.Load() {
			return
		}
		e.Cancel()
		if name == windowLogin {
			s.app.Event.Emit("ui:reset", map[string]string{"window": name})
		}
		go s.hideNativeWindow(name)
	})
	if name == windowPopover {
		sw.w.OnWindowEvent(events.Common.WindowLostFocus, func(*application.WindowEvent) {
			go s.onPopoverBlur()
		})
	}
	s.mu.Lock()
	s.windows[name] = sw
	s.mu.Unlock()
	return sw
}

// showWindow reveals a window once its first frame is ready (or after the fallback).
func (s *Shell) showWindow(name string, extra url.Values) {
	sw := s.ensureWindow(name, extra)
	s.mu.Lock()
	if !sw.ready {
		sw.pendingShow = true
		if sw.fallback == nil {
			sw.fallback = time.AfterFunc(firstFrameFallback, func() { s.revealIfPending(name) })
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.reveal(name)
}

func (s *Shell) revealIfPending(name string) {
	s.mu.Lock()
	sw := s.windows[name]
	pending := sw != nil && sw.pendingShow
	s.mu.Unlock()
	if pending {
		s.reveal(name)
	}
}

func (s *Shell) reveal(name string) {
	sw := s.window(name)
	if sw == nil || s.quitting.Load() {
		return
	}
	s.mu.Lock()
	sw.pendingShow = false
	if sw.fallback != nil {
		sw.fallback.Stop()
		sw.fallback = nil
	}
	first := !sw.shownOnce
	sw.shownOnce = true
	s.lastReveal = time.Now()
	s.mu.Unlock()

	if name == windowPopover {
		s.positionPopover(sw)
		roundPopoverCorners(sw.w.NativeWindow())
	} else if first {
		sw.w.Center()
	}
	sw.w.Show()
	sw.w.Focus()
	s.app.Event.Emit("ui:shown", map[string]string{"window": name})
}

func (s *Shell) hideWindow(name string) {
	if name == windowLogin {
		s.app.Event.Emit("ui:reset", map[string]string{"window": name})
	}
	s.hideNativeWindow(name)
}
func (s *Shell) hideNativeWindow(name string) {
	sw := s.window(name)
	if sw == nil {
		return
	}
	s.mu.Lock()
	sw.pendingShow = false
	s.mu.Unlock()
	sw.w.Hide()
	s.app.Event.Emit("ui:hidden", map[string]string{"window": name})
}

// ---------- popover ----------

func (s *Shell) togglePopover() {
	sw := s.ensureWindow(windowPopover, nil)
	if sw.w.IsVisible() {
		s.hideWindow(windowPopover)
		return
	}
	s.mu.Lock()
	recent := time.Since(s.lastBlurHide) < trayClickAfterBlur
	s.mu.Unlock()
	if recent {
		return
	}
	s.openPopover()
}

func (s *Shell) openPopover() {
	s.mu.Lock()
	s.popAnchor = nil // re-sample the tray / cursor position
	s.popAtLaunch = false
	s.mu.Unlock()
	s.showWindow(windowPopover, nil)
}

// openMainUI shows the popover for a launch or reopen of the app. It does not
// rely on the tray icon being visible: macOS places it at the top-right of the
// screen under the mouse, Windows at the notification-area corner of the
// monitor under the cursor. An open popover is only brought to the front.
func (s *Shell) openMainUI() {
	sw := s.ensureWindow(windowPopover, nil)
	if sw.w.IsVisible() {
		s.mu.Lock()
		s.lastReveal = time.Now()
		s.mu.Unlock()
		sw.w.Focus()
		return
	}
	s.mu.Lock()
	s.popAnchor = nil
	s.popAtLaunch = true
	s.mu.Unlock()
	s.showWindow(windowPopover, nil)
}

func (s *Shell) onPopoverBlur() {
	sw := s.window(windowPopover)
	if sw == nil || !sw.w.IsVisible() {
		return
	}
	s.mu.Lock()
	if time.Since(s.lastReveal) < blurGraceAfterShow {
		s.mu.Unlock()
		return
	}
	s.lastBlurHide = time.Now()
	s.mu.Unlock()
	s.hideWindow(windowPopover)
}

// positionPopover places the popover under the macOS status item (or, for a
// launch, at the top-right of the screen) or next to the Windows notification
// area, at the current content height.
func (s *Shell) positionPopover(sw *shellWindow) {
	s.mu.Lock()
	h := s.popHeight
	atLaunch := s.popAtLaunch
	s.mu.Unlock()
	if atLaunch && placeLaunchPopover(sw.w.NativeWindow(), popoverWidth, h) {
		return
	}
	if rect, anchor, ok := popoverPhysicalBounds(popoverWidth, h, nil); ok {
		s.mu.Lock()
		s.popAnchor = anchor
		s.mu.Unlock()
		sw.w.SetPhysicalBounds(application.Rect{X: rect.X, Y: rect.Y, Width: rect.W, Height: rect.H})
		return
	}
	sw.w.SetSize(popoverWidth, h)
	s.trayMu.Lock()
	tray := s.tray
	s.trayMu.Unlock()
	if tray != nil {
		_ = tray.PositionWindow(sw.w, trayWindowOffset)
		if popoverAnchorsToTray {
			resizeKeepingTop(sw.w.NativeWindow(), popoverWidth, h)
		}
	}
}

func (s *Shell) setPopoverHeight(h int) {
	sw := s.window(windowPopover)
	if sw == nil {
		return
	}
	s.mu.Lock()
	if h == s.popHeight {
		s.mu.Unlock()
		return
	}
	s.popHeight = h
	anchor := s.popAnchor
	s.mu.Unlock()

	if anchor != nil && sw.w.IsVisible() {
		if rect, _, ok := popoverPhysicalBounds(popoverWidth, h, anchor); ok {
			sw.w.SetPhysicalBounds(application.Rect{X: rect.X, Y: rect.Y, Width: rect.W, Height: rect.H})
			return
		}
	}
	if resizeKeepingTop(sw.w.NativeWindow(), popoverWidth, h) {
		return
	}
	sw.w.SetSize(popoverWidth, h)
}

// ---------- shellHost (bridge) ----------

// Wails attaches the calling native window to binding contexts. Never trust
// window names or process and bundle paths supplied by the page.
func (s *Shell) trustedWindow(ctx context.Context) bool {
	w, ok := ctx.Value(application.WindowKey).(*application.WebviewWindow)
	if !ok || w == nil || s.quitting.Load() {
		return false
	}
	sw := s.window(w.Name())
	return sw != nil && sw.w == w && w.IsVisible()
}

func (s *Shell) desktopState() desktopState {
	enabled, supported, err := s.launchAtLogin()
	s.notifier.refresh()
	bds := backdrops()
	return desktopState{
		Runtime:                s.runtime,
		Background:             s.core.background(),
		LaunchAtLogin:          enabled,
		LaunchAtLoginSupported: supported,
		LaunchAtLoginStatus:    loginItemStatus(enabled, supported, err),
		NotificationStatus:     s.notifier.status(),
		NotificationScope:      []string{"grant_expiry", "certificate", "revocation", "budget", "quota"},
		Theme:                  s.currentTheme(),
		Backdrop:               bds[windowSettings],
		Backdrops:              bds,
		Platform:               platformName,
		Update:                 s.updates.state(),
		Signin:                 s.bridge.signin.current(),
		CoreError:              s.coreError(),
	}
}

func (s *Shell) uiReady(window string, width, height int) {
	s.shownOnce.Do(func() { close(s.shown) })
	sw := s.window(window)
	if sw == nil {
		return
	}
	s.mu.Lock()
	first := !sw.ready
	sw.ready = true
	pending := sw.pendingShow
	s.mu.Unlock()

	if window == windowPopover {
		if height > 0 {
			s.setPopoverHeight(clampPopoverHeight(height))
		}
	} else if first {
		s.correctClientSize(sw, width, height)
	}
	if pending {
		s.reveal(window)
	}
	if window == windowSettings && first {
		s.sendFeedbackNavigation()
	}
	s.emitQuit(window)
}

// correctClientSize makes the WebView client area exactly the designed size. Windows
// sizes include the native title bar and frame, which differ per build and DPI.
func (s *Shell) correctClientSize(sw *shellWindow, cw, ch int) {
	if cw <= 0 || ch <= 0 {
		return
	}
	dw, dh := sw.targetW-cw, sw.targetH-ch
	if (dw == 0 && dh == 0) || dw < -8 || dh < -8 || dw > 120 || dh > 120 {
		return
	}
	w, h := sw.w.Size()
	sw.w.SetSize(w+dw, h+dh)
}

func (s *Shell) resizePopover(height int) { s.setPopoverHeight(height) }

func (s *Shell) openWindow(window, tab, section string) error {
	switch window {
	case windowPopover:
		s.openPopover()
		return nil
	case windowSettings:
		extra := url.Values{}
		if tab != "" {
			extra.Set("tab", tab)
		}
		if section == "feedback" {
			s.mu.Lock()
			s.feedbackPending = true
			s.mu.Unlock()
		} else if section != "" {
			extra.Set("section", section)
		}
		s.showWindow(windowSettings, extra)
		if section == "feedback" {
			s.sendFeedbackNavigation()
		} else {
			s.app.Event.Emit("ui:navigate", map[string]string{"window": windowSettings, "tab": tab, "section": section})
		}
	case windowLogin:
		s.showWindow(windowLogin, nil)
		s.app.Event.Emit("ui:reset", map[string]string{"window": windowLogin})
	}
	if sw := s.window(windowPopover); sw != nil && sw.w.IsVisible() {
		s.hideWindow(windowPopover)
	}
	return nil
}

func (s *Shell) closeWindow(window string) error {
	s.hideWindow(window)
	return nil
}

func (s *Shell) openURL(u string) error { return s.app.Browser.OpenURL(u) }

func (s *Shell) dialogParent() *application.WebviewWindow {
	if sw := s.window(windowSettings); sw != nil && sw.w.IsVisible() {
		return sw.w
	}
	return nil
}

func (s *Shell) pickDirectory() (string, error) {
	d := s.app.Dialog.OpenFile().
		CanChooseDirectories(true).
		CanChooseFiles(false).
		CanCreateDirectories(true).
		ShowHiddenFiles(true).
		SetTitle("选择凭据目录").
		SetButtonText("选择")
	if home, err := os.UserHomeDir(); err == nil {
		d.SetDirectory(home)
	}
	if p := s.dialogParent(); p != nil {
		d.AttachToWindow(p)
	}
	path, err := d.PromptForSingleSelection()
	if err != nil {
		if path == "" {
			return "", nil
		}
		return "", errors.New("无法打开目录选择窗口")
	}
	return path, nil
}

func (s *Shell) saveFile(defaultName string, data []byte) (string, error) {
	d := s.app.Dialog.SaveFile().
		SetFilename(defaultName).
		CanCreateDirectories(true).
		AddFilter("JSON", "*.json").
		SetButtonText("导出")
	if home, err := os.UserHomeDir(); err == nil {
		dir := filepath.Join(home, "Downloads")
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			dir = home
		}
		d.SetDirectory(dir)
	}
	if p := s.dialogParent(); p != nil {
		d.AttachToWindow(p)
	}
	path, err := d.PromptForSingleSelection()
	if err != nil || path == "" {
		return "", nil
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", errors.New("写入诊断文件失败")
	}
	return path, nil
}

func (s *Shell) revealPath(path string) error {
	if err := s.app.Env.OpenFileManager(path, true); err != nil {
		return errors.New("无法打开文件位置")
	}
	return nil
}

func (s *Shell) launchAtLogin() (bool, bool, error) {
	if !s.autostart.supported() {
		return false, false, nil
	}
	enabled, err := s.autostart.enabled()
	if err != nil {
		return false, true, errors.New("无法读取开机自启状态")
	}
	return enabled, true, nil
}

func (s *Shell) setLaunchAtLogin(enabled bool) error {
	if _, _, err := s.launchAtLogin(); err != nil {
		return err
	}
	return s.autostart.setEnabled(enabled)
}

// applyTheme syncs NSAppearance / DWM dark mode and the solid window background with
// the preference, then tells every page (§7.3).
func (s *Shell) applyTheme(theme string) {
	theme = normalizeTheme(theme)
	s.mu.Lock()
	s.theme = theme
	s.mu.Unlock()
	s.syncNativeAppearance()
	s.broadcastEnv()
}

func (s *Shell) syncNativeAppearance() {
	theme := s.currentTheme()
	s.mu.Lock()
	list := make([]*shellWindow, 0, len(s.windows))
	for _, sw := range s.windows {
		list = append(list, sw)
	}
	s.mu.Unlock()
	handles := make([]unsafe.Pointer, 0, len(list))
	colour := s.canvasColour()
	for _, sw := range list {
		handles = append(handles, sw.w.NativeWindow())
		if detectBackdrop(sw.name) == backdropSolid && !clearNativeBackground(sw.name) {
			sw.w.SetBackgroundColour(colour)
		}
	}
	applyNativeTheme(theme, handles)
	s.trayMu.Lock()
	if s.tray != nil && !s.trayTemplate {
		s.refreshTrayLocked()
	}
	s.trayMu.Unlock()
}

func (s *Shell) onSystemThemeChanged() {
	// Wails re-applies each window's creation-time theme on system changes; restore
	// the user's preference afterwards.
	time.Sleep(50 * time.Millisecond)
	s.syncNativeAppearance()
	s.broadcastEnv()
}

// broadcastEnv sends ui:env {theme, platform, backdrop, backdrops} to every page.
func (s *Shell) broadcastEnv() {
	s.bridge.mu.Lock()
	sessionOnly := s.bridge.sessionTheme != ""
	s.bridge.mu.Unlock()
	bds := backdrops()
	s.app.Event.Emit("ui:env", map[string]any{
		"theme":            s.currentTheme(),
		"themeSessionOnly": sessionOnly,
		"platform":         platformName,
		"backdrop":         bds[windowSettings],
		"backdrops":        bds,
	})
}

// ---------- shutdown ----------

func (s *Shell) quit() {
	if !s.quitting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		s.shutdownCore()
		s.app.Quit()
	}()
}

// quitSession and keepSession are what the bridge needs of the core for that.
func (s *Shell) quitSession(name string, at json.RawMessage) error {
	return s.core.quitSession(name, at)
}
func (s *Shell) keepSession(name string) { s.core.keepSession(name) }

// userLeaves: the computer is being turned off, or its user logs out of it. That
// ends a session like quitting does. The end of this program alone says nothing
// about its user: an update ends it, and so does a failure.
func (s *Shell) userLeaves() {
	ctx := clicked(context.Background())
	endedNow(ctx)
	_ = s.core.quitSession("system", numbered(ctx, nil))
}

func (s *Shell) setBackground(ctx context.Context, on bool) (backgroundState, error) {
	return s.core.setBackground(ctx, on)
}
func (s *Shell) openLoginItems() error { return s.core.openLoginItems() }
func (s *Shell) requestQuit() {
	target := windowPopover
	if sw := s.window(windowSettings); sw != nil && sw.w.IsVisible() && sw.w.IsFocused() {
		target = windowSettings
	}
	s.mu.Lock()
	s.pendingQuit = target
	s.mu.Unlock()
	if target == windowPopover {
		// Not a tray click: keep an open popover where it is, otherwise use the
		// launch spot, which is visible even when the status item is not.
		s.openMainUI()
	}
	s.emitQuit(target)
}
func (s *Shell) emitQuit(target string) {
	s.mu.Lock()
	sw := s.windows[target]
	ready := sw != nil && sw.ready && s.pendingQuit == target
	if ready {
		s.pendingQuit = ""
	}
	s.mu.Unlock()
	if ready {
		s.queue.push(pushEvent{Event: "quit_requested", Data: map[string]string{"window": target}})
	}
}

// Cancellation disconnects the UI. Only an embedded host or the dedicated
// parent of a session owns shutdown of the writer.
func (s *Shell) shutdownCore() {
	s.shutdownOnce.Do(func() {
		s.quitting.Store(true)
		s.updates.left()
		s.bridge.clip.flush()
		s.bridge.install.Close()
		s.bridge.codex.Close()
		s.bridge.signin.leave() // the core still has to hear about it
		s.coreCancel()
		agent.AwaitEnd(context.Background(), s.coreDone, coreStopTimeout, agent.RenewalPatience, func() bool {
			c, ok := s.core.(interface{ Renewing() bool }) // a Core in its own process looks after itself
			return ok && c.Renewing()
		})
		signinRemoved(3 * time.Second)
		close(s.stopWatch)
		s.queue.close()
	})
}

func (s *Shell) sendFeedbackNavigation() {
	s.mu.Lock()
	sw := s.windows[windowSettings]
	if !s.feedbackPending || sw == nil || !sw.ready {
		s.mu.Unlock()
		return
	}
	s.feedbackPending = false
	s.mu.Unlock()
	s.bridge.mu.Lock()
	prefill := s.bridge.prefill
	s.bridge.prefill = nil
	s.bridge.mu.Unlock()
	s.app.Event.Emit("ui:navigate", map[string]any{"window": windowSettings, "tab": "general", "section": "feedback", "prefill": prefill})
}
func (s *Shell) checkCrashes() {
	select {
	case <-s.coreReady:
	case <-s.coreDone:
	case <-time.After(5 * time.Second):
	case <-s.coreCtx.Done():
		return
	}
	connected := s.core.background().Connected
	var list []agent.PendingCrash
	var err error
	if connected {
		list, err = agent.PendingCrashes(s.bridge.fallback.Dir)
	} else {
		list, err = s.bridge.fallback.Pending()
	}
	if err != nil || len(list) == 0 {
		return
	}
	auto := s.core.Snapshot().Config.AutoSendCrashReports
	if !connected {
		auto = s.bridge.fallback.AutoSendEnabled()
	}
	if auto {
		if !connected {
			p := agent.ReportParams{Kind: "crash", Category: "crash", IncludeLogs: true, AppVersion: AppVersion, ShellLogs: agent.ProcessLog(s.bridge.fallback.Dir, "desktop").Tail(128 << 10)}
			for _, c := range list {
				p.CrashIDs = append(p.CrashIDs, c.ID)
			}
			_, _ = s.bridge.fallback.Call(s.coreCtx, "submit_report", p)
		}
		return
	}
	s.notifier.notify(notification{ID: "crash-report", Title: "Oliver ACCTS 上次意外退出", Body: "点按查看并发送崩溃报告。"})
}
