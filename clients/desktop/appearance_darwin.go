package main

import "unsafe"

// detectBackdrop: every macOS window uses the native translucent material plus a 72 %
// canvas tint, unless "Reduce transparency" is on (§7.1).
func detectBackdrop(string) string {
	if reduceTransparency() {
		return backdropSolid
	}
	return backdropTranslucent
}

// applyNativeTheme sets NSApp.appearance (nil / Aqua / DarkAqua) so the native
// translucent material, title bar and CSS switch together (§7.3). Windows created with
// the default appearance inherit it, so per-window handles are not needed.
func applyNativeTheme(theme string, _ []unsafe.Pointer) {
	switch theme {
	case "light":
		setAppAppearance(1)
	case "dark":
		setAppAppearance(2)
	default:
		setAppAppearance(0)
	}
}

// watchAccessibility reports changes of accessibilityDisplayShouldReduceTransparency.
func watchAccessibility(stop <-chan struct{}, onChange func()) {
	pollAccessibility(stop, reduceTransparency, onChange)
}
