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

func fakeAgent(args []string) int {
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

// The login window explains observation. A user who was signed in before this
// version existed gets a notice, once.
func TestEgressNotice(t *testing.T) {
	b, core, _ := newTestBridge(t)
	b.fallback.Dir = t.TempDir()
	pending := func() bool {
		t.Helper()
		s, err := bcall(t, b, "get_desktop_state", "")
		if err != nil {
			t.Fatal(err)
		}
		return s.(desktopState).EgressNotice
	}
	if !pending() {
		t.Fatal("no notice for a user of an earlier version")
	}
	// Windows that are already open look again as soon as somebody is signed
	// in, which is before the login returns. On a new computer the directory
	// does not exist yet.
	b.fallback.Dir = filepath.Join(t.TempDir(), "new")
	core.hook = func(method string) {
		if method == "login" && pending() {
			t.Error("told twice after signing in")
		}
	}
	if _, err := bcall(t, b, "login", `{}`); err != nil || pending() {
		t.Fatal(err)
	}

	core.hook = nil
	b.fallback.Dir = t.TempDir()
	if s, err := bcall(t, b, "ack_egress_notice", ""); err != nil || s.(desktopState).EgressNotice || pending() {
		t.Fatal("comes back after it was read", err)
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
