//go:build !darwin || !cgo

package appinstall

import (
	"path/filepath"
	"testing"
)

func TestVerifyUnavailable(t *testing.T) {
	app := makeApp(t, filepath.Join(t.TempDir(), appName), BundleID)
	if err := verify(t.Context(), app); err == nil {
		t.Fatal("accepted an application without signature checks")
	}
}
