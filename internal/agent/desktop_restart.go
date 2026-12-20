package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// DesktopApp identifies a currently running ChatGPT or Codex desktop app bundle.
type DesktopApp struct {
	Name string // "ChatGPT" | "Codex"
	Path string // e.g. "/Applications/ChatGPT.app"
	PIDs []int
}

// DesktopController abstracts stopping and relaunching running desktop apps for testability.
type DesktopController interface {
	StopRunning() ([]DesktopApp, error)
	Relaunch(apps []DesktopApp) error
}

type noopDesktopController struct{}

func (noopDesktopController) StopRunning() ([]DesktopApp, error) { return nil, nil }
func (noopDesktopController) Relaunch([]DesktopApp) error        { return nil }

// DefaultDesktopController returns the macOS desktop controller in production
// and a no-op controller on non-darwin OSes or under `go test`.
func DefaultDesktopController() DesktopController {
	if runtime.GOOS != "darwin" || testing.Testing() {
		return noopDesktopController{}
	}
	return NewMacDesktopController()
}

// MacDesktopController stops and relaunches running ChatGPT.app / Codex.app without osascript
// (avoiding macOS Automation permission dialogs) and never launches apps that were not running.
type MacDesktopController struct {
	GracefulTimeout time.Duration
	KillTimeout     time.Duration
}

func NewMacDesktopController() *MacDesktopController {
	return &MacDesktopController{
		GracefulTimeout: 3 * time.Second,
		KillTimeout:     1 * time.Second,
	}
}

func (c *MacDesktopController) gracefulTimeout() time.Duration {
	if c.GracefulTimeout > 0 {
		return c.GracefulTimeout
	}
	return 3 * time.Second
}

func (c *MacDesktopController) killTimeout() time.Duration {
	if c.KillTimeout > 0 {
		return c.KillTimeout
	}
	return 1 * time.Second
}

func findRunningMacDesktopApps() []DesktopApp {
	if runtime.GOOS != "darwin" {
		return nil
	}
	byPath := map[string]*DesktopApp{}
	var order []string
	for _, procName := range []string{"ChatGPT", "Codex"} {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		out, err := newHiddenCommand(ctx, "pgrep", "-x", procName).Output()
		cancel()
		if err != nil {
			continue
		}
		for _, line := range strings.Fields(string(out)) {
			pid, err := strconv.Atoi(strings.TrimSpace(line))
			if err != nil || pid <= 0 {
				continue
			}
			appPath := resolveAppBundlePathForPID(pid)
			if appPath == "" {
				continue
			}
			app, ok := byPath[appPath]
			if !ok {
				app = &DesktopApp{Name: procName, Path: appPath}
				byPath[appPath] = app
				order = append(order, appPath)
			}
			app.PIDs = append(app.PIDs, pid)
		}
	}
	result := make([]DesktopApp, 0, len(order))
	for _, p := range order {
		result = append(result, *byPath[p])
	}
	return result
}

func resolveAppBundlePathForPID(pid int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	out, err := newHiddenCommand(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	cancel()
	if err != nil {
		return ""
	}
	return extractAppBundlePath(strings.TrimSpace(string(out)))
}

func extractAppBundlePath(execPath string) string {
	execPath = strings.TrimSpace(execPath)
	if execPath == "" {
		return ""
	}
	idx := strings.Index(execPath, ".app/")
	if idx <= 0 {
		return ""
	}
	bundlePath := filepath.Clean(execPath[:idx+4])
	info, err := os.Stat(bundlePath)
	if err != nil || !info.IsDir() {
		return ""
	}
	return bundlePath
}

func invalidateDesktopRunningCache() {
	desktopRunningCache.Lock()
	desktopRunningCache.expires = time.Time{}
	desktopRunningCache.Unlock()
}

func (c *MacDesktopController) StopRunning() ([]DesktopApp, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	apps := findRunningMacDesktopApps()
	if len(apps) == 0 {
		return nil, nil
	}
	defer invalidateDesktopRunningCache()

	var pids []int
	var firstErr error
	for _, app := range apps {
		for _, pid := range app.PIDs {
			pids = append(pids, pid)
			if err := signalTerm(pid); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("停止 %s (PID %d) 失败: %w", app.Name, pid, err)
			}
		}
	}

	waitExited := func(timeout, poll time.Duration) []int {
		deadline := time.Now().Add(timeout)
		for {
			var alive []int
			for _, pid := range pids {
				if processAlive(pid) {
					alive = append(alive, pid)
				}
			}
			if len(alive) == 0 || !time.Now().Before(deadline) {
				return alive
			}
			time.Sleep(poll)
		}
	}

	remaining := waitExited(c.gracefulTimeout(), 100*time.Millisecond)
	if len(remaining) > 0 {
		pids = remaining
		for _, pid := range remaining {
			if err := signalKill(pid); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("强制终止进程 (PID %d) 失败: %w", pid, err)
			}
		}
		remaining = waitExited(c.killTimeout(), 50*time.Millisecond)
		if len(remaining) > 0 && firstErr == nil {
			firstErr = fmt.Errorf("应用未能完全退出 (剩余 %d 个进程)", len(remaining))
		}
	}
	return apps, firstErr
}

func (c *MacDesktopController) Relaunch(apps []DesktopApp) error {
	if runtime.GOOS != "darwin" || len(apps) == 0 {
		return nil
	}
	defer invalidateDesktopRunningCache()
	var errs []error
	for _, app := range apps {
		if strings.TrimSpace(app.Path) == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := newHiddenCommand(ctx, "open", app.Path).Run()
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("拉起 %s 失败: %w", app.Name, err))
		}
	}
	return errors.Join(errs...)
}

// DesktopManager serializes stop -> mutate -> relaunch around identity-changing auth.json
// edits and coalesces rapid consecutive relaunches via a short debounce window.
type DesktopManager struct {
	ctrl     DesktopController
	Debounce time.Duration

	runMu     sync.Mutex
	mu        sync.Mutex
	onRestart func(apps []DesktopApp, err error)
	pending   []DesktopApp
	timer     *time.Timer
	timerGen  uint64
}

func NewDesktopManager(ctrl DesktopController) *DesktopManager {
	if ctrl == nil {
		ctrl = DefaultDesktopController()
	}
	debounce := 400 * time.Millisecond
	if testing.Testing() {
		debounce = 0
	}
	return &DesktopManager{
		ctrl:     ctrl,
		Debounce: debounce,
	}
}

func (m *DesktopManager) SetOnRestart(fn func(apps []DesktopApp, err error)) {
	m.mu.Lock()
	m.onRestart = fn
	m.mu.Unlock()
}

func mergeDesktopApps(a, b []DesktopApp) []DesktopApp {
	if len(a) == 0 {
		return append([]DesktopApp(nil), b...)
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]DesktopApp, 0, len(a)+len(b))
	for _, item := range a {
		if _, ok := seen[item.Path]; !ok {
			seen[item.Path] = struct{}{}
			out = append(out, item)
		}
	}
	for _, item := range b {
		if _, ok := seen[item.Path]; !ok {
			seen[item.Path] = struct{}{}
			out = append(out, item)
		}
	}
	return out
}

// FormatDesktopAppNames formats stopped/restarted desktop app names for concise UI logs.
func FormatDesktopAppNames(apps []DesktopApp) string {
	seen := make(map[string]struct{}, len(apps))
	var names []string
	for _, app := range apps {
		n := strings.TrimSpace(app.Name)
		if n == "" {
			n = strings.TrimSuffix(filepath.Base(app.Path), ".app")
		}
		if n == "" {
			continue
		}
		if _, ok := seen[n]; !ok {
			seen[n] = struct{}{}
			names = append(names, n)
		}
	}
	return strings.Join(names, "、")
}

// Run executes: stop running ChatGPT/Codex apps -> mutate() -> relaunch stopped apps.
// If immediate is false and Debounce > 0, rapid consecutive mutations keep the app stopped
// and coalesce into a single relaunch once writes settle.
func (m *DesktopManager) Run(immediate bool, mutate func() error) error {
	if m == nil {
		return mutate()
	}
	m.runMu.Lock()
	defer m.runMu.Unlock()

	// Cancel any pending debounced relaunch so the app cannot pop up mid-write.
	m.mu.Lock()
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.timerGen++
	carried := m.pending
	m.pending = nil
	cb := m.onRestart
	debounce := m.Debounce
	m.mu.Unlock()

	stopped, stopErr := m.ctrl.StopRunning()
	merged := mergeDesktopApps(carried, stopped)

	mutateErr := mutate()

	if len(merged) == 0 {
		if stopErr != nil && cb != nil {
			cb(nil, stopErr)
		}
		return mutateErr
	}

	if immediate || debounce <= 0 {
		relaunchErr := m.ctrl.Relaunch(merged)
		if cb != nil {
			cb(merged, errors.Join(stopErr, relaunchErr))
		}
		return mutateErr
	}

	m.mu.Lock()
	m.pending = mergeDesktopApps(m.pending, merged)
	m.timerGen++
	gen := m.timerGen
	pendingStopErr := stopErr
	m.timer = time.AfterFunc(debounce, func() {
		m.mu.Lock()
		if m.timerGen != gen {
			m.mu.Unlock()
			return
		}
		toLaunch := m.pending
		m.pending = nil
		m.timer = nil
		notify := m.onRestart
		m.mu.Unlock()
		if len(toLaunch) == 0 {
			return
		}
		rErr := m.ctrl.Relaunch(toLaunch)
		if notify != nil {
			notify(toLaunch, errors.Join(pendingStopErr, rErr))
		}
	})
	m.mu.Unlock()
	return mutateErr
}

// Flush immediately relaunches any stopped apps waiting on a debounce timer.
func (m *DesktopManager) Flush() error {
	if m == nil {
		return nil
	}
	m.runMu.Lock()
	defer m.runMu.Unlock()
	m.mu.Lock()
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.timerGen++
	toLaunch := m.pending
	m.pending = nil
	cb := m.onRestart
	m.mu.Unlock()
	if len(toLaunch) == 0 {
		return nil
	}
	err := m.ctrl.Relaunch(toLaunch)
	if cb != nil {
		cb(toLaunch, err)
	}
	return err
}

// CancelPending discards delayed relaunches during non-interactive cleanup.
func (m *DesktopManager) CancelPending() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.timerGen++
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.pending = nil
}
