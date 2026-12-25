package agent

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// A card has ended, and ChatGPT is closed in case another one follows. That there
// is none can only be known from a list that was asked for afterwards.
func TestOnlyALaterListEndsTheWaitForTheNextCard(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		asked       time.Duration // before or after the end
		phase       string
		waits       bool
	}{
		{"the list is older", "disconnected", -time.Millisecond, "", true},
		{"the connection still ends", "online", time.Millisecond, "", true},
		{"the login still goes back", "disconnected", time.Millisecond, "cleanup", true},
		{"no other card", "disconnected", time.Millisecond, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestCore(t)
			configureLife(t, c, "http://127.0.0.1:1")
			now := c.clock()
			c.exclusive, c.connectionState = &store.ExclusiveState{}, tc.state
			c.listSent = sentAt{now.wall.Add(tc.asked), now.mono.Add(tc.asked)}
			later := time.Now().Add(desktopReopenGrace)
			c.desk.follow, c.desk.followAt, c.desk.phase = true, now.mono, tc.phase
			c.desk.pending, c.desk.reopenAt = []DesktopApp{{Name: "ChatGPT"}}, later
			c.followExclusive(t.Context())
			if waits := c.desk.follow && c.desk.reopenAt.Equal(later); waits != tc.waits {
				t.Fatal("waits", waits, c.desk.follow, time.Until(c.desk.reopenAt))
			}
		})
	}
}
