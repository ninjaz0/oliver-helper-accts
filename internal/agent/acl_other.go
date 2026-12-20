//go:build !windows

package agent

import "os"

func hardenPrivatePath(path string, isDir bool) error {
	if isDir {
		return os.Chmod(path, 0700)
	}
	return os.Chmod(path, 0600)
}

func isPrivateFilePermOK(_ string, info os.FileInfo) bool {
	return info.Mode().Perm()&0077 == 0
}

func privateIdentityOK(f *os.File, info os.FileInfo) bool {
	return isPrivateFilePermOK(f.Name(), info)
}
