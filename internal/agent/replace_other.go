//go:build !windows

package agent

import "os"

// replaceFile publishes src as dst. check, if any, runs right before that.
func replaceFile(src, dst string, check func() error) error {
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	return os.Rename(src, dst)
}

// deleteFile removes path if check, which may be nil, still agrees.
func deleteFile(path string, check func() error) error {
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

func readShared(path string) ([]byte, error) { return os.ReadFile(path) }

// copyAccess lets the same people read and write to as from.
func copyAccess(from, to string) error {
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	return os.Chmod(to, info.Mode().Perm())
}

func renameFile(src, dst string) error { return os.Rename(src, dst) }

// fileInUse: elsewhere nobody can keep others from reading.
func fileInUse(error) bool { return false }
