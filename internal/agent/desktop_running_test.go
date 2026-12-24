package agent

import (
	"context"
	"testing"
)

// These tests share the process cache and must not run in parallel.
func stubDesktopRunning(t *testing.T, probe func() bool) {
	t.Helper()
	original := desktopRunningProbe
	desktopRunningProbe = probe
	invalidateDesktopRunningCache()
	t.Cleanup(func() {
		desktopRunningProbe = original
		invalidateDesktopRunningCache()
	})
}

// ChatGPT may be started a moment before an account is switched. A window that
// reads the state then must not be told what was true three seconds ago.
func TestSnapshotSeesDesktopStartedJustNow(t *testing.T) {
	running, asked := false, 0
	stubDesktopRunning(t, func() bool { asked++; return running })
	c, _ := newTestCore(t)
	read := func() bool {
		t.Helper()
		v, err := c.dispatch(context.Background(), "get_snapshot", nil)
		if err != nil {
			t.Fatal(err)
		}
		return v.(LocalSnapshot).DesktopRunning
	}
	if read() {
		t.Fatal("running before it was started")
	}
	running = true
	if IsDesktopAppRunning() {
		t.Fatal("frequent pushes should go on using the remembered state")
	}
	if !read() {
		t.Fatal("a window was told that ChatGPT is not running right after it was started")
	}
	// Remembering that it runs is safe, so it is not asked for again.
	before := asked
	if !read() || asked != before {
		t.Fatalf("asked %d more times", asked-before)
	}
}

// A window's process query starts first and sees no app. Before it returns,
// another reader sees ChatGPT start and publishes that result.
func TestSnapshotKeepsConcurrentDesktopStart(t *testing.T) {
	c, _ := newTestCore(t)
	first := true
	stubDesktopRunning(t, func() bool {
		if !first {
			return true
		}
		first = false
		if !IsDesktopAppRunning() {
			t.Fatal("concurrent read missed the start")
		}
		return false
	})
	v, err := c.dispatch(context.Background(), "get_snapshot", nil)
	if err != nil {
		t.Fatal(err)
	}
	snap := v.(LocalSnapshot)
	if !snap.DesktopRunning || !snap.AppInfo.DesktopAppRunning || !IsDesktopAppRunning() {
		t.Fatal("late stopped result replaced a newer running result")
	}
}
