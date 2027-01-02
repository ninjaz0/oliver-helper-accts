package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func gaugeSnapshot() desktopSnapshot {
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

func TestTrayQuota(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		left float64
		want int
	}{
		{0, 0}, {.01, 1}, {.1, 1}, {14, 14}, {20, 20}, {20.1, 20}, {45, 45},
		{59.99, 60}, {60, 60}, {82, 82}, {99.6, 100}, {100, 100},
		{-1, -1}, {101, -1}, {math.NaN(), -1},
	} {
		for i := range 2 {
			s := gaugeSnapshot()
			q := s.ExclusiveAccounts[1].Quota
			q[i].Remaining = tc.left
			q[1-i].Remaining = 100
			r := readTray(s, now)
			if tc.want < 0 {
				if !r.until.IsZero() {
					t.Errorf("invalid quota accepted: %v", tc.left)
				}
				continue
			}
			if r.percent != tc.want || r.until.Sub(now) != 25*time.Minute {
				t.Errorf("window %d, %v: %v", i, tc, r)
			}
		}
	}
	s := gaugeSnapshot()
	a := &s.ExclusiveAccounts[1]
	a.PlanType = "pro"
	for _, q := range [][]store.ExclusiveWindow{a.Quota, a.Quota[:1]} {
		a.Quota = q
		if got := readTray(s, now); got.percent != 78 || got.until.Sub(now) != 30*time.Minute {
			t.Fatal(got)
		}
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
		s := gaugeSnapshot()
		change(&s, &s.ExclusiveAccounts[1])
		if r := readTray(s, time.Now()); !r.until.IsZero() {
			t.Error(name, r)
		}
	}
}

func TestTrayFrameOrder(t *testing.T) {
	now := time.Now()
	var m trayGauge
	s := gaugeSnapshot()
	observe := func() { m.observe(readTray(s, now)) }
	check := func(enabled bool, want trayVisual) {
		t.Helper()
		v, end := m.frame(now, enabled)
		if v != want || end.IsZero() != (want.tone != toneGauge) {
			t.Fatalf("rev %d: got %v until %v, want %v", s.HostRevision, v, end, want)
		}
	}
	observe()
	check(true, trayVisual{toneGauge, 8})
	check(false, visualForTone(toneBlue))
	s.ExclusiveAutoSwitch = true
	for _, tc := range []struct {
		left float64
		want int
	}{
		{8.49, 8}, {8.5, 9}, {9.1, 9}, {.1, 1},
	} {
		s.HostRevision++
		s.ExclusiveAccounts[1].Quota[1].Remaining = tc.left
		observe()
		check(true, trayVisual{toneGauge, tc.want})
	}
	s.HostRevision++
	s.Grant.GrantID = "next"
	s.ActiveAccount.ID = "next"
	s.ExclusiveAccounts[1].Quota[1].Remaining = 45
	observe()
	check(true, trayVisual{toneGauge, 45})
	for _, tone := range []string{toneYellow, toneRed} {
		s.HostRevision++
		s.View.TrayTone = tone
		observe()
		check(true, visualForTone(tone))
		check(false, visualForTone(tone))
		s.HostRevision--
		s.View.TrayTone = toneBlue
		observe()
		check(true, visualForTone(tone))
		s.HostRevision++
	}
	s.HostRevision++
	observe()
	check(true, trayVisual{toneGauge, 45})
	now = now.Add(25 * time.Minute)
	check(true, visualForTone(toneBlue))
}

func TestTrayExpiryAfterWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		var m trayGauge
		m.observe(readTray(gaugeSnapshot(), now))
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
		if v != (trayVisual{toneGauge, 8}) || !rearmed.Equal(end) {
			t.Fatal("wake extended the reading")
		}
		m.schedule(rearmed, refresh)
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		v, end = m.frame(time.Now(), true)
		m.schedule(end, refresh)
		if len(ticks) != 1 || v != visualForTone(toneBlue) || m.timer != nil {
			t.Fatal("expiry must clear the gauge once and stop")
		}
	})
}

func TestTrayCachedIdle(t *testing.T) {
	now := time.Now()
	for _, previous := range []string{"连接成功", "重连中", "启动时未托管"} {
		t.Run(previous, func(t *testing.T) {
			var m trayGauge
			m.reading.tone = toneGray
			observe := func(s desktopSnapshot) {
				m.observe(readTray(s, now))
			}
			if previous != "启动时未托管" {
				s := gaugeSnapshot()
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
	var m trayGauge
	b.trayRead = m.observe
	for _, tone := range []string{toneGreen, toneRed} {
		s := gaugeSnapshot()
		s.View.TrayTone = tone
		c.results["get_snapshot"] = s.LocalSnapshot
		delete(c.errs, "get_snapshot")
		if _, err := bcall(t, b, "get_snapshot", ""); err != nil || m.reading.tone != tone || (tone == toneGreen && m.reading.until.IsZero()) {
			t.Fatal(err, m.reading)
		}
		c.errs["get_snapshot"] = errors.New("unavailable")
		if _, err := bcall(t, b, "get_snapshot", ""); err == nil {
			t.Fatal("expected a failed read")
		}
		v, end := m.frame(time.Now(), true)
		if v != visualForTone(tone) || !end.IsZero() {
			t.Fatal("failure should clear only the gauge", v, end)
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
	if _, err := os.Stat(filepath.Join(dir, "tray-mood.off")); err != nil || count != 1 || newTrayPreference(dir, nil).get() {
		t.Fatal("opt-out lost")
	}
	if err := set(`{"enabled":true}`); err != nil {
		t.Fatal(err)
	}
	if count != 2 || !newTrayPreference(dir, nil).get() || len(c.methods()) != 0 {
		t.Fatal("preference must stay local")
	}
}

func TestTrayGaugeImages(t *testing.T) {
	cache := make(trayIconCache)
	for _, left := range []float64{0, .1, 14, 20, 45, 60, 82, 99.6, 100} {
		s := gaugeSnapshot()
		q := s.ExclusiveAccounts[1].Quota
		q[0].Remaining, q[1].Remaining = 100, left
		now := time.Now()
		var m trayGauge
		m.observe(readTray(s, now))
		v, _ := m.frame(now, true)
		mac := cache.get(v, "mac")
		img := decodePNG(t, mac.Icon)
		if !mac.Template || img.Bounds().Dx() != macTrayPixels || v.panelImage() == "" {
			t.Fatal(left)
		}
		// Sample the ring centreline clockwise, away from the two round caps.
		for degree := 0; degree < 360; degree += 5 {
			a := float64(degree) * math.Pi / 180
			x, y := int(22+13*math.Sin(a)), int(22-13*math.Cos(a))
			alpha := img.NRGBAAt(x, y).A
			inside := float64(degree) <= left*3.6
			switch {
			case left == 0:
				if alpha != 71 {
					t.Fatalf("empty: alpha %d at %d°", alpha, degree)
				}
			case inside || left >= 99.5:
				if alpha != 255 {
					t.Fatalf("%g%%: alpha %d at %d°", left, alpha, degree)
				}
			case float64(degree) > left*3.6+18 && degree < 342:
				if alpha != 71 {
					t.Fatalf("%g%%: track alpha %d at %d°", left, alpha, degree)
				}
			}
		}
		win := v.render("windows")
		if bytes.Equal(win.Icon, win.DarkIcon) {
			t.Fatal(left)
		}
		for _, b := range [][]byte{win.Icon, win.DarkIcon} {
			entries, err := brand.ParseICO(b)
			if err != nil || len(entries) != len(windowsTraySizes) {
				t.Fatal(left, err)
			}
			for i, e := range entries {
				if e.Width != windowsTraySizes[i] || e.Height != e.Width {
					t.Fatal(e)
				}
			}
		}
	}
}

func TestTrayGaugeCache(t *testing.T) {
	cache := make(trayIconCache)
	a := trayVisual{toneGauge, 45}
	b := trayVisual{toneGauge, 46}
	first := cache.get(a, "mac").Icon
	if &first[0] != &cache.get(a, "mac").Icon[0] || bytes.Equal(first, cache.get(b, "mac").Icon) {
		t.Fatal("expected reuse only at the same percentage")
	}
	for i := 0; i <= 100; i++ {
		cache.get(trayVisual{toneGauge, i}, "mac")
		if len(cache) > maxTrayIcons {
			t.Fatal(len(cache))
		}
	}
}

func TestTrayAttention(t *testing.T) {
	for _, tone := range []string{toneYellow, toneRed} {
		v := visualForTone(tone)
		want := brand.BadgeWarn
		if tone == toneRed {
			want = brand.BadgeDanger
		}
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(v.panelImage(), "data:image/png;base64,"))
		if err != nil {
			t.Fatal(err)
		}
		if !hasColor(decodePNG(t, b), want) {
			t.Fatal(tone)
		}
		for _, size := range windowsTraySizes {
			img := v.draw(size, false, inkTaskLight, brand.DotCobalt)
			mid := size / 2
			if img.At(mid/2, mid) != want {
				t.Fatalf("%s at %d px: missing disk", tone, size)
			}
			for _, y := range []int{size / 3, size * 13 / 18} {
				_, _, _, a := img.At(mid, y).RGBA()
				if a > 0x4000 {
					t.Fatalf("%s at %d px: exclamation mark obscured at %d", tone, size, y)
				}
			}
		}
	}
}
