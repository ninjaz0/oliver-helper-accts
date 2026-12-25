package agent

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func computerUptime() time.Duration { return windows.DurationSinceBoot() }

var queryUnbiasedInterruptTime = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryUnbiasedInterruptTime")

// awakeUptime does not count sleep and hibernation. In modern standby it may go
// on although Windows has suspended this program.
func awakeUptime() time.Duration {
	var t uint64 // in steps of 100 ns
	if ok, _, _ := queryUnbiasedInterruptTime.Call(uintptr(unsafe.Pointer(&t))); ok == 0 {
		return 0
	}
	return time.Duration(t) * 100
}

func steadyUptime() time.Duration { return computerUptime() }
