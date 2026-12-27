package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type noInput struct{}

func (noInput) Read([]byte) (int, error) { panic("unexpected input") }

func TestRunByHand(t *testing.T) {
	for _, line := range []string{"", "help", "-h", "enroll", "run", "status", "serve-local -mode bad", "inspect-local extra", "observe-egress -mode session"} {
		var out, diag bytes.Buffer
		if rc := run(strings.Fields(line), noInput{}, &out, &diag); rc != 2 || out.Len() != 0 || diag.String() != "请使用桌面软件\n" {
			t.Fatalf("%q: %d %q", line, rc, diag.String())
		}
	}
}

func TestInspectingWritesNothing(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(root, "home"))
	for _, action := range []string{"inspect-local", "inspect-cloud"} {
		var out, diag bytes.Buffer
		if rc := run([]string{action, "-state-dir", filepath.Join(root, "missing")}, noInput{}, &out, &diag); rc != 0 || !json.Valid(out.Bytes()) {
			t.Fatal(action, rc, diag.String())
		}
	}
	if f, err := os.ReadDir(root); err != nil || len(f) != 0 {
		t.Fatal(f, err)
	}
}

func TestCheckupInspectCloud(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(root, "home"))
	args := []string{"inspect-cloud", "-checkup", "-state-dir", filepath.Join(root, "missing")}
	var out, diag bytes.Buffer
	var state struct{ Result string }
	if rc := run(args, strings.NewReader(`{"deviceId":"d"}`), &out, &diag); rc != 0 || json.Unmarshal(out.Bytes(), &state) != nil || state.Result != "unknown" {
		t.Fatal(rc, diag.String(), out.String())
	}
	if rc := run(args, strings.NewReader("{"), &out, &diag); rc != 2 {
		t.Fatal(rc)
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}
