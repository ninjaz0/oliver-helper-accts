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
		s.gauge.reading = readTray(gaugeSnapshot(), now)
		s.trayFrame, _ = s.gauge.frame(now, true)
		s.refreshTray()
		// Simulate a clock correction that leaves time on the reading when
		// the one-shot timer fires, without changing its original deadline.
		s.gauge.timer.Reset(time.Second)
		s.deliver(<-events)
		time.Sleep(time.Until(s.gauge.reading.until))
		synctest.Wait()
		if len(events) != 1 || (<-events).Event != "tray_refresh" {
			t.Fatal("no expiry check after an early refresh")
		}
	})
}

func TestTraySamePercentKeepsImageAndUpdatesDeadline(t *testing.T) {
	now := time.Now()
	snap := gaugeSnapshot()
	s := &Shell{
		bridge:    &Bridge{trayPref: &trayPreference{enabled: true}},
		trayFrame: trayVisual{toneGauge, 8},
		trayView:  trayView{Serial: 1, Enabled: true},
	}
	defer s.gauge.schedule(time.Time{}, nil)
	s.gauge.observe(readTray(snap, now))
	s.refreshTray()
	snap.HostRevision++
	snap.View.TrayTone = toneGreen
	snap.View.StatusText = "连接成功"
	snap.ExclusiveAccounts[1].Quota[1].Remaining = 8.4
	snap.ExclusiveAccounts[1].QuotaValidUntil = "2026-12-26T12:05:00Z"
	s.gauge.observe(readTray(snap, now))
	s.refreshTray()
	if s.trayView.Serial != 1 || s.trayTooltip() != appName+" · 连接成功" || !s.gauge.deadline.Equal(now.Add(5*time.Minute)) {
		t.Fatal(s.trayView, s.trayTooltip(), s.gauge.deadline)
	}
}
