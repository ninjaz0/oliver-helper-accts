package server

import (
	"os"
	"syscall"
	"time"
)

// changedAt is when anything about a file changed last. Unlike the modification
// time, nobody can set it back.
func changedAt(fi os.FileInfo) time.Time {
	at := fi.ModTime()
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if c := time.Unix(st.Ctim.Unix()); c.After(at) {
			return c
		}
	}
	return at
}
