//go:build unix && (!darwin || !cgo)

package agent

import (
	"context"
	"runtime"
	"time"
)

func isPlatformDesktopAppRunning() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return newHiddenCommand(ctx, "/usr/bin/pgrep", "-x", "ChatGPT|Codex").Run() == nil
}
