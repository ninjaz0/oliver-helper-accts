package main

import "unsafe"

// macOS tray behaviour: the popover hangs 6 pt below the status item (Wails
// SystemTray.PositionWindow) and grows downwards; left and right clicks both toggle
// it. All states use a template so changing a warning does not recreate the tray.
const (
	trayWindowOffset     = 6
	trayRightClickMenu   = false
	popoverAnchorsToTray = true
)

// popoverPhysicalBounds is unused on macOS: Wails positions under the status item.
func popoverPhysicalBounds(dipW, dipH int, prev *popoverAnchor) (rectI, *popoverAnchor, bool) {
	return rectI{}, nil, false
}

// popoverAnchor is only meaningful on Windows.
type popoverAnchor struct{}

// resizeKeepingTop resizes a native window to height h (points) keeping its top edge
// fixed, so the popover grows downward from the menu bar without animation.
func resizeKeepingTop(handle unsafe.Pointer, w, h int) bool {
	return nativeResizeKeepTop(handle, w, h)
}

// roundPopoverCorners clips the borderless popover to --r-window with a clear window
// background, so the corners (and the system shadow) are rounded like a native panel.
func roundPopoverCorners(handle unsafe.Pointer) {
	nativeRoundWindow(handle, popoverCornerRadius)
}
