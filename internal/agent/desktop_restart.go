package agent

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// DesktopApp identifies a currently running ChatGPT or Codex desktop app.
type DesktopApp struct {
	Name string // "ChatGPT" | "Codex"
	Path string // what reopens it, e.g. "/Applications/ChatGPT.app"
	PIDs []int
}

// Closing ChatGPT for Windows from outside skips its own question about running
// tasks. On a Mac it quits normally and can still ask.
var desktopCannotAsk = runtime.GOOS == "windows"

// DesktopController abstracts stopping and relaunching running desktop apps for testability.
type DesktopController interface {
	// StopRunning asks the apps to quit and returns those that did. Without
	// interrupt it leaves an app alone that would drop a running task unasked.
	StopRunning(interrupt bool) ([]DesktopApp, error)
	Relaunch(apps []DesktopApp) error
}

type noopDesktopController struct{}

func (noopDesktopController) StopRunning(bool) ([]DesktopApp, error) { return nil, nil }
func (noopDesktopController) Relaunch([]DesktopApp) error            { return nil }

// DefaultDesktopController returns the controller of this platform. Tests get
// a no-op one, so they can never close the ChatGPT of whoever runs them.
func DefaultDesktopController() DesktopController {
	if testing.Testing() {
		return noopDesktopController{}
	}
	return newPlatformDesktopController()
}

func invalidateDesktopRunningCache() {
	desktopRunningCache.Lock()
	desktopRunningCache.expires = time.Time{}
	desktopRunningCache.Unlock()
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
	return m.RunWithInterrupt(immediate, true, mutate)
}

// RunWithInterrupt is Run with explicit control over whether StopRunning may
// interrupt an application that cannot ask about running tasks (e.g. Windows).
func (m *DesktopManager) RunWithInterrupt(immediate, interrupt bool, mutate func() error) error {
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

	stopped, stopErr := m.ctrl.StopRunning(interrupt)
	merged := mergeDesktopApps(carried, stopped)

	if stopErr != nil {
		// A partial stop must never grant permission to overwrite a live login.
		err := stopErr
		if len(merged) > 0 {
			err = errors.Join(err, m.ctrl.Relaunch(merged))
		}
		if cb != nil {
			cb(merged, err)
		}
		return err
	}
	mutateErr := mutate()

	if len(merged) == 0 {
		return mutateErr
	}

	if immediate || debounce <= 0 {
		relaunchErr := m.ctrl.Relaunch(merged)
		if cb != nil {
			cb(merged, relaunchErr)
		}
		return mutateErr
	}

	m.mu.Lock()
	m.pending = mergeDesktopApps(m.pending, merged)
	m.timerGen++
	gen := m.timerGen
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
			notify(toLaunch, rErr)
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
