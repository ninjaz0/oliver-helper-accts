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

// The time for an answer begins again after sleep, but not without end. A program
// that was held up while the computer was awake gets no other time.
func TestTimeToAskAfterSleep(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sleep, awake time.Duration // of each step
		monoSleeps   bool
		steps        int
		// up is how much of a step the clock without sleep counts.
		up time.Duration
	}{
		{name: "awake", awake: 100 * time.Millisecond, steps: 100},
		{name: "held up", awake: 2500 * time.Millisecond, steps: 4},
		{name: "short wakes", sleep: time.Hour, awake: 2500 * time.Millisecond, steps: 24},
		{name: "a long wake", sleep: time.Hour, awake: 10 * time.Second, steps: 6},
		{name: "awake, Windows", awake: 100 * time.Millisecond, monoSleeps: true, steps: 100},
		{name: "held up, Windows", awake: time.Hour, monoSleeps: true, steps: 30},
		{name: "short wakes, Windows", sleep: time.Hour, awake: 2500 * time.Millisecond, monoSleeps: true, steps: 30},
		{name: "awake, Windows tells", awake: 100 * time.Millisecond, up: 100 * time.Millisecond, monoSleeps: true, steps: 100},
		{name: "held up, Windows tells", awake: time.Hour, up: time.Hour, monoSleeps: true, steps: 30},
		{name: "very short wakes, Windows tells", sleep: time.Hour, awake: 500 * time.Millisecond, up: 500 * time.Millisecond, monoSleeps: true, steps: 120},
		{name: "modern standby", sleep: time.Hour, awake: 500 * time.Millisecond, up: time.Hour, monoSleeps: true, steps: 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := monoSleeps
			monoSleeps = tc.monoSleeps
			defer func() { monoSleeps = old }()
			c, _ := managedShare(t, "")
			var up time.Duration
			if tc.up > 0 {
				up = time.Minute
			}
			c.awake = func() time.Duration { return up }
			if !c.askFirstLocked(c.daemon, nil) {
				t.Fatal("no check")
			}
			now := c.asking.seen
			for i := 1; ; i++ {
				now.wall = now.wall.Add(tc.awake + tc.sleep)
				now.mono = now.mono.Add(tc.awake)
				up += tc.up
				if tc.monoSleeps {
					now.mono = now.mono.Add(tc.sleep)
				}
				if c.askedEnoughLocked(now) {
					if i != tc.steps {
						t.Fatalf("ended after %d steps, want %d", i, tc.steps)
					}
					return
				}
				if i > tc.steps {
					t.Fatalf("goes on after %d steps", i)
				}
			}
		})
	}
	// Awake without a break, there is no second time.
	c, _ := managedShare(t, "")
	c.askFirstLocked(c.daemon, nil)
	now := c.asking.seen
	now.wall, now.mono = now.wall.Add(time.Hour+time.Second), now.mono.Add(time.Second)
	if c.askedEnoughLocked(now) {
		t.Fatal("ended right after sleep")
	}
	for i := 0; i < 99; i++ {
		now.wall, now.mono = now.wall.Add(100*time.Millisecond), now.mono.Add(100*time.Millisecond)
		if c.askedEnoughLocked(now) {
			t.Fatal("ended early", i)
		}
	}
	now.wall, now.mono = now.wall.Add(100*time.Millisecond), now.mono.Add(100*time.Millisecond)
	if !c.askedEnoughLocked(now) {
		t.Fatal("a wake got more than its time")
	}
}
