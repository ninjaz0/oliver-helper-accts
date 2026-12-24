package agent

import "golang.org/x/sys/unix"

// On macOS this clock goes on while the computer sleeps.
const bootClock = unix.CLOCK_MONOTONIC

// This one does as well, and nothing ever adjusts it. The tickets of updates
// have to go by the other one, because the version before wrote them so.
const rawClock = unix.CLOCK_MONOTONIC_RAW
