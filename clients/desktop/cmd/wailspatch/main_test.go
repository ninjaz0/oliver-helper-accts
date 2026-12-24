package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestChangedCopyCompiles(t *testing.T) {
	out := t.TempDir()
	if err := run(out); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(out, "wails", filepath.FromSlash(source)))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	body := s[strings.Index(s, ") processRequest("):]
	if host, header := strings.Index(body, `"wails.localhost"`), strings.Index(body, "webViewRequestHeaderWindowId"); host < 0 || header < host {
		t.Fatal("other sites still get the headers", host, header)
	}
	cmd := exec.Command("go", "build", "-modfile", filepath.Join(out, "go.mod"), "-o", os.DevNull, "../..")
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, msg)
	}
}

func TestPatchNoticesChanges(t *testing.T) {
	if _, err := patch("package application\n"); err == nil {
		t.Fatal("patched something else")
	}
	if _, err := patchSize("package edge\n"); err == nil {
		t.Fatal("patched something else")
	}
}
