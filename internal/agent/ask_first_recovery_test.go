package agent

import (
	"path/filepath"
	"testing"
	"time"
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
