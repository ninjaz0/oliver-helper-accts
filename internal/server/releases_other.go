//go:build !linux

package server

import (
	"os"
	"time"
)

// changedAt is only exact on Linux, where the server runs in production.
func changedAt(fi os.FileInfo) time.Time { return fi.ModTime() }
