package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// The test binary stands in for accts-agent.
func TestMain(m *testing.M) {
	if dir := os.Getenv(fakeDir); dir != "" {
		os.Exit(runFake(dir)) // see installer_test.go
	}
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		os.Exit(fakeAgent(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeSession is the process of a session, only on macOS.
var fakeSession = func(string) int { return 2 }

func fakeAgent(args []string) int {
	if len(args) == 5 && args[0] == "serve-local" {
		return fakeSession(args[4])
	}
	if len(args) != 3 || args[0] != "observe-egress" || args[1] != "-state-dir" {
		return 2
	}
	note := func(text string) {
		f, err := os.OpenFile(filepath.Join(args[2], "notes"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			panic(err)
		}
		defer f.Close()
		_, _ = f.WriteString(text)
	}
	note("+")
	if _, err := os.Stat(filepath.Join(args[2], "broken")); err == nil {
		panic("observer is broken")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	note("-")
	return 0
}

func testAgent(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// waitNotes waits for the starts (+) and orderly ends (-) of the stand-in.
func waitNotes(t *testing.T, dir, want string) {
	t.Helper()
	for until := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		got, _ := os.ReadFile(filepath.Join(dir, "notes"))
		if string(got) == want {
			return
		}
		if time.Now().After(until) || len(got) > len(want) {
			t.Fatalf("helper runs %q, want %q", got, want)
		}
	}
}

func TestEgressHelper(t *testing.T) {
	exe, dir, now := testAgent(t), t.TempDir(), time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var e egressHelper
	follow := func(want bool, now time.Time) {
		for range 3 {
			e.follow(want, exe, dir, now)
		}
	}
	follow(false, now)
	e.wait(ctx)
	waitNotes(t, dir, "")
	follow(true, now)
	waitNotes(t, dir, "+")
	follow(false, now)
	e.wait(ctx)
	waitNotes(t, dir, "+-")
	follow(true, now) // it was told to stop, so there is nothing to wait for
	waitNotes(t, dir, "+-+")
	follow(false, now)
	e.wait(ctx)
	waitNotes(t, dir, "+-+-")
	if list, err := agent.PendingCrashes(dir); err != nil || len(list) != 0 {
		t.Fatal("orderly end reported", list, err)
	}

	// A helper that fails is reported and not started over and over.
	if err := os.WriteFile(filepath.Join(dir, "broken"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	follow(true, now)
	e.wait(ctx)
	waitNotes(t, dir, "+-+-+")
	follow(true, now)
	follow(true, now.Add(egressHelperRetry-time.Second))
	if list, err := agent.PendingCrashes(dir); err != nil || len(list) != 1 || list[0].Kind != "helper" {
		t.Fatal("failure not reported", list, err)
	}
	if err := os.Remove(filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}
	follow(true, now.Add(egressHelperRetry))
	waitNotes(t, dir, "+-+-++")
	follow(false, now)
	e.wait(ctx)

	var missing egressHelper
	missing.follow(true, filepath.Join(dir, "missing"), dir, now)
	if missing.done != nil || !missing.retry.After(now) {
		t.Fatal("missing helper")
	}
}
