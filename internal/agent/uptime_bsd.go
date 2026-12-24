//go:build unix && !linux && !darwin

package agent

import "golang.org/x/sys/unix"

const (
	bootClock = unix.CLOCK_MONOTONIC
	rawClock  = bootClock
)
