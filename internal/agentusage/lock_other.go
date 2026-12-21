//go:build !darwin && !linux && !windows

package agentusage

import "os"

func harden(string, bool) error { return os.ErrInvalid }
func tryLock(*os.File) error    { return os.ErrInvalid }
