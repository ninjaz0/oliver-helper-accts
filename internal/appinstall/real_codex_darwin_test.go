package appinstall

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newUser is somebody who has just begun to use a Mac. The one of the machine in
// CI has ~/.local/bin in PATH already, so nothing would change there.
func newUser(t *testing.T) {
	t.Helper()
	home, err := os.MkdirTemp("", "new-user-*")
	if err != nil {
		t.Fatal(err)
	}
	// Real home folders are not behind a link, and /var is one.
	if home, err = filepath.EvalSymlinks(home); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/zsh")
	t.Log("the home folder is", home)
}

// pathOfUser is all that a shell reads about the PATH.
func pathOfUser(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, name := range []string{".zshenv", ".zprofile", ".zshrc", ".bash_profile", ".bash_login", ".profile", ".bashrc", ".config/fish/config.fish"} {
		raw, err := os.ReadFile(filepath.Join(home, name))
		fmt.Fprintf(&all, "%s %t\n%s\n", name, err == nil, raw)
	}
	return all.String()
}
