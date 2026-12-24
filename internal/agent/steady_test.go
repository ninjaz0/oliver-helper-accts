package agent

import (
	"testing"
	"time"
)

func TestSteadyClockFollowsOnlyWhatHasPassed(t *testing.T) {
	set, up := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), time.Hour
	began := set
	clock := steadyClock(func() time.Time { return set }, func() time.Duration { return up })
	for _, step := range []struct{ set, up, want time.Duration }{
		{0, 0, 0}, {time.Second, time.Second, time.Second}, {-time.Minute, 0, time.Second}, {48 * time.Hour, time.Second, 2 * time.Second},
		{8 * time.Hour, 8 * time.Hour, 8*time.Hour + 2*time.Second}, {0, -time.Second, 8*time.Hour + 2*time.Second},
	} {
		set, up = set.Add(step.set), up+step.up
		if got := clock().Sub(began); got != step.want {
			t.Fatalf("%v after %+v", got, step)
		}
	}
	// The real one moves, and with it the clock of a new Core.
	c, _ := newTestCore(t)
	a := c.clock()
	time.Sleep(60 * time.Millisecond)
	b := c.clock()
	if d := b.wall.Sub(a.wall); d < 30*time.Millisecond || d > 5*time.Second {
		t.Fatal("the uptime of this system does not work:", d)
	}
}
