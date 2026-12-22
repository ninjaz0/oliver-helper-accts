//go:build !windows

package agent

import "time"

func staleWindowsProcess(time.Time) (bool, bool) { return true, false }
