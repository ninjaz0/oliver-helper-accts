// Package testutil provides fixtures shared across packages.
package testutil

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"testing"
)

// Symlink skips only the link-specific subtest on Windows accounts without
// Developer Mode or the Create symbolic links privilege.
func Symlink(t testing.TB, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		const privilegeNotHeld = syscall.Errno(1314) // ERROR_PRIVILEGE_NOT_HELD
		if runtime.GOOS == "windows" && errors.Is(err, privilegeNotHeld) {
			t.Skipf("cannot create symlink: %v", err)
		}
		t.Fatal(err)
	}
}
