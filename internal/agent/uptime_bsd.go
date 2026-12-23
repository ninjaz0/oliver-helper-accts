//go:build unix && !linux

package agent

import "golang.org/x/sys/unix"

// On macOS this clock goes on while the computer sleeps.
const bootClock = unix.CLOCK_MONOTONIC
