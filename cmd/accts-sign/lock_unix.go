//go:build unix

package main

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// lockFile waits until nobody else changes the file. The lock is on the file
// itself and leaves nothing behind. As every change replaces the file, the one
// that was locked may be gone by then. Then it starts over with the new one.
func lockFile(name string) (unlock func(), err error) {
	for {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
			f.Close()
			return nil, err
		}
		locked, err := f.Stat()
		current, e := os.Stat(name)
		if err == nil && e == nil && os.SameFile(locked, current) {
			return func() { f.Close() }, nil
		}
		f.Close()
		time.Sleep(time.Millisecond)
	}
}
