package agent

// TriggerGrantsRefresh stands in for the idle presence tick in tests.
func (c *Core) TriggerGrantsRefresh() { c.triggerGrantsRefresh() }
