package agent

import (
	"context"
	"errors"

	"path/filepath"
	"testing"
)

func releaseFixture(t *testing.T) (*Core, string) {
	t.Helper()
	c, h := newTestCore(t)
	h = resolveHome(h)
	writeTestFile(t, filepath.Join(h, "auth.json"), personalLogin)
	c.life.Baselines[h] = baseline([]byte(personalLogin), nil)
	applyTestGrant(t, c.daemon.Writer, "g", "share")
	c.daemon.state = LocalState{GrantID: "g", AccountID: "account", Mode: "share", Generation: 42}
	return c, h
}

func TestReleaseOnlyAtEnd(t *testing.T) {
	for _, action := range []string{"switch", "offline", "update", "retry", "stop"} {
		t.Run(action, func(t *testing.T) {
			c, h := releaseFixture(t)
			path := filepath.Join(h, "auth.json")
			changed := readTestFile(t, path) + " "
			if action == "update" || action == "retry" {
				changed = "{"
			}
			writeTestFile(t, path, changed)
			var err error
			switch action {
			case "switch":
				err = c.cleanupFor(c.daemon, true, false)
			case "offline":
				err = c.cleanup(c.daemon, false)
			case "update":
				_, err = c.setUpdateLock([]byte(`{"locked":true}`))
			case "retry":
				c.desk.phase, c.desk.retry = "waiting_cleanup", true
				c.resumeDesktop(t.Context())
			case "stop":
				if err := c.cleanup(c.daemon, true); err != nil {
					t.Fatal(err)
				}
				wantFile(t, path, personalLogin)
				kept, _ := filepath.Glob(c.daemon.Writer.homeStashDir(h) + "-previous-*/originals/auth.json.kept-*")
				if len(kept) != 1 {
					t.Fatal("rewritten file discarded")
				}
				wantFile(t, kept[0], changed)
				return
			}
			if len(c.life.Conflicts) == 0 && err == nil {
				t.Fatal("temporary cleanup accepted changed login")
			}
			wantFile(t, path, changed)
		})
	}
}

func TestReleaseRechecksAfterQuit(t *testing.T) {
	c, h := releaseFixture(t)
	path := filepath.Join(h, "auth.json")
	writeTestFile(t, path, "{")
	app := desktopForTest(c)
	c.runCtx, c.ready = t.Context(), true
	app.onQuit = func() {
		c.lifeMu.Lock()
		defer c.lifeMu.Unlock()
		c.life.PendingReturn = &PendingReturn{GrantID: "other", AccountID: "other", Reason: "stop"}
	}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	err := c.cleanup(c.daemon, true)
	if !errors.Is(err, context.Canceled) && len(c.life.Conflicts) == 0 {
		t.Fatal("used verdict from before quit")
	}
	wantFile(t, path, "{")
}
