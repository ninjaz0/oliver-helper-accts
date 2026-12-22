package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type forbiddenInput struct{}

func (forbiddenInput) Read([]byte) (int, error) { panic("unexpected input") }
func isolatedIO(out, stderr io.Writer) cliIO {
	return cliIO{forbiddenInput{}, out, stderr, func() (string, error) { panic("unexpected config lookup") }}
}
func TestEarlyExit(t *testing.T) {
	for _, cmd := range commands {
		for _, argv := range [][]string{{cmd.name, "--help"}, {"-h", cmd.name}, {"help", cmd.name}} {
			var out, diag bytes.Buffer
			if rc := runCLI(t.Context(), argv, isolatedIO(&out, &diag)); rc != 0 || diag.Len() != 0 || !strings.Contains(out.String(), cmd.name) {
				t.Fatal(argv, rc, diag.String())
			}
		}
	}
	for _, line := range []string{"", "bogus", "status -misspelled", "restore extra", "enroll -code SECRET", "renew -server bad://", "serve-local -mode bad", "check-update -- garbage"} {
		var diag bytes.Buffer
		if rc := runCLI(t.Context(), strings.Fields(line), isolatedIO(io.Discard, &diag)); rc != 2 || diag.Len() == 0 || strings.Contains(diag.String(), "SECRET") {
			t.Fatal(line, rc, diag.String())
		}
	}
}
func TestVersionAndRootHelp(t *testing.T) {
	for _, arg := range []string{"version", "-h", "--help", "help"} {
		var out bytes.Buffer
		if rc := runCLI(t.Context(), []string{arg}, isolatedIO(&out, io.Discard)); rc != 0 || out.Len() == 0 {
			t.Fatal(arg, rc)
		}
		if arg != "version" {
			for _, cmd := range commands {
				if !strings.Contains(out.String(), cmd.name) {
					t.Fatal(cmd.name)
				}
			}
		}
	}
}
func TestStatusDoesNotCreateDirectories(t *testing.T) {
	root := t.TempDir()
	var out bytes.Buffer
	if rc := runCLI(t.Context(), []string{"status", "-state-dir", filepath.Join(root, "missing"), "-codex-home-path", filepath.Join(root, "home")}, isolatedIO(&out, io.Discard)); rc != 0 || !json.Valid(out.Bytes()) {
		t.Fatal(rc, out.String())
	}
	if f, e := os.ReadDir(root); e != nil || len(f) > 0 {
		t.Fatal(f, e)
	}
}

type shortOutput struct{}

func (shortOutput) Write([]byte) (int, error) { return 0, nil }
func TestOutputFailure(t *testing.T) {
	var diag bytes.Buffer
	if rc := runCLI(t.Context(), []string{"status", "-state-dir", t.TempDir()}, isolatedIO(shortOutput{}, &diag)); rc != 1 || diag.Len() == 0 {
		t.Fatal(rc, diag.String())
	}
}
func TestUpdateInputErrors(t *testing.T) {
	for _, raw := range []string{"", "null", "[]", "{", "{}{}"} {
		var out, diag bytes.Buffer
		s := isolatedIO(&out, &diag)
		s.in = strings.NewReader(raw)
		if rc := runCLI(t.Context(), []string{"check-update", "-state-dir", t.TempDir()}, s); rc != 1 || out.Len() > 0 || diag.Len() == 0 {
			t.Fatal(rc, out.String(), diag.String())
		}
	}
}
func TestCancelEnrollmentBeforeLock(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	defer r.Close()
	root := t.TempDir()
	s := isolatedIO(io.Discard, io.Discard)
	s.in = r
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runCLI(ctx, []string{"enroll", "-server", "https://example.invalid", "-state-dir", root}, s)
	}()
	if _, err := io.WriteString(w, "partial"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case rc := <-done:
		if rc != 1 {
			t.Fatal(rc)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked reading code")
	}
	if files, e := os.ReadDir(root); e != nil || len(files) > 0 {
		t.Fatal(files, e)
	}
}
