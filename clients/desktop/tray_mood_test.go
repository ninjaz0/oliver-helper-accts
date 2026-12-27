package main

import (
	"bytes"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func moodSnapshot() desktopSnapshot {
	s := desktopSnapshot{HostRevision: 1}
	s.Enrolled = true
	s.ConnectionState = "online"
	s.Lifecycle.Intent = "session"
	s.View.TrayTone = toneBlue
	s.View.ServerTime = "2026-12-26T12:00:00Z"
	s.ActiveAccount = agent.ActiveAccountRef{Source: "cloud", ID: "grant"}
	s.Grant = agent.GrantSnapshot{GrantID: "grant", AccountID: "active"}
	s.ExclusiveState = &store.ExclusiveState{UserKind: store.UserKindExclusive, ExclusiveCurrentID: "active",
		ExclusiveAccounts: []store.ExclusiveCard{{ID: "other"}, {ID: "active", Status: "assigned", PlanType: "plus", IsCurrent: true,
			QuotaUpdatedAt: "2026-12-26T11:50:00Z", QuotaValidUntil: "2026-12-26T12:30:00Z", EndsAt: "2027-01-01T12:00:00Z",
			Quota: []store.ExclusiveWindow{{Seconds: 604800, Remaining: 78, ResetAt: "2027-01-01T12:00:00Z"}, {Seconds: 18000, Remaining: 8, ResetAt: "2026-12-26T12:25:00Z"}}}}}
	return s
}

func TestTrayThresholds(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		left float64
		face brand.Face
	}{
		{100, brand.Happy}, {60, brand.Happy}, {59.99, brand.Awake}, {20.1, brand.Awake}, {20, brand.Sleepy}, {.01, brand.Sleepy}, {0, brand.Asleep},
		{-1, brand.Plain}, {101, brand.Plain}, {math.NaN(), brand.Plain}} {
		for i := range 2 {
			s := moodSnapshot()
			q := s.ExclusiveAccounts[1].Quota
			q[i].Remaining = tc.left
			q[1-i].Remaining = 100
			r := readTray(s, now)
			if r.visual.face != tc.face {
				t.Errorf("%d %v: %v", i, tc, r.visual)
			}
			if tc.face != brand.Plain && r.until.Sub(now) != 25*time.Minute {
				t.Error(r.until)
			}
		}
	}
	s := moodSnapshot()
	a := &s.ExclusiveAccounts[1]
	a.PlanType = "pro"
	a.Quota = a.Quota[:1]
	if got := readTray(s, now); got.visual.face != brand.Happy || got.until.Sub(now) != 30*time.Minute {
		t.Fatal(got)
	}
}

func TestTrayUncertain(t *testing.T) {
	for name, change := range map[string]func(*desktopSnapshot, *store.ExclusiveCard){
		"offline":                func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.ConnectionState = "disconnected" },
		"stale":                  func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.Stale = true },
		"cached":                 func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.Cached = true },
		"busy":                   func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.Busy = true },
		"no clock":               func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.View.ServerTime = "" },
		"personal":               func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.ActiveAccount.Source = "personal" },
		"pool":                   func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.ExclusiveState = nil },
		"stopped":                func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.Lifecycle.Intent = "stopped" },
		"pending":                func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.ExclusiveCurrentID = "other" },
		"inactive":               func(_ *desktopSnapshot, a *store.ExclusiveCard) { a.IsCurrent = false },
		"wrong grant":            func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.ActiveAccount.ID = "previous" },
		"switch":                 func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.View.ExclusiveSwitching = true },
		"pause":                  func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.View.ExclusivePaused = true },
		"return":                 func(s *desktopSnapshot, _ *store.ExclusiveCard) { s.Grant.Returning = true },
		"duplicate card":         func(s *desktopSnapshot, a *store.ExclusiveCard) { s.ExclusiveAccounts[0] = *a },
		"expired":                func(s *desktopSnapshot, a *store.ExclusiveCard) { a.EndsAt = s.View.ServerTime },
		"invalid":                func(s *desktopSnapshot, a *store.ExclusiveCard) { a.QuotaValidUntil = s.View.ServerTime },
		"error":                  func(_ *desktopSnapshot, a *store.ExclusiveCard) { a.QuotaError = "unavailable" },
		"age":                    func(_ *desktopSnapshot, a *store.ExclusiveCard) { a.QuotaUpdatedAt = "2026-12-26T11:15:00Z" },
		"future":                 func(_ *desktopSnapshot, a *store.ExclusiveCard) { a.QuotaUpdatedAt = "2026-12-26T12:00:01Z" },
		"reset":                  func(s *desktopSnapshot, a *store.ExclusiveCard) { a.Quota[1].ResetAt = s.View.ServerTime },
		"missing reset when low": func(_ *desktopSnapshot, a *store.ExclusiveCard) { a.Quota[1].ResetAt = "" },
		"awaiting switch": func(s *desktopSnapshot, a *store.ExclusiveCard) {
			s.ExclusiveAutoSwitch = true
			a.Quota[1].Remaining = 0
		},
		"missing":   func(_ *desktopSnapshot, a *store.ExclusiveCard) { a.Quota = a.Quota[:1] },
		"duplicate": func(_ *desktopSnapshot, a *store.ExclusiveCard) { a.Quota = append(a.Quota, a.Quota[0]) },
	} {
		s := moodSnapshot()
		change(&s, &s.ExclusiveAccounts[1])
		if r := readTray(s, time.Now()); r.visual.face != brand.Plain || !r.until.IsZero() {
			t.Error(name, r)
		}
	}
}

func TestTrayFrameOrder(t *testing.T) {
	now := time.Now()
	var m trayMoods
	s := moodSnapshot()
	reduce := false
	observe := func() { m.observe(readTray(s, now), now, true, func() bool { return reduce }) }
	check := func(enabled bool, want brand.Face) {
		t.Helper()
		v, _ := m.frame(now, enabled)
		if v.face != want {
			t.Fatalf("rev %d: got %v want %v", s.HostRevision, v, want)
		}
	}
	observe()
	check(true, brand.Sleepy)
	check(false, brand.Plain)
	s.HostRevision++
	s.ExclusiveAccounts[1].Quota[1].Remaining = 90
	observe()
	check(true, brand.Blink)
	now = now.Add(60 * time.Millisecond)
	s.HostRevision++
	observe() // unchanged updates must not restart the blink
	now = now.Add(60 * time.Millisecond)
	check(true, brand.Happy)
	reduce = true
	s.HostRevision++
	s.ExclusiveAccounts[1].Quota[1].Remaining = 0
	observe()
	check(true, brand.Asleep)
	reduce = false
	s.HostRevision++
	s.Grant.GrantID = "next"
	s.ActiveAccount.ID = "next"
	s.ExclusiveAccounts[1].Quota[1].Remaining = 45
	observe()
	check(true, brand.Awake)
	s.HostRevision++
	s.ExclusiveAccounts[1].Quota[1].Remaining = 5
	observe()
	check(true, brand.Blink)
	s.HostRevision++
	s.View.TrayTone = toneYellow
	observe()
	check(false, brand.Attention)
	now = now.Add(time.Second)
	s.HostRevision--
	s.View.TrayTone = toneBlue
	observe()
	check(true, brand.Attention)
	s.HostRevision += 2
	observe()
	check(true, brand.Sleepy)
	now = now.Add(25 * time.Minute)
	check(true, brand.Plain)
	if _, wake := m.frame(now, true); !wake.IsZero() {
		t.Fatal(wake)
	}
}

func TestTrayExpiryAfterWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		var m trayMoods
		m.observe(readTray(moodSnapshot(), now), now, true, func() bool { return false })
		_, end := m.frame(now, true)
		ticks := make(chan struct{}, 2)
		refresh := func() { ticks <- struct{}{} }
		m.schedule(end, refresh)
		timer := m.timer
		m.schedule(end, refresh)
		if m.timer == nil || m.timer != timer {
			t.Fatal("unchanged deadline should reuse its timer")
		}
		time.Sleep(10 * time.Minute)
		m.schedule(time.Time{}, nil)
		v, rearmed := m.frame(time.Now(), true)
		if v.face != brand.Sleepy || !rearmed.Equal(end) {
			t.Fatal("wake extended the reading")
		}
		m.schedule(rearmed, refresh)
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		v, end = m.frame(time.Now(), true)
		m.schedule(end, refresh)
		if len(ticks) != 1 || v.face != brand.Plain || m.timer != nil {
			t.Fatal("expiry must clear the face once and stop")
		}
	})
}

func TestTrayCachedIdle(t *testing.T) {
	now := time.Now()
	for _, previous := range []string{"托管中", "重连中", "启动时未托管"} {
		t.Run(previous, func(t *testing.T) {
			var m trayMoods
			m.reading.visual = visualForTone(toneGray)
			observe := func(s desktopSnapshot) {
				m.observe(readTray(s, now), now, true, func() bool { return false })
			}
			if previous != "启动时未托管" {
				s := moodSnapshot()
				s.View.StatusText = previous
				if previous == "重连中" {
					s.ConnectionState = "reconnecting"
					s.View.TrayTone = toneYellow
				}
				observe(s)
			}
			idle := desktopSnapshot{HostRevision: 2, Cached: true}
			idle.Enrolled = true
			idle.ConnectionState = "disconnected"
			idle.View = agent.BuildSnapshotView(idle.LocalSnapshot, now)
			observe(idle)
			v, deadline := m.frame(now, true)
			if v != visualForTone(toneGray) || m.reading.status != "未托管" || !deadline.IsZero() {
				t.Fatalf("cached idle state: %v %q %v", v, m.reading.status, deadline)
			}
		})
	}
}

func TestTrayFailedRead(t *testing.T) {
	b, c, _ := newTestBridge(t)
	var m trayMoods
	b.trayRead = func(r trayReading) {
		m.observe(r, time.Now(), true, func() bool { return false })
	}
	for _, tone := range []string{toneGreen, toneRed} {
		s := moodSnapshot()
		s.View.TrayTone = tone
		c.results["get_snapshot"] = s.LocalSnapshot
		delete(c.errs, "get_snapshot")
		if _, err := bcall(t, b, "get_snapshot", ""); err != nil || m.reading.visual.face == brand.Plain {
			t.Fatal(err, m.reading)
		}
		c.errs["get_snapshot"] = errors.New("unavailable")
		if _, err := bcall(t, b, "get_snapshot", ""); err == nil {
			t.Fatal("expected a failed read")
		}
		v, end := m.frame(time.Now(), true)
		if v != visualForTone(tone) || !end.IsZero() {
			t.Fatal("failure should clear only the face", v, end)
		}
	}
}

func TestTrayPreferenceLocal(t *testing.T) {
	dir := t.TempDir()
	b, c, h := newTestBridge(t)
	count := 0
	b.trayPref = newTrayPreference(dir, func() { count++ })
	set := func(raw string) error { _, err := bcall(t, b, "set_tray_mood", raw); return err }
	h.untrusted = true
	if set(`{"enabled":false}`) == nil {
		t.Fatal("untrusted")
	}
	h.untrusted = false
	if !b.trayPref.get() || set("{}") == nil {
		t.Fatal("default or validation")
	}
	for range 2 {
		if err := set(`{"enabled":false}`); err != nil {
			t.Fatal(err)
		}
	}
	if count != 1 || newTrayPreference(dir, nil).get() {
		t.Fatal("opt-out lost")
	}
	if err := set(`{"enabled":true}`); err != nil {
		t.Fatal(err)
	}
	if count != 2 || !newTrayPreference(dir, nil).get() || len(c.methods()) != 0 {
		t.Fatal("preference must stay local")
	}
}

func TestTrayFacesAllSizes(t *testing.T) {
	seen := map[string]bool{}
	for _, face := range []brand.Face{brand.Happy, brand.Awake, brand.Sleepy, brand.Asleep, brand.Attention, brand.Blink} {
		v := trayVisual{toneBlue, face}
		if face == brand.Attention {
			v.tone = toneRed
		}
		mac := v.render("mac")
		img := decodePNG(t, mac.Icon)
		if !mac.Template || maxAlpha(img) != 255 || img.Bounds().Dx() != 44 || seen[string(mac.Icon)] {
			t.Fatal(face)
		}
		seen[string(mac.Icon)] = true
		win := v.render("windows")
		for _, b := range [][]byte{win.Icon, win.DarkIcon} {
			entries, err := brand.ParseICO(b)
			if err != nil || len(entries) != len(windowsTraySizes) || seen[string(b)] {
				t.Fatal(face, err)
			}
			seen[string(b)] = true
			for i, e := range entries {
				if e.Width != windowsTraySizes[i] || e.Height != e.Width {
					t.Fatal(e)
				}
			}
		}
		if bytes.Equal(win.Icon, win.DarkIcon) || v.panelImage() == "" {
			t.Fatal(face)
		}
	}
}
