//go:build windows

package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

func AcquireStateLock(stateDir string) (func(), error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	if err := hardenPrivatePath(stateDir, true); err != nil {
		return nil, err
	}
	return acquireFileLock(filepath.Join(stateDir, "agent.lock"))
}

func acquireFileLock(lockPath string) (func(), error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("打开状态目录锁失败: %w", err)
	}
	h := windows.Handle(f.Fd())
	var ol windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol); err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errors.New("另一个 Agent 实例正在使用当前数据目录")
		}
		return nil, fmt.Errorf("加锁状态目录失败: %w", err)
	}
	return sync.OnceFunc(func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, &ol)
		_ = f.Close()
	}), nil
}
