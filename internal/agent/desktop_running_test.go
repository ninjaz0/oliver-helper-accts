package agent

import (
	"context"
	"testing"
	"time"
)

// ChatGPT may be started a moment before an account is switched. A window that
// reads the state then must not be told what was true three seconds ago.
func TestSnapshotSeesDesktopStartedJustNow(t *testing.T) {
	probe, running, asked := desktopRunningProbe, false, 0
	desktopRunningProbe = func() bool { asked++; return running }
	expire := func() {
		desktopRunningCache.Lock()
		desktopRunningCache.expires = time.Time{}
		desktopRunningCache.Unlock()
	}
	expire()
	t.Cleanup(func() { desktopRunningProbe = probe; expire() })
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
