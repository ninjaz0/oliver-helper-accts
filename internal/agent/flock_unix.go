//go:build darwin || linux

package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// AcquireStateLock acquires an exclusive non-blocking advisory lock on <stateDir>/agent.lock
// so `accts-agent run` and `accts-agent serve-local` cannot race against the same state directory.
func AcquireStateLock(stateDir string) (func(), error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	_ = os.Chmod(stateDir, 0700)

	return acquireFileLock(filepath.Join(stateDir, "agent.lock"))
}

func acquireFileLock(lockPath string) (func(), error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("打开状态目录锁失败: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, errors.New("另一个 Agent 实例正在使用当前数据目录")
		}
		return nil, fmt.Errorf("加锁状态目录失败: %w", err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}
