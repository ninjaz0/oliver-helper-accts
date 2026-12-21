//go:build windows

package agentusage

import (
	"fmt"
	"os"
	"runtime"
	"syscall"

	"golang.org/x/sys/windows"
)

func openShared(path string, dir bool) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	flags := uint32(windows.FILE_ATTRIBUTE_NORMAL | windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if dir {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	info, err := handleInfo(f)
	if err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != dir {
		f.Close()
		if err == nil {
			err = os.ErrInvalid
		}
		return nil, err
	}
	return f, nil
}

func handleInfo(f *os.File) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info)
	runtime.KeepAlive(f)
	return info, err
}

func OpenReadShared(path string) (*os.File, error) { return openShared(path, false) }

func identity(path string, dir bool) (string, bool, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", false, nil, err
	}
	attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if info.Mode()&os.ModeSymlink != 0 || (ok && attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0) {
		return "", true, info, nil
	}
	f, err := openShared(path, dir)
	if err != nil {
		return "", false, info, err
	}
	defer f.Close()
	h, err := handleInfo(f)
	if err != nil {
		return "", false, info, err
	}
	info, err = f.Stat()
	return fmt.Sprintf("%x:%x:%x", h.VolumeSerialNumber, h.FileIndexHigh, h.FileIndexLow), false, info, err
}
