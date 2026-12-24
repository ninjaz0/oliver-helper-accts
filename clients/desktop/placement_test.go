package main

import "testing"

func TestTaskbarEdge(t *testing.T) {
	mon := rectI{0, 0, 1920, 1080}
	cases := []struct {
		name string
		work rectI
		x, y int
		want screenEdge
	}{
		{"bottom taskbar", rectI{0, 0, 1920, 1040}, 1800, 1060, edgeBottom},
		{"top taskbar", rectI{0, 40, 1920, 1040}, 1800, 10, edgeTop},
		{"left taskbar", rectI{60, 0, 1860, 1080}, 20, 1000, edgeLeft},
		{"right taskbar", rectI{0, 0, 1860, 1080}, 1900, 1000, edgeRight},
		{"auto-hide, cursor at bottom", mon, 1800, 1075, edgeBottom},
		{"auto-hide, cursor at top", mon, 900, 3, edgeTop},
		{"auto-hide, cursor at left", mon, 2, 500, edgeLeft},
		{"auto-hide, cursor at right", mon, 1917, 500, edgeRight},
	}
	for _, tc := range cases {
		if got := taskbarEdge(mon, tc.work, tc.x, tc.y); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	// Secondary monitor with a negative origin.
	sec := rectI{-1280, 0, 1280, 1024}
	if got := taskbarEdge(sec, rectI{-1280, 0, 1280, 984}, -100, 1000); got != edgeBottom {
		t.Errorf("secondary monitor: %v", got)
	}
	if edgeRight.String() != "right" || edgeBottom.String() != "bottom" {
		t.Error("screenEdge.String")
	}
}

func TestPlacePopover(t *testing.T) {
	mon := rectI{0, 0, 1920, 1080}
	const w, h, m = 336, 480, popoverMargin
	cases := []struct {
		name string
		work rectI
		x, y int
		want rectI
	}{
		{"bottom", rectI{0, 0, 1920, 1040}, 1800, 1060, rectI{1920 - w - m, 1040 - h - m, w, h}},
		{"top", rectI{0, 40, 1920, 1040}, 1800, 10, rectI{1920 - w - m, 40 + m, w, h}},
		{"left", rectI{60, 0, 1860, 1080}, 20, 1000, rectI{60 + m, 1080 - h - m, w, h}},
		{"right", rectI{0, 0, 1860, 1080}, 1900, 1000, rectI{1860 - w - m, 1080 - h - m, w, h}},
	}
	for _, tc := range cases {
		got, _ := placePopover(mon, tc.work, tc.x, tc.y, w, h, m)
		if got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
		if got.X < tc.work.X || got.Y < tc.work.Y || got.right() > tc.work.right() || got.bottom() > tc.work.bottom() {
			t.Errorf("%s: %+v escapes the work area %+v", tc.name, got, tc.work)
		}
	}
	// A popover taller than the work area is pinned to the work area's top-left.
	tiny := rectI{0, 0, 300, 400}
	got, _ := placePopover(tiny, rectI{0, 0, 300, 360}, 290, 390, w, h, m)
	if got.X != 0 || got.Y != 0 {
		t.Errorf("oversized popover: %+v", got)
	}
}

func TestClampAndScale(t *testing.T) {
	for _, tc := range [][4]int{{5, 0, 10, 5}, {-3, 0, 10, 0}, {12, 0, 10, 10}, {5, 8, 2, 8}} {
		if got := clampInt(tc[0], tc[1], tc[2]); got != tc[3] {
			t.Errorf("clampInt(%d,%d,%d) = %d, want %d", tc[0], tc[1], tc[2], got, tc[3])
		}
	}
	for _, tc := range []struct {
		v    int
		dpi  uint32
		want int
	}{{336, 96, 336}, {336, 0, 336}, {336, 120, 420}, {336, 144, 504}, {12, 168, 21}, {560, 192, 1120}} {
		if got := scaleDIP(tc.v, tc.dpi); got != tc.want {
			t.Errorf("scaleDIP(%d, %d) = %d, want %d", tc.v, tc.dpi, got, tc.want)
		}
	}
}

func TestSigninWindowFitsTheScreen(t *testing.T) {
	for _, tc := range []struct {
		room          int
		dpi           uint32
		height, least int
	}{
		{1032, 96, 820, 480},  // 1920x1080, 100 %
		{1020, 120, 792, 480}, // 125 %
		{1008, 144, 648, 480}, // 150 %
		{720, 96, 696, 480},   // 1366x768 or 1024x768
		{696, 144, 440, 440},
		{2064, 192, 820, 480}, // 3840x2160, 200 %
		{0, 0, 820, 480},      // unknown
	} {
		height, least := signinHeight(tc.room, tc.dpi)
		if height != tc.height || least != tc.least {
			t.Errorf("signinHeight(%d, %d) = %d, %d, want %d, %d", tc.room, tc.dpi, height, least, tc.height, tc.least)
		}
		if tc.room > 0 && scaleDIP(height, tc.dpi) > tc.room {
			t.Errorf("%d does not fit into %d at %d", height, tc.room, tc.dpi)
		}
	}
}

func TestScaledPopoverInsideSecondaryWorkArea(t *testing.T) {
	monitor := rectI{-1366, -768, 1366, 768}
	for edge, work := range []rectI{{-1366, -768, 1366, 708}, {-1366, -708, 1366, 708}, {-1306, -768, 1306, 768}, {-1366, -768, 1306, 768}} {
		for _, dpi := range []uint32{96, 120, 144, 192} {
			for _, height := range []int{220, 640, 820} {
				w, h := scaleDIP(336, dpi), scaleDIP(height, dpi)
				got, side := placePopover(monitor, work, -20, -20, w, h, scaleDIP(12, dpi))
				if int(side) != edge || got.X < work.X || got.Y < work.Y || got.right() > work.right() || got.bottom() > work.bottom() || got.W != min(w, work.W) || got.H != min(h, work.H) {
					t.Fatalf("dpi %d %v %v %v", dpi, work, side, got)
				}
			}
		}
	}
}
