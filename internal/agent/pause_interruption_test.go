package agent

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

// The program ends after any number of writes, while it installs an account or
// takes it away for a pause. The next start puts the own login back, byte for
// byte, and the account can be installed again.
func TestPauseEveryInterruption(t *testing.T) {
	const own = "model = 'mine'\n"
	begin := func(dir, home string) *Core {
		c, err := NewCore(dir, []string{home})
		if err != nil {
			t.Fatal(err)
		}
		c.HostMode, c.DesktopRunning = "background", func() bool { return false }
		if err := c.initializeLocal(nil); err != nil {
			t.Fatal(err)
		}
		return c
	}
	cycle := func(c *Core) error {
		c.life.Intent, c.life.TargetGrant = "auto", &TargetGrant{GrantID: "g", Mode: "share"}
		now := time.Now().Truncate(time.Second)
		msg := hub.ServerMessage{Type: "token_push", Decision: "active", ReqID: "r", ConnID: 7, GrantID: "g", AccountID: "account", Mode: "share",
			Generation: 1, DeviceSeq: 1, AccessToken: "hosted", ChatGPTAccountID: "leased", ServerTime: now.UTC().Format(time.RFC3339)}
		// How a paused computer is confirmed, see CheckContact of the store.
		by := now.Add(10 * time.Second).UTC().Format(time.RFC3339)
		msg.EndsAt, msg.VerifyBy = by, &by
		a, err := confirmed(msg, c.clock())
		if err != nil {
			t.Fatal(err)
		}
		c.lifeMu.Lock()
		c.confirm = a
		c.lifeMu.Unlock()
		if _, err := (&v2Stream{core: c, d: c.daemon, epoch: c.life.Epoch, verified: msg}).apply(t.Context(), msg); err != nil {
			return err
		}
		c.lifeMu.Lock()
		defer c.lifeMu.Unlock()
		later := c.clock()
		later.wall, later.mono = later.wall.Add(11*time.Second), later.mono.Add(11*time.Second)
		return c.cleanupExpired(c.daemon, a, later)
	}
	for _, login := range []string{personalLogin, ""} {
		check := func(c *Core, home string, n int) {
			t.Helper()
			if len(c.life.Conflicts) != 0 || c.life.Op != nil || c.invalidLife {
				t.Fatal(n, c.life.Conflicts, c.life.Op)
			}
			if login == "" {
				wantAbsent(t, filepath.Join(home, "auth.json"))
			} else {
				wantFile(t, filepath.Join(home, "auth.json"), login)
			}
			wantFile(t, filepath.Join(home, "config.toml"), own)
			wantAbsent(t, filepath.Join(home, managedMarkerFile))
		}
		for n, last := 0, false; !last; n++ {
			dir, home := t.TempDir(), resolveHome(t.TempDir())
			if login != "" {
				writeTestFile(t, filepath.Join(home, "auth.json"), login)
			}
			writeTestFile(t, filepath.Join(home, "config.toml"), own)
			c := begin(dir, home)
			writes := 0
			RefusesWrites(c, func(string) error {
				if writes++; writes > n {
					return errors.New("ended")
				}
				return nil
			})
			err := cycle(c)
			last = writes <= n
			if last {
				if err != nil {
					t.Fatal(err)
				}
				check(c, home, n)
				t.Log("writes", writes)
			}
			c.locks.release()
			c = begin(dir, home)
			check(c, home, n)
			if err := cycle(c); err != nil {
				t.Fatal(n, "not again", err)
			}
			check(c, home, n)
			c.locks.release()
			if n > 60 {
				t.Fatal("never ends")
			}
		}
	}
}
