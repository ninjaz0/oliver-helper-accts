//go:build darwin || linux

package main

import (
	"golang.org/x/sys/unix"
	"os"
)

func hideEcho(f *os.File) (func() error, error) {
	fd := int(f.Fd())
	initial, err := unix.IoctlGetTermios(fd, getTerm)
	if err == unix.ENOTTY {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	next := *initial
	next.Lflag &^= unix.ECHO | unix.ECHONL
	if err = unix.IoctlSetTermios(fd, setTerm, &next); err != nil {
		return nil, err
	}
	return func() error { return unix.IoctlSetTermios(fd, setTerm, initial) }, nil
}
