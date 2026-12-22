//go:build unix

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockRelease(out string) (*os.File, error) {
	dir, err := os.Open(out)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}
