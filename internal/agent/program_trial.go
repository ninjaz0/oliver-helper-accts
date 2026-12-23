//go:build trial

package agent

import (
	"os"
	"path/filepath"
)

// A trial build updates itself like the real program, but it is another program:
// its own name, folders and login folder, one-time release keys, and a server on
// this computer. It never touches Oliver ACCTS or the login of ChatGPT.
const (
	DataFolder = "oliver-accts-trial"
	BundleID   = "com.oliver.accts.trial"
	Trial      = true
)

func init() {
	_ = os.Setenv("OLIVER_ACCTS_INSECURE_LOCAL", "1")
	_ = os.Unsetenv("OLIVER_ACCTS_SERVER_URL")
	if dir, err := os.UserConfigDir(); err == nil {
		_ = os.Setenv("CODEX_HOME", filepath.Join(dir, DataFolder, "codex-home"))
	}
}
