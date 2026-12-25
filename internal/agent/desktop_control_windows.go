//go:build windows

package agent

import (
	"errors"
	"log"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ninjaz0/oliver-helper-accts/internal/appinstall"
	"golang.org/x/sys/windows"
)

const (
	wmQueryEndSession  = 0x0011
	wmEndSession       = 0x0016
	endSessionCloseApp = 0x1 // A single app has to close. The user stays signed in.
	smtoAbortIfHung    = 0x02
	smtoErrorOnExit    = 0x20
	seeMaskNoAsync     = 0x100
	seeMaskFlagNoUI    = 0x400
)

var (
	sendMessageTimeout = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")
	shellExecuteEx     = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")
)

// windowsDesktopController closes ChatGPT the way Windows does at sign-out and
// installers do. WM_CLOSE cannot be used: it only hides the window, and the
// app keeps running in the background with the old login.
type windowsDesktopController struct {
	answer time.Duration // for the app to agree to close
	exit   time.Duration // for the app and its Codex backend to save and quit
	open   time.Duration // for a reopened app to start
	app    func(windows.Handle) (string, error)
	trust  func(string) bool
}

func newPlatformDesktopController() DesktopController {
	return &windowsDesktopController{
		// Windows allows five seconds for apps to answer session end.
		// Main ChatGPT exits in ~2-4s and its embedded codex app-server finishes
		// flushing and exits ~5-7s later, so allow 15s total (matching macOS).
		answer: 5 * time.Second, exit: 15 * time.Second,
		open: 10 * time.Second, app: desktopApp, trust: desktopTrusted,
	}
}

// desktopProcess holds a handle, so its pid is not reused while it is closed.
type desktopProcess struct {
	pid    uint32
	handle windows.Handle
	app    string // See desktopApp. Empty for the Codex backend.
}

// find opens the main process of each running app, and the renderers and
// Codex backends they started. An error means that an app may be running
// that cannot be controlled, for example because it is elevated.
func (c *windowsDesktopController) find() (mains, others []desktopProcess, err error) {
	list, err := listProcesses()
	if err != nil {
		return nil, nil, errDesktopBusy
	}
	parents := make(map[uint32]uint32, len(list))
	apps := map[uint32]bool{}
	var opened []desktopProcess
	for _, e := range list {
		parents[e.ProcessID] = e.ParentProcessID
		if !maybeDesktop(&e) {
			continue
		}
		h, openErr := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if openErr == windows.ERROR_INVALID_PARAMETER {
			continue // Already exited.
		}
		if openErr != nil {
			// Elevated unrelated processes (e.g. ChatGPT Classic or Codex CLI)
			// may deny SYNCHRONIZE while still allowing limited identity query.
			q, qErr := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
			if qErr == windows.ERROR_INVALID_PARAMETER {
				continue
			}
			if qErr != nil {
				err = errDesktopBusy
				continue
			}
			app, appErr := c.app(q)
			windows.CloseHandle(q)
			if app != "" || appErr != nil {
				err = errDesktopBusy
			}
			continue
		}
		app, appErr := c.app(h)
		if appErr != nil {
			err = errDesktopBusy
		}
		apps[e.ProcessID] = app != ""
		opened = append(opened, desktopProcess{e.ProcessID, h, app})
	}
	times := map[uint32]int64{}
	for _, p := range opened {
		if startedBy(p.pid, parents, apps, times) {
			others = append(others, p)
		} else if p.app != "" {
			mains = append(mains, p)
		} else {
			windows.CloseHandle(p.handle) // The user's own CLI, or ChatGPT Classic.
		}
	}
	return mains, others, err
}

// startedBy reports whether one of the apps started a process, directly or
// not. Windows keeps naming a parent that has exited, so one younger than its
// child is an unrelated process that reuses the pid.
func startedBy(pid uint32, parents map[uint32]uint32, apps map[uint32]bool, times map[uint32]int64) bool {
	seen := map[uint32]bool{}
	for !seen[pid] {
		seen[pid] = true
		parent := parents[pid]
		if parent == 0 || startTime(parent, times) > startTime(pid, times) {
			return false
		}
		if apps[parent] {
			return true
		}
		pid = parent
	}
	return false
}

func startTime(pid uint32, cache map[uint32]int64) int64 {
	if t, ok := cache[pid]; ok {
		return t
	}
	var t int64
	if h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid); err == nil {
		var created, exited, kernel, user windows.Filetime
		if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) == nil {
			t = created.Nanoseconds()
		}
		windows.CloseHandle(h)
	}
	cache[pid] = t
	return t
}

func (c *windowsDesktopController) isTrusted(app string) bool {
	if c.trust != nil {
		return c.trust(app)
	}
	return desktopTrusted(app)
}

func (c *windowsDesktopController) Starting() (left time.Duration) {
	mains, others, _ := c.find()
	defer closeHandles(mains)
	defer closeHandles(others)
	times := map[uint32]int64{}
	for _, p := range mains {
		left = max(left, stillStarting(time.Unix(0, startTime(p.pid, times))))
	}
	return left
}

func (c *windowsDesktopController) StopRunning(interrupt bool) ([]DesktopApp, error) {
	defer invalidateDesktopRunningCache()
	mains, others, err := c.find()
	defer closeHandles(mains)
	defer closeHandles(others)
	if err != nil {
		retainPendingWindowsBackends(others)
		return nil, err
	}
	end := time.Now().Add(c.exit)
	if len(mains) == 0 {
		if !waitPendingWindowsBackendsUntil(end) {
			return nil, errDesktopBusy
		}
		return nil, nil
	}
	for _, p := range mains {
		if !c.isTrusted(p.app) {
			log.Print("未核实桌面应用签名，跳过自动退出")
			retainPendingWindowsBackends(others)
			return nil, errDesktopBusy
		}
	}
	// Unlike a normal quit, this does not make ChatGPT ask about running tasks.
	if !interrupt || !closeWindows(topWindows(mains), c.answer) {
		// Retain backend handles even when we did not close mains: if the user
		// manually presses Ctrl+Q, the main app exits 5-7s before its embedded
		// codex.exe finishes flushing, and we must wait for it before mutating.
		retainPendingWindowsBackends(others)
		return nil, errDesktopBusy
	}
	// A timeout is not permission to kill an app or any of its children.
	// Mains and their embedded Codex backend share one graceful exit budget.
	if !waitExitUntil(mains, end) || !waitExitUntil(others, end) || !waitPendingWindowsBackendsUntil(end) {
		retainPendingWindowsBackends(others)
		return exitedApps(mains), errDesktopBusy
	}
	return exitedApps(mains), nil
}

// closeWindows asks each window whether its app may close, then tells all of
// them to save and quit. One refusal keeps the app open, like at sign-out.
func closeWindows(list []windows.HWND, timeout time.Duration) bool {
	if len(list) == 0 {
		return false
	}
	send := func(w windows.HWND, message, closing uintptr, end time.Time) (reply uintptr, ok bool, vanished bool) {
		left := max(time.Until(end).Milliseconds(), 1)
		r, _, callErr := sendMessageTimeout.Call(uintptr(w), message, closing, endSessionCloseApp,
			smtoAbortIfHung|smtoErrorOnExit, uintptr(left), uintptr(unsafe.Pointer(&reply)))
		if r != 0 {
			return reply, true, false
		}
		return 0, false, callErr == windows.ERROR_INVALID_WINDOW_HANDLE
	}
	end := time.Now().Add(timeout)
	answered := false
	for i, w := range list {
		reply, ok, vanished := send(w, wmQueryEndSession, 0, end)
		if vanished {
			continue // Transient window disappeared before we reached it.
		}
		if !ok || reply == 0 {
			// Notify already-asked windows that the close was cancelled; do not
			// block again on a window that just hung or denied access.
			cancel := list[:i]
			if ok {
				cancel = list[:i+1]
			}
			cancelBy := time.Now().Add(timeout)
			for _, asked := range cancel {
				send(asked, wmEndSession, 0, cancelBy)
			}
			log.Print("未确认所有窗口同意退出，已取消关闭请求")
			return false
		}
		answered = true
	}
	if !answered {
		return false
	}
	end = time.Now().Add(timeout)
	for _, w := range list {
		send(w, wmEndSession, 1, end)
	}
	return true
}

// Go never frees a callback, so all searches share this one.
var windowSearch struct {
	sync.Mutex
	pids  []uint32
	found []windows.HWND
}

var collectWindow = sync.OnceValue(func() uintptr {
	return windows.NewCallback(func(w windows.HWND, _ uintptr) uintptr {
		var pid uint32
		_, _ = windows.GetWindowThreadProcessId(w, &pid)
		if slices.Contains(windowSearch.pids, pid) {
			windowSearch.found = append(windowSearch.found, w)
		}
		return 1 // Continue.
	})
})

// topWindows includes hidden windows: that is all an app has left after the
// user closed it to the background.
func topWindows(mains []desktopProcess) []windows.HWND {
	windowSearch.Lock()
	defer windowSearch.Unlock()
	windowSearch.pids, windowSearch.found = nil, nil
	for _, p := range mains {
		windowSearch.pids = append(windowSearch.pids, p.pid)
	}
	_ = windows.EnumWindows(collectWindow(), nil)
	return windowSearch.found
}

func waitExitUntil(list []desktopProcess, end time.Time) bool {
	for _, p := range list {
		left := max(time.Until(end).Milliseconds(), 0)
		if e, err := windows.WaitForSingleObject(p.handle, uint32(left)); err != nil || e != windows.WAIT_OBJECT_0 {
			return false
		}
	}
	return true
}

func closeHandles(list []desktopProcess) {
	for _, p := range list {
		if p.handle != 0 {
			windows.CloseHandle(p.handle)
		}
	}
}

func exitedApps(mains []desktopProcess) []DesktopApp {
	var apps []DesktopApp
	for _, p := range mains {
		if waitExitUntil([]desktopProcess{p}, time.Time{}) {
			apps = mergeDesktopApps(apps, []DesktopApp{{Name: "ChatGPT", Path: p.app, PIDs: []int{int(p.pid)}}})
		}
	}
	return apps
}

func (c *windowsDesktopController) Relaunch(apps []DesktopApp) error {
	defer invalidateDesktopRunningCache()
	if hasPendingWindowsBackends() {
		return errDesktopBusy
	}
	var errs []error
	for _, app := range apps {
		if !c.isTrusted(app.Path) {
			errs = append(errs, errors.New("无法核实原应用签名"))
			continue
		}
		if c.running(app.Path) {
			continue
		}
		if err := shellOpen(app.Path); err != nil {
			errs = append(errs, err)
			continue
		}
		// The shell returns before the app has started.
		for end := time.Now().Add(c.open); !c.running(app.Path); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(end) {
				errs = append(errs, errors.New("ChatGPT 没有启动"))
				break
			}
		}
	}
	return errors.Join(errs...)
}

func (c *windowsDesktopController) running(app string) bool {
	mains, others, _ := c.find()
	defer closeHandles(slices.Concat(mains, others))
	return slices.ContainsFunc(mains, func(p desktopProcess) bool { return p.app == app })
}

// desktopTrusted verifies either a known OpenAI MSIX package entry or an
// Authenticode-signed OpenAI executable (offline, without network revocation).
func desktopTrusted(app string) bool {
	if pfn, ok := strings.CutPrefix(app, `shell:AppsFolder\`); ok {
		family, id, ok := strings.Cut(pfn, "!")
		return ok && id == "App" && slices.Contains(desktopPackages, family)
	}
	return appinstall.SignedByOpenAI(app)
}

// shellOpen opens a program or Start menu entry like a double-click does, but
// returns an error instead of showing one.
func shellOpen(target string) error {
	file, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	// Shell extensions need COM on the calling thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE); err == nil || err == syscall.Errno(windows.S_FALSE) {
		defer windows.CoUninitialize()
	}
	info := struct { // SHELLEXECUTEINFOW
		size, mask                        uint32
		window                            windows.HWND
		verb, file, parameters, directory *uint16
		show                              int32
		instance, idList, class, classKey uintptr
		hotKey                            uint32
		icon, process                     uintptr
	}{mask: seeMaskNoAsync | seeMaskFlagNoUI, file: file, show: windows.SW_SHOWNORMAL}
	info.size = uint32(unsafe.Sizeof(info))
	r, _, err := shellExecuteEx.Call(uintptr(unsafe.Pointer(&info)))
	runtime.KeepAlive(file)
	if r == 0 {
		return err
	}
	return nil
}
