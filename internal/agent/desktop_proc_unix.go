//go:build unix

package agent

import (
	"context"
	"errors"
	"runtime"
	"syscall"
	"time"
)

func signalTerm(pid int) error {
	err := syscall.Kill(pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func signalKill(pid int) error {
	err := syscall.Kill(pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func isPlatformDesktopAppRunning() bool {
	if runtime.GOOS != "darwin" {
		return false
	}

	for _, proc := range []string{"ChatGPT", "Codex"} {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		err := newHiddenCommand(ctx, "pgrep", "-x", proc).Run()
		cancel()
		if err == nil {
			return true
		}
	}
	return false
}
