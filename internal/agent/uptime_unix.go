//go:build unix

package agent

import (
	"time"

	"golang.org/x/sys/unix"
)

// computerUptime also counts the time asleep. It starts over with the computer.
func computerUptime() time.Duration {
	var ts unix.Timespec
	if unix.ClockGettime(bootClock, &ts) != nil {
		return 0
	}
	return time.Duration(ts.Nano())
}
