//go:build darwin || linux

package agentusage

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func OpenReadShared(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	got, err := f.Stat()
	if err != nil || !os.SameFile(info, got) {
		f.Close()
		return nil, os.ErrInvalid
	}
	return f, nil
}

func identity(path string, dir bool) (string, bool, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", false, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", true, info, nil
	}
	if info.IsDir() != dir || (!dir && !info.Mode().IsRegular()) {
		return "", false, info, os.ErrInvalid
	}
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), false, info, nil
}
