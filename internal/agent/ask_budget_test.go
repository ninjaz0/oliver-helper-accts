package agent

import (
	"path/filepath"
	"testing"
	"time"
)

// Leave one second of the total after a series of short wakes.
func nearlySpent(t *testing.T) (*Core, string) {
	t.Helper()
	c, h := managedShare(t, "")
	configureLife(t, c, "http://127.0.0.1:1")
	c.life.Intent = "auto"
	c.life.TargetGrant = &TargetGrant{c.cfg.ServerURL, "ten", "dev", "g", "share"}
	saveFixture(t, c.daemon.stateFilePath(), c.daemon.state)
	saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), c.life)
	now := c.clock()
	c.Steady = func() time.Time { return now.wall }
	c.NowMono = func() time.Time { return now.mono }
	c.awake = func() time.Duration { return 0 }
	if !c.askFirstLocked(c.daemon, &confirmation{grantID: "g", mode: "share", sent: now, last: now, deadlineWall: now.wall, deadlineMono: now.mono}) {
		t.Fatal("no live check")
	}
	for i := 1; i <= 59; i++ {
		now.wall = now.wall.Add(time.Second)
		now.mono = now.mono.Add(time.Second)
		if i%5 == 0 {
			now.wall = now.wall.Add(time.Minute)
			if monoSleeps {
				now.mono = now.mono.Add(time.Minute)
				i++ // Windows charges two seconds for this step.
			}
		}
		if c.askedEnoughLocked(now) {
			t.Fatal("ended early", i)
		}
	}
	if c.asking.total != 59*time.Second {
		t.Fatal("fixture", c.asking.total)
	}
	return c, h
}

func TestCheckBudgetAcrossProcesses(t *testing.T) {
	old := Build
	Build = "702"
	t.Cleanup(func() { Build = old })
	for _, kind := range []string{"crash", "orderly end", "update", "rollback"} {
		t.Run(kind, func(t *testing.T) {
			c, h := nearlySpent(t)
			var ticket *updateTicket
			if kind == "orderly end" {
				app := desktopForTest(c)
				app.refuse = true
				c.runCtx = t.Context()
				c.lifeMu.Lock()
				err := c.cleanup(c.daemon, false)
				c.lifeMu.Unlock()
				if err != nil || c.desk.phase != "waiting_cleanup" {
					t.Fatal(err, c.desk.phase)
				}
			} else if kind != "crash" {
				r := UpdateRecord{FromBuild: 701, Build: 702}
				if kind == "rollback" {
					r.FromBuild, r.Build = 702, 703
				}
				value := c.ticketLocked(r)
				saveFixture(t, ticketPath(c.stateDir), value)
				ticket = takeTicket(c.stateDir)
			}
			next, err := NewCore(c.stateDir, []string{h})
			if err != nil {
				t.Fatal(err)
			}
			next.DesktopRunning = func() bool { return false }
			defer next.locks.release()
			if err := next.initializeLocal(ticket); err != nil {
				t.Fatal(err)
			}
			if kind != "crash" && next.asking == nil {
				t.Fatal("valid handoff lost the last second")
			}
			if next.asking != nil {
				now := next.asking.seen
				now.wall, now.mono = now.wall.Add(time.Second), now.mono.Add(time.Second)
				if !next.askedEnoughLocked(now) {
					t.Fatal("restart renewed the total")
				}
			} else {
				wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
			}
		})
	}
}

func TestCheckBudgetAcrossDeferredCleanup(t *testing.T) {
	c, _ := nearlySpent(t)
	app := desktopForTest(c)
	app.cannotAsk = true
	c.runCtx = t.Context()
	now := c.clock()
	now.wall, now.mono = now.wall.Add(time.Second), now.mono.Add(time.Second)
	if !c.askedEnoughLocked(now) {
		t.Fatal("did not expire")
	}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if err := c.cleanupExpired(c.daemon, c.confirm, now); err != nil || c.desk.phase != "waiting_cleanup" {
		t.Fatal(err, c.desk.phase)
	}
	if c.askFirstLocked(c.daemon, c.desk.waitConfirm) || c.life.Op == nil {
		t.Fatal("a failed check received another minute")
	}
}

func TestCheckBudgetOnlyRenewsWithConfirmation(t *testing.T) {
	c, _ := nearlySpent(t)
	for range 10 {
		c.redialAfter(30 * time.Second)
		if !c.askFirstLocked(c.daemon, nil) || c.asking.total != 59*time.Second {
			t.Fatal("retry reset elapsed time")
		}
	}
	c.answeredLocked()
	if !c.askFirstLocked(c.daemon, nil) || c.asking.total != 0 {
		t.Fatal("new confirmation did not restore the allowance")
	}
}

func TestCheckBudgetDuringHandoff(t *testing.T) {
	t.Run("withdrawn", func(t *testing.T) {
		c, _ := nearlySpent(t)
		c.handoff.Store(true)
		now := c.clock()
		now.wall, now.mono = now.wall.Add(time.Second), now.mono.Add(time.Second)
		if c.askedEnoughLocked(now) {
			t.Fatal("changed the login while frozen")
		}
		c.handoff.Store(false)
		if !c.askedEnoughLocked(now) {
			t.Fatal("withdrawing the handoff erased awake time")
		}
	})
	t.Run("between ticks", func(t *testing.T) {
		c, _ := nearlySpent(t)
		now := c.clock()
		c.Steady = func() time.Time { return now.wall.Add(80 * time.Millisecond) }
		c.NowMono = func() time.Time { return now.mono.Add(80 * time.Millisecond) }
		ticket := c.ticketLocked(UpdateRecord{FromBuild: 701, Build: 702})
		if ticket.CheckSpent == nil || *ticket.CheckSpent != 59080*time.Millisecond {
			t.Fatal("ignored awake time before the handoff")
		}
	})
}
