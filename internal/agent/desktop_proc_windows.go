//go:build windows

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	stillActive            = 259
	appmodelErrorNoPackage = 15700
)

func processAlive(pid int) bool {
	if pid <= 0 || int(uint32(pid)) != pid {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == stillActive
}

// OpenAI ships the desktop app only as this Store package. The suffix is
// derived from the publisher. ChatGPT Classic is a different package whose
// program is also called ChatGPT.exe, but it never reads the Codex login.
var desktopPackages = []string{"OpenAI.Codex_2p2nqsd0c76g0", "OpenAI.CodexBeta_2p2nqsd0c76g0"}

var getPackageFamilyName = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetPackageFamilyName")

// windowsBackends holds handles to ChatGPT-owned helper processes (such as an
// embedded codex.exe backend) that outlived the main ChatGPT.exe process after
// a graceful exit timeout. Keeping their handles prevents PID reuse and stops
// automatic retries from mutating auth.json while an old backend is still alive.
var windowsBackends struct {
	mu      sync.Mutex
	handles map[uint32]windows.Handle
}

func pruneWindowsBackendsLocked() {
	for pid, h := range windowsBackends.handles {
		if r, _ := windows.WaitForSingleObject(h, 0); r == windows.WAIT_OBJECT_0 {
			_ = windows.CloseHandle(h)
			delete(windowsBackends.handles, pid)
		}
	}
}

func hasPendingWindowsBackends() bool {
	windowsBackends.mu.Lock()
	defer windowsBackends.mu.Unlock()
	pruneWindowsBackendsLocked()
	return len(windowsBackends.handles) > 0
}

func retainPendingWindowsBackends(procs []desktopProcess) {
	self := windows.CurrentProcess()
	windowsBackends.mu.Lock()
	defer windowsBackends.mu.Unlock()
	pruneWindowsBackendsLocked()
	if windowsBackends.handles == nil {
		windowsBackends.handles = map[uint32]windows.Handle{}
	}
	for _, p := range procs {
		if r, _ := windows.WaitForSingleObject(p.handle, 0); r == windows.WAIT_OBJECT_0 {
			continue
		}
		if _, exists := windowsBackends.handles[p.pid]; exists {
			continue
		}
		var dup windows.Handle
		if err := windows.DuplicateHandle(self, p.handle, self, &dup, 0, false, windows.DUPLICATE_SAME_ACCESS); err == nil {
			windowsBackends.handles[p.pid] = dup
		}
	}
}

func waitPendingWindowsBackendsUntil(end time.Time) bool {
	for {
		windowsBackends.mu.Lock()
		pruneWindowsBackendsLocked()
		var next windows.Handle
		for _, h := range windowsBackends.handles {
			next = h
			break
		}
		windowsBackends.mu.Unlock()
		if next == 0 {
			return true
		}
		left := time.Until(end)
		if left <= 0 {
			return false
		}
		r, _ := windows.WaitForSingleObject(next, uint32(min(left.Milliseconds(), 100)))
		if r == windows.WAIT_OBJECT_0 {
			continue
		}
		if time.Until(end) <= 0 {
			windowsBackends.mu.Lock()
			pruneWindowsBackendsLocked()
			empty := len(windowsBackends.handles) == 0
			windowsBackends.mu.Unlock()
			return empty
		}
	}
}

func isPlatformDesktopAppRunning() bool {
	if hasPendingWindowsBackends() {
		return true
	}
	list, err := listProcesses()
	if err != nil {
		// Cannot verify that ChatGPT is stopped; fail safe as running.
		return true
	}
	return slices.ContainsFunc(list, func(e windows.ProcessEntry32) bool {
		if !maybeDesktop(&e) {
			return false
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if err != nil {
			return err != windows.ERROR_INVALID_PARAMETER // Already exited.
		}
		defer windows.CloseHandle(h)
		// Never assume that a process which cannot be identified is harmless.
		app, err := desktopApp(h)
		return app != "" || err != nil && processAlive(int(e.ProcessID))
	})
}

func listProcesses() ([]windows.ProcessEntry32, error) {
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)
	var list []windows.ProcessEntry32
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(h, &entry); err == nil; err = windows.Process32Next(h, &entry) {
		list = append(list, entry)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, err
	}
	return list, nil
}

// maybeDesktop preselects processes by name. Those of another login session
// belong to a different user, whose Codex login is not managed here.
func maybeDesktop(e *windows.ProcessEntry32) bool {
	exe := windows.UTF16ToString(e.ExeFile[:])
	if !strings.EqualFold(exe, "chatgpt.exe") && !strings.EqualFold(exe, "codex.exe") {
		return false
	}
	var ours, theirs uint32
	return windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &ours) != nil ||
		windows.ProcessIdToSessionId(e.ProcessID, &theirs) != nil || ours == theirs
}

var currentUserSID = sync.OnceValues(func() (*windows.SID, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return u.User.Sid.Copy()
})

func sameUser(process windows.Handle) (bool, error) {
	ours, err := currentUserSID()
	if err != nil {
		return false, err
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &tok); err != nil {
		return false, err
	}
	defer tok.Close()
	theirs, err := tok.GetTokenUser()
	if err != nil {
		return false, err
	}
	return windows.EqualSid(theirs.User.Sid, ours), nil
}

// desktopApp returns what reopens the desktop app a process belongs to, or ""
// for anything else, like ChatGPT Classic, another user's app, or the Codex CLI.
func desktopApp(process windows.Handle) (string, error) {
	var path [windows.MAX_LONG_PATH]uint16
	n := uint32(len(path))
	if err := windows.QueryFullProcessImageName(process, 0, &path[0], &n); err != nil {
		return "", err
	}
	exe, app := windows.UTF16ToString(path[:n]), ""
	var family [65]uint16 // PACKAGE_FAMILY_NAME_MAX_LENGTH + NUL
	n = uint32(len(family))
	switch r, _, _ := getPackageFamilyName.Call(uintptr(process), uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&family[0]))); r {
	case 0:
		// Reopen through the Start menu entry. The program's own folder is
		// replaced whenever the app updates.
		if name := windows.UTF16ToString(family[:]); slices.Contains(desktopPackages, name) {
			app = `shell:AppsFolder\` + name + "!App"
		}
	case appmodelErrorNoPackage:
		if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "resources", "codex.exe")); err == nil {
			app = exe // Unpacked from the package; signature is verified before control.
		}
	default:
		return "", syscall.Errno(r)
	}
	// A CLI started by the app shares its package identity.
	if app == "" || isCodexCLI(exe) {
		return "", nil
	}
	ok, err := sameUser(process)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return app, nil
}

func isCodexCLI(exe string) bool {
	if strings.HasPrefix(exe, `\\`) {
		return false
	}
	image, err := os.Open(exe)
	if err != nil {
		return false
	}
	defer image.Close()
	return isConsolePE(image)
}
