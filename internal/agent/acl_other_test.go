//go:build !windows

package agent

import "os"

// accessOf names who may do what with a file.
func accessOf(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return err.Error()
	}
	return info.Mode().String()
}

// widen lets others read a file.
func widen(path string) error { return os.Chmod(path, 0644) }

func isPrivateFilePermOK(_ string, info os.FileInfo) bool { return info.Mode().Perm()&0077 == 0 }
