package main

import (
	"debug/pe"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

func TestReleaseCLICompatibility(t *testing.T) {
	if err := run([]string{"-h"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"1.02", "1.2.0-rc..2", "1.2.0-rc-1+prod", "1.2.0"} {
		if e := run([]string{"-check-version", "-version", v}, io.Discard); (e == nil) != update.IsSemVer(v) {
			t.Fatal(v, e)
		}
	}
	t.Chdir(t.TempDir())
	writeFixture(t, "x.exe", windowsPE(t, pe.IMAGE_FILE_MACHINE_AMD64, 2))
	args := []string{"-windows-only", "-win-amd64", "x.exe", "-version", "0.2.0", "-build", "2", "-out", "rel"}
	if e := run(append(args, "stray", "-win-arm64", "missing"), io.Discard); e == nil {
		t.Fatal("ignored trailing arguments")
	}
	if err := os.Mkdir("rel", 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join("rel", update.ManifestFile), []byte(`{"version":"0.2.0-rc..2","build":1}`))
	if e := run(args, io.Discard); e != nil {
		t.Fatal(e)
	}
	if m, e := previous("rel"); e != nil || m.Version != "0.2.0" {
		t.Fatal(m, e)
	}
}
