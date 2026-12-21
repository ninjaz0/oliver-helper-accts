//go:build !darwin && !linux && !windows

package agentusage

import "os"

func OpenReadShared(string) (*os.File, error)                  { return nil, os.ErrInvalid }
func identity(string, bool) (string, bool, os.FileInfo, error) { return "", false, nil, os.ErrInvalid }
