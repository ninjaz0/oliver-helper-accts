package main

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func lockRelease(out string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(out, ".publish.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &windows.Overlapped{}); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
