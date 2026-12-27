package agent

import (
	"encoding/json"
	"path/filepath"
	"time"
)

// The shell only sees changed snapshots. Carry the start of this uninterrupted
// series of list reads even if the connection events were coalesced or the
// computer slept with the stream still open. Called before replacing cardsAsked.
func (c *Core) quotaSyncLocked(asked time.Time, serverTime string, exclusive bool) bool {
	before := c.quotaSessionAt
	at, err := time.Parse(time.RFC3339Nano, serverTime)
	switch {
	case !exclusive || err != nil || c.connectionState != "online":
		c.quotaSessionAt = 0
	case before == 0 || c.exclusive == nil || asked.Before(c.cardsAsked) || asked.Sub(c.cardsAsked) > 3*ClientPresenceInterval:
		c.quotaSessionAt = at.UnixMilli()
	}
	return before != c.quotaSessionAt
}

// QuotaReminderLog belongs to the desktop shell, not a particular enrollment.
// Account is a digest. Neither names nor usage readings are stored.
type QuotaReminderLog []QuotaReminderCycle
type QuotaReminderCycle struct {
	Account                      string
	Seconds, Reset               int64
	Low, Empty, AwaitingRecovery bool
	PendingLow                   bool `json:",omitempty"`
}

func LoadQuotaReminderLog(dir string) (QuotaReminderLog, error) {
	b, err := readOptionalFile(filepath.Join(dir, "quota-reminders.json"))
	if err != nil || b == nil {
		return nil, err
	}
	var log QuotaReminderLog
	// The ledger is a cache. A truncated write must not silence all future
	// alerts. Never use a partial decode, or mistake an I/O error for bad JSON.
	if json.Unmarshal(b, &log) != nil {
		return nil, nil
	}
	return log, nil
}

func (l QuotaReminderLog) Save(dir string) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(dir, "quota-reminders.json"), b, 0600)
}
