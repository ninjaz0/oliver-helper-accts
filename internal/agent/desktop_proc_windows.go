//go:build windows

package agent

import (
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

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
