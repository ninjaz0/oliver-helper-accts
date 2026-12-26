package agent

import (
	"slices"
	"testing"
)

// Clicks count in the order in which somebody made them, and each card is a matter
// of its own.
func TestCancelAndClickInTheirOrder(t *testing.T) {
	const one, two = "exc_one", "exc_two"
	c, _ := newTestCore(t)
	configureLife(t, c, "http://127.0.0.1:1")
	if err := c.initializeLocal(nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.locks.release)
	c.runCtx, c.ready, c.life.Intent = t.Context(), true, "auto"
	at := func(n uint64) click { return click{"shell", n} }
	noted := func(want ...string) {
		t.Helper()
		c.calls.Wait()
		l, err := loadLifecycle(c.stateDir)
		if err != nil || !slices.Equal(l.NotNow, want) || l.ExclusiveHold || !slices.Equal(c.life.NotNow, want) {
			t.Fatal(l.NotNow, c.life.NotNow, want, l.ExclusiveHold, err)
		}
	}
	wants := func(card string, n uint64) bool {
		t.Helper()
		yes, err := c.wants(card, at(n))
		if err != nil {
			t.Fatal(err)
		}
		return yes
	}
	cancel := func(card string, n uint64) {
		t.Helper()
		if err := c.cancelled(card, at(n)); err != nil {
			t.Fatal(err)
		}
	}
	wants(one, 5)
	cancel(one, 4)
	noted()
	cancel(one, 6)
	cancel(two, 8)
	noted(one, two)
	if wants(one, 5) {
		t.Fatal("brings back what was cancelled later")
	}
	noted(one, two)
	if !wants(one, 7) {
		t.Fatal("cancelled for ever")
	}
	noted(two)
	// The end of an earlier sign-in does not make the last click older.
	wants(two, 20)
	wants(two, 15)
	cancel(two, 17)
	noted()
	cancel(two, 21)
	noted(two)
	// While an account is in use nothing is noted, but the rest of that sign-in is
	// void all the same.
	c.daemon.state.GrantID, c.daemon.state.AccountID = "grant", "other"
	cancel(one, 9)
	noted(two)
	if wants(one, 7) || !wants(one, 10) {
		t.Fatal("does not know which click is void")
	}
	// A computer that its user keeps away from all cards stays so.
	c.life.ExclusiveHold = true
	if err := c.saveLife(); err != nil {
		t.Fatal(err)
	}
	if l, err := loadLifecycle(c.stateDir); err != nil || !l.ExclusiveHold {
		t.Fatal(l.ExclusiveHold, err)
	}
}
