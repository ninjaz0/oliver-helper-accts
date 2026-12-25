//go:build darwin && cgo

package appinstall

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOfficialProgram(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "rg")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	// Signed by Apple, by nobody in particular, not at all, and not there.
	for _, p := range []string{"/bin/ls", self, script, filepath.Join(t.TempDir(), "none")} {
		if err := officialProgram(t.Context(), p, "bin/codex"); !errors.Is(err, errBroken) {
			t.Error(p, err)
		}
	}
}
