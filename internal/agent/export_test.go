package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/codexlogin"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// A test removes its directories as soon as the Core has ended. However busy the
// computer is, the usage worker must have stopped writing there by then.
func init() { usageWait = 30 * time.Second }

// TriggerGrantsRefresh stands in for the idle presence tick in tests.
func (c *Core) TriggerGrantsRefresh() { c.triggerGrantsRefresh() }

// FinishCards returns when the work on the cards that is under way is done. A
// test that moves the clocks before would have a reading end in the future.
func FinishCards(c *Core) {
	for range 3 { // one waits in the channel, the last is taken after a whole pass
		c.cards.wake <- struct{}{}
	}
}

// AttachSessionParent marks the shell connection that a session process needs.
func AttachSessionParent(c *Core) { c.parent.Store(true) }

// SignsIn makes this program one that can show OpenAI's sign-in page. begin
// stands in for Codex.
// Several cores can run at once: only the first one turns that on, and the last
// one to end turns it off again.
func SignsIn(c *Core, begin func() (*codexlogin.Attempt, error)) (undo func()) {
	ShowsPage(c, begin)
	if signers.Add(1) == 1 {
		signsInHere = true
	}
	return func() {
		if signers.Add(-1) == 0 {
			signsInHere = false
		}
	}
}

var signers atomic.Int32

// ShowsPage is SignsIn for one more core of such a program.
func ShowsPage(c *Core, begin func() (*codexlogin.Attempt, error)) {
	c.cards.begin = func(context.Context, *oauth.Client, codexlogin.Command) (*codexlogin.Attempt, error) { return begin() }
}

// SaveWait changes the wait for a login that is being saved.
func SaveWait(d time.Duration) (undo func()) {
	was := saveWait
	saveWait = d
	return func() { saveWait = was }
}

// SessionInterrupted is InterruptedSession with the clocks of a core.
func SessionInterrupted(c *Core) bool {
	return interruptedSession(c.stateDir, c.bootTime(), c.uptime())
}

// HoldOperations is an operation that takes until done is called.
func HoldOperations(c *Core) (done func()) { c.opMu.Lock(); return c.opMu.Unlock }

// LeaveInOrder is what the shell of a session says before it ends.
func LeaveInOrder(c *Core) { c.leaveSession() }

// LoseSessionParent is what follows when the shell of a session has gone.
func LoseSessionParent(c *Core) { c.lostParent(); c.parent.Store(false) }

// ContinueResumed is what follows when the shell of a session has connected.
func ContinueResumed(c *Core) { c.continueResumed() }

// Uptime replaces the clock that starts over with the computer.
func Uptime(c *Core, f func() time.Duration) { c.uptime = f }

// ExpireHandoff gives up a handoff that nobody finished.
func (c *Core) ExpireHandoff() { c.expireHandoff(c.runCtx) }

// SourceWithKeys is NewUpdateSource for a program with other keys built in.
func SourceWithKeys(dir string, keys []update.ReleaseKey) (*UpdateSource, error) {
	s, err := NewUpdateSource(dir)
	if err == nil {
		s.keys = keys
	}
	return s, err
}

// ShellDisappears lets the lock of an update run out.
func (c *Core) ShellDisappears() {
	c.lifeMu.Lock()
	c.updateLockEnds = time.Now().Add(-time.Second)
	c.lifeMu.Unlock()
	c.expireUpdateLock()
}

// Report sends the result of the last update, like the usual loops do.
func (c *Core) Report(ctx context.Context) { c.postUpdateOutcome(ctx) }

// ReportsTo is a computer that is signed in to a server and has something to say.
func ReportsTo(t *testing.T, server string) *Core {
	c, _ := newTestCore(t)
	c.cfg.ServerURL, c.cfg.DeviceID, c.cfg.InsecureLocal = server, "dev", true
	c.unconfirmedServer = false
	if err := errors.Join(atomicWriteFile(c.tokenPath, []byte("token"), 0600), UpdateNotes{Last: &UpdateOutcome{Result: "undone", From: 700, Build: 701, At: time.Now()}}.Save(c.stateDir)); err != nil {
		t.Fatal(err)
	}
	return c
}

// RefusesWrites has nothing on this computer be written that refuse names.
func RefusesWrites(c *Core, refuse func(path string) error) {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.beforeWrite = refuse
	c.mu.Lock()
	c.daemon.Writer.beforeWrite = refuse
	c.mu.Unlock()
}

// HearsWrites does that for a program that has not started yet, or is Frozen.
func HearsWrites(c *Core, hear func(path string) error) {
	c.beforeWrite = hear
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.daemon != nil && c.daemon.Writer != nil {
		c.daemon.Writer.beforeWrite = hear
	}
}

// Frozen runs f while nothing on this computer changes.
func Frozen(c *Core, f func()) {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	f()
}

// SteadyClock makes the clock for terms out of the parts of a test.
var SteadyClock = steadyClock

// ReadShared reads a file like the program does.
func ReadShared(path string) ([]byte, error) { return readShared(path) }

// AwakeClock replaces the clock that does not count sleep.
func AwakeClock(c *Core, f func() time.Duration) { c.awake = f }

// MonoSleeps chooses whether the clock that Go calls monotonic goes on during
// sleep, like on Windows.
func MonoSleeps(on bool) (undo func()) {
	was := monoSleeps
	monoSleeps = on
	return func() { monoSleeps = was }
}

// HoldLogins keeps every change of a login waiting, like a slow request for
// another card does.
func HoldLogins(c *Core) (release func()) {
	c.cards.work.Lock()
	return c.cards.work.Unlock
}
