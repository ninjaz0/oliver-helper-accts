//go:build !linux && !darwin && !windows

package main

import "os"

func hideEcho(f *os.File) (func() error, error) {
	info, err := f.Stat()
	if err == nil && info.Mode()&os.ModeCharDevice != 0 {
		return nil, os.ErrInvalid
	}
	return nil, err
}
