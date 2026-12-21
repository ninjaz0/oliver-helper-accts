package agent

import (
	"os"
	"path/filepath"
)

// ReplaceLoginForTest stages a simulated external login between two lease
// scans. Windows cannot remove or replace a file while the scanner reads it.
// The next scan still runs with the normal watcher and ownership checks.
func (d *Daemon) ReplaceLoginForTest(raw []byte, removeMarker bool) (err error) {
	home := d.Writer.PrimaryHome()
	path := filepath.Join(home, "auth.json")
	if err = os.WriteFile(path+".tmp", raw, 0600); err != nil {
		return err
	}
	d.serial(func() {
		if removeMarker {
			if err = os.Remove(filepath.Join(home, managedMarkerFile)); err != nil {
				return
			}
		}
		err = os.Rename(path+".tmp", path)
	})
	return err
}
