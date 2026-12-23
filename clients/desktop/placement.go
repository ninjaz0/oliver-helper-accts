package main

// rectI is an integer rectangle in physical (Windows) or logical (macOS) pixels.
type rectI struct{ X, Y, W, H int }

func (r rectI) right() int  { return r.X + r.W }
func (r rectI) bottom() int { return r.Y + r.H }

// screenEdge is where the taskbar (and therefore the tray) sits on a monitor.
type screenEdge int

const (
	edgeBottom screenEdge = iota
	edgeTop
	edgeLeft
	edgeRight
)

func (e screenEdge) String() string {
	return [...]string{"bottom", "top", "left", "right"}[e]
}

// popoverMargin is the gap between the popover and the taskbar / work-area edge
// (docs §7.2: "右边缘距工作区 12px").
const popoverMargin = 12

// taskbarEdge infers the taskbar side by comparing the monitor rectangle with its
// work area. A monitor without a docked taskbar (auto-hide, secondary screens) falls
// back to the screen edge nearest to the cursor that opened the popover.
func taskbarEdge(monitor, work rectI, cursorX, cursorY int) screenEdge {
	switch {
	case work.bottom() < monitor.bottom():
		return edgeBottom
	case work.Y > monitor.Y:
		return edgeTop
	case work.X > monitor.X:
		return edgeLeft
	case work.right() < monitor.right():
		return edgeRight
	}
	dl, dr := cursorX-monitor.X, monitor.right()-cursorX
	dt, db := cursorY-monitor.Y, monitor.bottom()-cursorY
	best, edge := db, edgeBottom
	if dt < best {
		best, edge = dt, edgeTop
	}
	if dl < best {
		best, edge = dl, edgeLeft
	}
	if dr < best {
		edge = edgeRight
	}
	return edge
}

// placePopover anchors a w×h popover to the taskbar corner of the work area: bottom
// and top taskbars align the popover's right edge `margin` inside the work area;
// side taskbars hug that side with the bottom edge `margin` above the work-area
// bottom. Anchoring to the taskbar edge makes height changes grow away from it
// (upwards for the common bottom taskbar). The result is clamped to the work area.
func placePopover(monitor, work rectI, cursorX, cursorY, w, h, margin int) (rectI, screenEdge) {
	edge := taskbarEdge(monitor, work, cursorX, cursorY)
	w = min(w, work.W)
	h = min(h, work.H)
	var x, y int
	switch edge {
	case edgeBottom:
		x, y = work.right()-w-margin, work.bottom()-h-margin
	case edgeTop:
		x, y = work.right()-w-margin, work.Y+margin
	case edgeLeft:
		x, y = work.X+margin, work.bottom()-h-margin
	case edgeRight:
		x, y = work.right()-w-margin, work.bottom()-h-margin
	}
	x = clampInt(x, work.X, work.right()-w)
	y = clampInt(y, work.Y, work.bottom()-h)
	return rectI{X: x, Y: y, W: w, H: h}, edge
}

// signinHeight returns the height of the sign-in window and the least one it can
// be given, both without scaling. room is the height of the work area in pixels.
// A laptop with 1080 lines at 150 % has about 670 left. The title of a higher
// window would be off the screen, and it is what shows how far the sign-in is.
func signinHeight(room int, dpi uint32) (height, least int) {
	height = 820
	if room > 0 {
		height = min(height, room*96/int(max(dpi, 96))-24)
	}
	return height, min(480, height)
}

// clampInt clamps v to [lo, hi]; when the range is empty lo wins (window larger
// than the work area stays pinned to its top-left).
func clampInt(v, lo, hi int) int {
	if v > hi {
		v = hi
	}
	if v < lo {
		v = lo
	}
	return v
}

// scaleDIP converts a device-independent length to physical pixels for a monitor DPI.
func scaleDIP(v int, dpi uint32) int {
	if dpi == 0 {
		dpi = 96
	}
	return (v*int(dpi) + 48) / 96
}
