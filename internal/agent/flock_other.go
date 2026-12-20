//go:build !darwin && !linux && !windows

package agent

import "os"

// AcquireStateLock ensures stateDir exists on platforms without POSIX flock.
func AcquireStateLock(stateDir string) (func(), error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	return func() {}, nil
}

func acquireFileLock(string) (func(), error) { return nil, os.ErrInvalid }
