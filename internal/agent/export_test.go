package agent

import (
	"context"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/codexlogin"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// TriggerGrantsRefresh stands in for the idle presence tick in tests.
func (c *Core) TriggerGrantsRefresh() { c.triggerGrantsRefresh() }

// AttachSessionParent marks the shell connection that a session process needs.
func AttachSessionParent(c *Core) { c.parent.Store(true) }

// SignsIn makes this program one that can show OpenAI's sign-in page. begin
// stands in for Codex.
func SignsIn(c *Core, begin func() (*codexlogin.Attempt, error)) (undo func()) {
	c.cards.begin = func(context.Context, *oauth.Client, codexlogin.Command) (*codexlogin.Attempt, error) { return begin() }
	signsInHere = true
	return func() { signsInHere = false }
}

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
