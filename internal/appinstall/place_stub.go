//go:build !darwin && !linux

package appinstall

import (
	"errors"
	"os"
)

func ownedBy(os.FileInfo, int) bool        { return false }
func freeBytes(string) (int64, error)      { return 0, errors.ErrUnsupported }
func renameExclusive(string, string) error { return errors.ErrUnsupported }
