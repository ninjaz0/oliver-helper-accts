package agent

import "golang.org/x/sys/unix"

const (
	bootClock = unix.CLOCK_BOOTTIME
	rawClock  = bootClock
)
