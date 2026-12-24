//go:build unix

package appinstall

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// enoughSpace returns errSpace if the disk of a folder lacks room.
func enoughSpace(dir string, need int64) error {
	for !exists(dir) && filepath.Dir(dir) != dir {
		dir = filepath.Dir(dir)
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return &os.PathError{Op: "statfs", Path: dir, Err: err}
	}
	if free := int64(fs.Bavail) * int64(fs.Bsize); free < need {
		return errSpace{need - free}
	}
	return nil
}
