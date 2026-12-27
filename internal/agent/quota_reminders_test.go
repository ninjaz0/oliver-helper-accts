package agent

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestQuotaReminderPreferences(t *testing.T) {
	c, _ := newTestCore(t)
	startCore(t, c)
	if c.Snapshot().Config.QuotaRemindersOff {
		t.Fatal("old configs must default on")
	}
	for _, off := range []bool{true, false} {
		params, _ := json.Marshal(map[string]any{"expectedVersion": c.Snapshot().Version, "quotaRemindersOff": off})
		v, err := c.Call(t.Context(), "update_preferences_if_match", params)
		if err != nil {
			t.Fatal(err)
		}
		got := v.(LocalSnapshot).Config
		var disk UIConfig
		b, err := os.ReadFile(c.configPath())
		if err != nil || json.Unmarshal(b, &disk) != nil || got.QuotaRemindersOff != off || disk.QuotaRemindersOff != off || !got.NotifyExpiry {
			t.Fatal("preference not saved independently", err)
		}
	}
}

func TestQuotaSessionClock(t *testing.T) {
	c := Core{connectionState: "online"}
	sync := func(after time.Duration, want bool) {
		t.Helper()
		now := c.cardsAsked.Add(after)
		if got := c.quotaSyncLocked(now, now.Format(time.RFC3339Nano), true); got != want {
			t.Fatalf("after %v changed=%t", after, got)
		}
		c.cardsAsked = now
		c.exclusive = &store.ExclusiveState{}
	}
	c.cardsAsked = time.Unix(1_800_000_000, 0)
	sync(time.Second, true)
	sync(ClientPresenceInterval, false)
	sync(10*time.Minute, true)
	c.connectionState = "reconnecting"
	sync(time.Second, true)
	if c.quotaSessionAt != 0 {
		t.Fatal("offline")
	}
	c.connectionState = "online"
	sync(time.Second, true)
	sync(time.Second, false)
}
