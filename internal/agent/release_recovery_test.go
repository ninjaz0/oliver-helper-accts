package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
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

// A pause and a check of the usage end the confirmation of a grant that goes
// on. Only the end of the grant itself lets go of files that were changed.
func TestReleaseOnlyAtTheEndOfTheGrant(t *testing.T) {
	for _, verifying := range []bool{true, false} {
		c, h := releaseFixture(t)
		path := filepath.Join(h, "auth.json")
		changed := readTestFile(t, path) + " "
		writeTestFile(t, path, changed)
		now := c.clock()
		a := &confirmation{grantID: "g", mode: "share", sent: sentAt{wall: now.wall.Add(-10 * time.Second), mono: now.mono.Add(-10 * time.Second)}, serverTime: now.wall}
		a.serverEndsAt = now.wall.Add(10 * time.Second)
		if verifying {
			a.verifyBy = a.serverEndsAt
		}
		c.lifeMu.Lock()
		c.confirm = a
		if err := c.cleanupExpired(c.daemon, a, now); err != nil {
			t.Fatal(err)
		}
		conflicts := len(c.life.Conflicts)
		c.lifeMu.Unlock()
		if (conflicts != 0) != verifying {
			t.Fatal(verifying, "conflicts", conflicts)
		}
		if verifying {
			wantFile(t, path, changed)
		} else {
			wantFile(t, path, personalLogin)
		}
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

func TestReleaseBrokenMarkerChecksBackup(t *testing.T) {
	for _, marker := range []string{"{", "{}", "null", ""} {
		t.Run(marker, func(t *testing.T) {
			c, h := releaseFixture(t)
			path := filepath.Join(h, managedMarkerFile)
			if marker == "" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTestFile(t, path, marker)
			}
			wrong := `{"OPENAI_API_KEY":"unrelated"}`
			stash := c.daemon.Writer.homeStashDir(h)
			writeTestFile(t, filepath.Join(stash, "auth.json.bak"), wrong)
			c.queueReturn(c.daemon.state, "stop")
			c.life.PendingReturn.ReceiptStatus = "revoked"
			if err := c.cleanup(c.daemon, true); err != nil || len(c.life.Conflicts) > 0 {
				t.Fatal("stuck", err, c.life.Conflicts)
			}
			wantAbsent(t, filepath.Join(h, "auth.json"))
			kept, _ := filepath.Glob(stash + "-previous-*/originals/auth.json.bak")
			if len(kept) != 1 {
				t.Fatal("backup not preserved")
			}
			wantFile(t, kept[0], wrong)
		})
	}
}

func TestReleaseOpenSave(t *testing.T) {
	c, h := releaseFixture(t)
	path := filepath.Join(h, "auth.json")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.WriteString("{"); err != nil {
		t.Fatal(err)
	}
	if err = c.cleanup(c.daemon, true); err != nil {
		t.Fatal(err)
	}
	// The original writer finishes after the grace period.
	if _, err = f.WriteString(personalLogin[1:] + " "); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if len(c.life.Conflicts) != 0 { // Windows may deny replacement while open.
		wantFile(t, path, personalLogin+" ")
		if err = c.cleanup(c.daemon, true); err != nil || len(c.life.Conflicts) != 0 {
			t.Fatal(err, c.life.Conflicts)
		}
		wantFile(t, path, personalLogin+" ")
		return
	}
	wantFile(t, path, personalLogin)
	kept, _ := filepath.Glob(c.daemon.Writer.homeStashDir(h) + "-previous-*/originals/auth.json.kept-*")
	if len(kept) != 1 {
		t.Fatal("missing concurrent save")
	}
	wantFile(t, kept[0], personalLogin+" ")
}

func TestReleaseResumesConfig(t *testing.T) {
	c, h := releaseFixture(t)
	path := filepath.Join(h, "auth.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(h, "config.toml")
	c.daemon.Writer.beforeWrite = func(p string) error {
		if p == cfg {
			return errors.New("interrupted")
		}
		return nil
	}
	c.queueReturn(c.daemon.state, "stop")
	c.life.PendingReturn.ReceiptStatus = "revoked"
	if err := c.cleanup(c.daemon, true); err != nil || len(c.life.Conflicts) == 0 {
		t.Fatal("missed interruption", err)
	}
	wantFile(t, path, personalLogin)
	c.daemon.Writer.beforeWrite = nil
	if err := c.cleanup(c.daemon, true); err != nil || len(c.life.Conflicts) != 0 {
		t.Fatal(err, c.life.Conflicts)
	}
	wantAbsent(t, cfg)
}

func TestReleaseWhileDesktopReopens(t *testing.T) {
	c, h := releaseFixture(t)
	path := filepath.Join(h, "auth.json")
	writeTestFile(t, path, "{")
	// The app has reopened by the time the grace period ends.
	c.DesktopRunning = func() bool { return true }
	if _, err := c.releaseHome(h, c.daemon, c.daemon.state, false); err == nil {
		t.Fatal("changed a login in use")
	}
	wantFile(t, path, "{")
}

// The app declined a non-interrupting cleanup after loss of contact. A usage
// check expires during that wait, while the person changes the login.
func TestReleaseDeferredVerificationKeepsChangedLogin(t *testing.T) {
	c, h := managedShare(t, "")
	app := desktopForTest(c)
	app.cannotAsk = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.runCtx, c.ready = ctx, true
	now := c.clock()
	c.confirm = &confirmation{grantID: "g", mode: "share", sent: now, serverTime: now.wall, serverEndsAt: now.wall.Add(time.Minute), verifyBy: now.wall.Add(time.Minute)}
	c.lifeMu.Lock()
	err := c.cleanup(c.daemon, false)
	c.lifeMu.Unlock()
	if err != nil || c.desk.phase != "waiting_cleanup" || c.desk.waitConfirm == nil {
		t.Fatal("did not defer cleanup", err, c.desk.phase)
	}
	path := filepath.Join(h, "auth.json")
	changed := readTestFile(t, path) + " "
	writeTestFile(t, path, changed)
	c.Now = func() time.Time { return now.wall.Add(2 * time.Minute) }
	c.Steady = c.Now
	done := make(chan struct{})
	go func() { c.deadlineLoop(ctx); close(done) }()
	lifeWait(t, func() bool {
		c.lifeMu.Lock()
		defer c.lifeMu.Unlock()
		return c.desk.waitConfirm == nil && c.desk.phase != "cleanup"
	})
	cancel()
	<-done
	if c.life.TargetGrant == nil || len(c.life.Conflicts) == 0 {
		t.Fatal("a verification deadline ended hosting or accepted an edited file")
	}
	wantFile(t, path, changed)
}

// The computer slept through both deadlines. The earlier one was the actual
// term, so the later verification deadline cannot turn it into a pause.
func TestReleaseTermBeforeVerificationDuringSleep(t *testing.T) {
	c, h := releaseFixture(t)
	path := filepath.Join(h, "auth.json")
	writeTestFile(t, path, readTestFile(t, path)+" ")
	sent := c.clock()
	a := &confirmation{grantID: "g", mode: "share", sent: sent, serverTime: sent.wall, serverEndsAt: sent.wall.Add(time.Second), verifyBy: sent.wall.Add(time.Minute)}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if err := c.cleanupExpired(c.daemon, a, sentAt{wall: sent.wall.Add(time.Hour), mono: sent.mono}); err != nil || len(c.life.Conflicts) > 0 {
		t.Fatal("held on to an expired grant", err)
	}
	wantFile(t, path, personalLogin)
}
