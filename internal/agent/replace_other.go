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
