package agent

import (
	"golang.org/x/sys/windows"
	"time"
	"unsafe"
)

func staleWindowsProcess(start time.Time) (bool, bool) {
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return true, false
	}
	defer windows.CloseHandle(h)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(h, &e); err == nil; err = windows.Process32Next(h, &e) {
		if !usageExecutable(windows.UTF16ToString(e.ExeFile[:])) {
			continue
		}
		p, x := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if x != nil {
			return true, false
		}
		var created, exit, kernel, user windows.Filetime
		x = windows.GetProcessTimes(p, &created, &exit, &kernel, &user)
		windows.CloseHandle(p)
		if x != nil {
			return true, false
		}
		if !time.Unix(0, created.Nanoseconds()).After(start) {
			return true, true
		}
	}
	if err != windows.ERROR_NO_MORE_FILES {
		return true, false
	}
	return false, true
}
