//go:build windows

package agent

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// replaceFile publishes src as dst with one rename, so whoever reads finds the
// old file or the new one, also after a power failure. The new file brings its
// own permissions along. Another program can keep dst open and write to it
// before the next attempt, so check, if any, runs right before each one, and the
// attempts end soon.
func replaceFile(src, dst string, check func() error) error {
	info, err := os.Lstat(dst)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if info != nil {
		if info.Mode()&os.ModeSymlink != 0 {
			if check != nil {
				return errors.New(changedLogin)
			}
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
	}
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		err = nil
		if check != nil {
			var locked *os.PathError
			if err = check(); err != nil && !errors.As(err, &locked) {
				return err
			}
		}
		if err == nil {
			if err = moveOverChecked(src, dst, check); err == nil {
				return nil
			}
		}
		if delay > 160*time.Millisecond {
			return &os.LinkError{Op: "replace", Old: src, New: dst, Err: err}
		}
		time.Sleep(delay)
	}
}

// deleteFile removes path if check, which may be nil, still agrees. A virus
// scanner or a reader that does not share the file may be in the way for a moment.
// Somebody can sign in while this waits, so it asks check before every attempt.
func deleteFile(path string, check func() error) error {
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		var err error
		if check != nil {
			err = check()
			if err != nil && !fileInUse(err) {
				return err
			}
		}
		if err == nil {
			err = os.Remove(path)
		}
		if err == nil || !fileInUse(err) || delay > 160*time.Millisecond {
			return err
		}
		time.Sleep(delay)
	}
}

// moveOver renames src to dst, also if somebody reads dst and shares it, like
// ChatGPT does. ReplaceFileW is no choice: it first moves the old file away, so
// for a moment, and after some of its errors for good, there is no dst.
func moveOver(src, dst string) error {
	return moveOverChecked(src, dst, nil)
}

func moveOverChecked(src, dst string, check func() error) error {
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	name, err := windows.UTF16FromString(dst)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(from, windows.DELETE|windows.SYNCHRONIZE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	type renameInfo struct { // FILE_RENAME_INFO
		flags  uint32
		root   windows.Handle
		length uint32 // of the name, in bytes, without the zero at its end
		name   [1]uint16
	}
	size := unsafe.Offsetof(renameInfo{}.name) + uintptr(2*len(name))
	buf := make([]uint64, (max(size, unsafe.Sizeof(renameInfo{}))+7)/8)
	info := (*renameInfo)(unsafe.Pointer(&buf[0]))
	info.flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	info.length = uint32(2 * (len(name) - 1))
	copy(unsafe.Slice(&info.name[0], len(name)), name)
	err = windows.SetFileInformationByHandle(h, windows.FileRenameInfoEx, (*byte)(unsafe.Pointer(&buf[0])), uint32(8*len(buf)))
	windows.CloseHandle(h)
	switch err {
	case windows.ERROR_INVALID_PARAMETER, windows.ERROR_INVALID_FUNCTION, windows.ERROR_NOT_SUPPORTED:
		// Only NTFS can do that.
		return moveFallback(from, &name[0], check)
	}
	return err
}

// The unsupported first rename may have taken long enough for a login.
func moveFallback(from, to *uint16, check func() error) error {
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// readShared lets others replace the file meanwhile, and does not mind that
// moveOver still has it open.
func readShared(path string) ([]byte, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	// An exclusive handle can block the very first read, before replaceFile
	// gets a chance to retry. Reopen the path so a late save is observed.
	var h windows.Handle
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		h, err = windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err == nil {
			break
		}
		if !fileInUse(err) || delay > 160*time.Millisecond {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
		time.Sleep(delay)
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	return io.ReadAll(f)
}

// copyAccess lets the same people read and write to as from.
func copyAccess(from, to string) error {
	sd, err := windows.GetNamedSecurityInfo(from, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	flags := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
	if control&windows.SE_DACL_PROTECTED != 0 {
		flags = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	return windows.SetNamedSecurityInfo(to, windows.SE_FILE_OBJECT, flags, nil, nil, acl, nil)
}

// renameFile puts src in the place of dst. The file system does that at once.
// Only we write the records of an update, so there is nothing to compare and it
// can wait longer than replaceFile.
// Somebody who has dst open, or a virus scanner, may be in the way for a moment.
func renameFile(src, dst string) error {
	for until := time.Now().Add(updateFilePatience); ; time.Sleep(10 * time.Millisecond) {
		err := moveOver(src, dst)
		if err == nil {
			return nil
		}
		if !fileInUse(err) || time.Now().After(until) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
		}
	}
}

// fileInUse reports that somebody else has the file open without sharing it, or
// that it is just being replaced.
func fileInUse(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_DELETE_PENDING)
}
