//go:build windows

package agent

import (
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func signalTerm(pid int) error { return signalKill(pid) }

func signalKill(pid int) error {
	if pid <= 0 || int(uint32(pid)) != pid {
		return windows.ERROR_INVALID_PARAMETER
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err == windows.ERROR_INVALID_PARAMETER {
		return nil // Already exited.
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	err = windows.TerminateProcess(h, 1)
	// TerminateProcess returns ACCESS_DENIED for a process that just exited.
	if err == windows.ERROR_ACCESS_DENIED {
		var code uint32
		if windows.GetExitCodeProcess(h, &code) == nil && code != stillActive {
			return nil
		}
	}
	return err
}

const stillActive = 259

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

func isPlatformDesktopAppRunning() bool {
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(h, &entry); err == nil; err = windows.Process32Next(h, &entry) {
		exe := windows.UTF16ToString(entry.ExeFile[:])
		if strings.EqualFold(exe, "chatgpt.exe") || (strings.EqualFold(exe, "codex.exe") && !isCodexCLI(entry.ProcessID)) {
			return true
		}
	}
	return false
}

func isCodexCLI(pid uint32) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var path [32768]uint16
	n := uint32(len(path))
	if windows.QueryFullProcessImageName(h, 0, &path[0], &n) != nil {
		return false
	}
	name := windows.UTF16ToString(path[:n])
	if strings.HasPrefix(name, `\\`) {
		return false
	}
	image, err := os.Open(name)
	if err != nil {
		return false
	}
	defer image.Close()
	return isConsolePE(image)
}
