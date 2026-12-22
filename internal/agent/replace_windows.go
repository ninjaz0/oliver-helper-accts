//go:build windows

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// x/sys/windows does not currently wrap ReplaceFileW.
var replaceFileW = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW")

const replaceFileIgnoreMergeErrors = 0x2

// replaceFile publishes src as dst. Another program can keep dst open and write
// to it before the next attempt, so check, if any, runs right before each one.
func replaceFile(src, dst string, check func() error) error {
	info, err := os.Lstat(dst)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	move := info == nil
	if !move {
		if info.Mode()&os.ModeSymlink != 0 {
			dst, err = filepath.EvalSymlinks(dst)
			if err != nil {
				return err
			}
			info, err = os.Stat(dst)
			if err != nil {
				return err
			}
		}
		if !info.Mode().IsRegular() {
			return windows.ERROR_ACCESS_DENIED
		}
		// ReplaceFileW preserves the old DACL. Restrict it before private bytes
		// can become visible, including when replacing a pre-existing auth.json.
		if err := hardenPrivatePath(dst, false); err != nil {
			return err
		}
	}
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	for delay := 10 * time.Millisecond; ; {
		err = nil
		if check != nil {
			var locked *os.PathError
			if err = check(); err != nil && !errors.As(err, &locked) {
				return err
			}
		}
		if err == nil && !move {
			ok, _, callErr := replaceFileW.Call(uintptr(unsafe.Pointer(to)), uintptr(unsafe.Pointer(from)), 0, replaceFileIgnoreMergeErrors, 0, 0)
			if ok != 0 {
				return nil
			}
			switch callErr {
			case windows.ERROR_NOT_SUPPORTED, windows.ERROR_INVALID_FUNCTION, windows.ERROR_UNABLE_TO_MOVE_REPLACEMENT, windows.ERROR_FILE_NOT_FOUND:
				move = true
				continue // check again first
			default:
				err = callErr
			}
		}
		if err == nil && move {
			err = windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
			if err == nil {
				return nil
			}
		}
		if delay > 160*time.Millisecond {
			return &os.LinkError{Op: "replace", Old: src, New: dst, Err: err}
		}
		time.Sleep(delay)
		delay *= 2
	}
}
