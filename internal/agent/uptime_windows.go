package agent

import (
	"time"

	"golang.org/x/sys/windows"
)

func computerUptime() time.Duration { return windows.DurationSinceBoot() }

func steadyUptime() time.Duration { return computerUptime() }
