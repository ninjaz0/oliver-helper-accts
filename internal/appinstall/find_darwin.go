//go:build darwin

package appinstall

import (
	"os"

	"golang.org/x/sys/unix"
)

func find() Found {
	home, _ := os.UserHomeDir()
	return findBundle(macPlaces(home), systemBundles(), func(app string) bool {
		return !inTrash(app) && !ours(app) && !readOnly(app)
	})
}

// readOnly is true for a mounted disk image. ChatGPT opened from there is not
// installed.
func readOnly(app string) bool {
	var fs unix.Statfs_t
	return unix.Statfs(app, &fs) == nil && fs.Flags&unix.MNT_RDONLY != 0
}
