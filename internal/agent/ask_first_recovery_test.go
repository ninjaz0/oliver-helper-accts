package agent

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// The last heartbeat may have shortened the term since the last delivery.
// Only the ticket still knows that deadline after the helper exits.
func TestUpdatePreservesKnownCutoff(t *testing.T) {
	old := Build
	Build = "702"
	t.Cleanup(func() { Build = old })
	for _, intent := range []string{"auto", "session"} {
		t.Run(intent, func(t *testing.T) {
			c, h := managedShare(t, "model = 'mine'\n")
			configureLife(t, c, "http://127.0.0.1:1")
			c.life.Intent = intent
			c.life.TargetGrant = &TargetGrant{c.cfg.ServerURL, "ten", "dev", "g", "share"}
			saveFixture(t, c.daemon.stateFilePath(), c.daemon.state)
			saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), c.life)
			app := desktopForTest(c)
			app.cannotAsk = true
			c.runCtx = t.Context()
			now := c.clock()
			cutoff := now.wall.Add(time.Minute)
			c.confirm = &confirmation{grantID: "g", mode: "share", sent: now, deadlineWall: cutoff, deadlineMono: now.mono.Add(time.Minute), serverTime: now.wall, serverEndsAt: cutoff, verifyBy: cutoff}
			c.uptime = func() time.Duration { return time.Hour }
			ticket := c.ticketLocked(UpdateRecord{FromBuild: 701, Build: 702})
			c.uptime = func() time.Duration { return time.Hour + 2*time.Minute }
			defer c.locks.release()
			if err := c.initializeLocal(&ticket); err != nil {
				t.Fatal(err)
			}
			if c.asking != nil || c.desk.phase == "waiting_cleanup" || app.running.Load() {
				t.Fatalf("known cutoff deferred: asking=%t phase=%s", c.asking != nil, c.desk.phase)
			}
			wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
			wantFile(t, filepath.Join(h, "config.toml"), "model = 'mine'\n")
		})
	}
}

// The account list can still show an active subscription after a usage
// verification deadline. It cannot withdraw a mandatory cleanup.
func TestRequiredRestoreSurvivesActiveList(t *testing.T) {
	for _, restart := range []bool{false, true} {
		c, h := managedShare(t, "")
		app := desktopForTest(c)
		app.refuse = true
		c.runCtx = t.Context()
		c.life.Intent = "auto"
		configureLife(t, c, "http://127.0.0.1:1")
		c.life.TargetGrant = &TargetGrant{c.cfg.ServerURL, "ten", "dev", "g", "share"}
		saveFixture(t, c.daemon.stateFilePath(), c.daemon.state)
		c.lifeMu.Lock()
		err := c.cleanupFor(c.daemon, true, false)
		c.lifeMu.Unlock()
		if err != nil || c.desk.phase != "waiting_cleanup" {
			t.Fatal(err, c.desk.phase)
		}
		if restart {
			c.desk.phase = ""
			defer c.locks.release()
			if err := c.initializeLocal(nil); err != nil {
				t.Fatal(err)
			}
		}
		c.cloudGrants = []store.DeviceGrantView{{ID: "g", Status: "active"}}
		read := grantRead{answer: grantsListed, gen: c.identityGen, seq: c.appliedStateRefreshSeq}
		if c.keepWaitingLogin(t.Context(), read) || c.asking != nil || c.life.Op == nil {
			c.stopDaemonLocked()
			t.Errorf("required cleanup discarded, restart=%v", restart)
			continue
		}
		app.running.Store(false)
		c.lifeMu.Lock()
		err = c.cleanupFor(c.daemon, true, false)
		c.lifeMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
	}
}

func TestColdCheckCannotRestartWithoutConfirmation(t *testing.T) {
	c, h := managedShare(t, "")
	configureLife(t, c, "http://127.0.0.1:1")
	c.life.Intent = "auto"
	c.life.TargetGrant = &TargetGrant{c.cfg.ServerURL, "ten", "dev", "g", "share"}
	saveFixture(t, c.daemon.stateFilePath(), c.daemon.state)
	saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), c.life)
	if err := c.initializeLocal(nil); err != nil || c.asking == nil {
		t.Fatal("first check", err)
	}
	c.locks.release()
	next, err := NewCore(c.stateDir, []string{h})
	if err != nil {
		t.Fatal(err)
	}
	next.DesktopRunning = func() bool { return false }
	defer next.locks.release()
	if err := next.initializeLocal(nil); err != nil {
		t.Fatal(err)
	}
	if next.asking != nil {
		t.Fatal("a restart granted another full interval")
	}
	wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
}

func TestCheckUsesOneAwakeInterval(t *testing.T) {
	for _, sleep := range []time.Duration{0, time.Hour} {
		c, _ := managedShare(t, "")
		if !c.askFirstLocked(c.daemon, nil) {
			t.Fatal("no check")
		}
		now := c.asking.seen
		for i := 1; i <= 4; i++ {
			now.wall = now.wall.Add(2500*time.Millisecond + sleep)
			now.mono = now.mono.Add(2500 * time.Millisecond)
			if ended := c.askedEnoughLocked(now); ended != (i == 4) {
				t.Errorf("sleep=%v after %v awake: ended=%v", sleep, time.Duration(i)*2500*time.Millisecond, ended)
				break
			}
		}
	}
}
