//go:build darwin || windows

package main

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestTrayEarlyRefreshRearmsExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Shell{
			bridge:   &Bridge{trayPref: &trayPreference{enabled: true}},
			queue:    newEventQueue(),
			trayView: trayView{Serial: 1, Enabled: true},
		}
		defer s.queue.close()
		events := make(chan pushEvent, 2)
		go s.queue.run(func(ev pushEvent) { events <- ev })
		now := time.Now()
		s.moods.reading = readTray(moodSnapshot(), now)
		s.trayFrame = s.moods.reading.visual
		s.refreshMood()
		// Simulate a clock correction that leaves time on the reading when
		// the one-shot timer fires, without changing its original deadline.
		s.moods.timer.Reset(time.Second)
		s.deliver(<-events)
		time.Sleep(time.Until(s.moods.reading.until))
		synctest.Wait()
		if len(events) != 1 || (<-events).Event != "tray_refresh" {
			t.Fatal("no expiry check after an early refresh")
		}
	})
}
