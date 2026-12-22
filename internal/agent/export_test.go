package agent

// TriggerGrantsRefresh stands in for the idle presence tick in tests.
func (c *Core) TriggerGrantsRefresh() { c.triggerGrantsRefresh() }

// AttachSessionParent marks the shell connection that a session process needs.
func AttachSessionParent(c *Core) { c.parent.Store(true) }
