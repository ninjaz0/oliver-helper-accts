//go:build !windows

package agent

import "os"

func hardenPrivatePath(path string, isDir bool) error {
	if isDir {
		return os.Chmod(path, 0700)
	}
	return os.Chmod(path, 0600)
}
