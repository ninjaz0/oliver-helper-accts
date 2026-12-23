package agent

import (
	"context"

	"github.com/ninjaz0/oliver-helper-accts/internal/codexlogin"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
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
