//go:build darwin && cgo

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestServiceStatusBeforeFirstRegistration(t *testing.T) {
	app := t.TempDir()
	plist := "com.oliver.accts.agent.plist"
	job, err := os.ReadFile(filepath.Join("build/darwin", plist))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(app, "Contents/Library/LaunchAgents", plist)
	helper := filepath.Join(app, "Contents/Helpers/accts-agent")
	for _, file := range []string{path, helper} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, job, 0600); err != nil {
		t.Fatal(err)
	}
	if serviceStatus(app, 3) != "notFound" {
		t.Fatal("missing helper must block registration")
	}
	if err := os.WriteFile(helper, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	for status, want := range []string{"notRegistered", "enabled", "requiresApproval", "unconfirmed"} {
		if got := serviceStatus(app, status); got != want {
			t.Errorf("status %d: %q, want %q", status, got, want)
		}
	}
	if err := os.WriteFile(path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if serviceStatus(app, 3) != "notFound" {
		t.Fatal("broken plist must block registration")
	}
}
