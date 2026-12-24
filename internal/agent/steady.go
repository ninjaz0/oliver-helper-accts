package agent

import (
	"sync"
	"time"
)

// steadyClock returns a clock for how much time has passed. It starts with the
// time of the computer and also counts the time asleep, but does not follow when
// the system or somebody sets that time. macOS corrects it now and then, also
// backwards, and a term must neither end nor get longer by that.
func steadyClock(now func() time.Time, uptime func() time.Duration) func() time.Time {
	var mu sync.Mutex
	base, start := now().Round(0), uptime()
	last := base
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		if t := base.Add(uptime() - start); t.After(last) {
			last = t
		}
		return last
	}
}
