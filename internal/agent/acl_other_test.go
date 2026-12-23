//go:build !windows

package agent

import "os"

func isPrivateFilePermOK(_ string, info os.FileInfo) bool { return info.Mode().Perm()&0077 == 0 }
