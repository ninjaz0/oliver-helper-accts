package agent

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// A list that is newer than the confirmation knows the term of the grant. Its end
// counts by either clock as well, and so does a check that the list says nothing
// about. Only the end of the term lets go of files that were changed.
func TestEitherClockSeesTheEndInTheListFirst(t *testing.T) {
	const month = 28 * 24 * time.Hour
	for _, tc := range []struct {
		name         string
		term, verify time.Duration // from the list, and from the confirmation; zero for none
		want         cleanupDeadline
	}{
		{"the term ends", 10 * time.Second, 0, cleanupDeadline{true, true}},
		{"the term ends, the check later", 10 * time.Second, time.Minute, cleanupDeadline{true, true}},
		{"only the check ends", month, 10 * time.Second, cleanupDeadline{true, false}},
		{"no term, the check ends", 0, 10 * time.Second, cleanupDeadline{true, false}},
		{"nothing ends", month, 0, cleanupDeadline{}},
		{"no end at all", 0, 0, cleanupDeadline{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := managedShare(t, "")
			sent := c.clock()
			before := sent.wall.Add(-time.Second) // by the clock of the server
			a := &confirmation{grantID: "g", mode: "share", sent: sent, serverTime: before}
			if tc.verify != 0 {
				a.verifyBy = before.Add(tc.verify)
				a.serverEndsAt = a.verifyBy
			}
			grant := store.DeviceGrantView{ID: "g", Status: store.GrantStatusActive}
			if tc.term != 0 {
				grant.EndsAt = sent.wall.Add(tc.term).Format(time.RFC3339Nano)
			}
			c.mu.Lock()
			c.cloudGrants, c.listServerTime, c.listSent = []store.DeviceGrantView{grant}, sent.wall, sent
			c.mu.Unlock()
			for name, now := range map[string]sentAt{
				"together":      {sent.wall.Add(10 * time.Second), sent.mono.Add(10 * time.Second)},
				"one behind":    {sent.wall.Add(9984 * time.Millisecond), sent.mono.Add(10 * time.Second)},
				"other behind":  {sent.wall.Add(10 * time.Second), sent.mono.Add(9984 * time.Millisecond)},
				"slept through": {sent.wall.Add(10 * time.Second), sent.mono},
			} {
				if got := c.deadlineLocked(a, now); got != tc.want {
					t.Errorf("%s: %+v, want %+v", name, got, tc.want)
				}
			}
			early := sentAt{sent.wall.Add(9900 * time.Millisecond), sent.mono.Add(9900 * time.Millisecond)}
			if got := c.deadlineLocked(a, early); got != (cleanupDeadline{}) {
				t.Errorf("too early: %+v", got)
			}
		})
	}
}
