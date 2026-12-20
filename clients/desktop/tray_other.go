//go:build !darwin && !windows

package main

import "unsafe"

// Unsupported platforms have no tray integration; these keep the shared code
// compiling and testable (Linux CI, `go vet`).
const (
	trayWindowOffset     = 6
	trayRightClickMenu   = true
	trayTemplateCapable  = false
	popoverAnchorsToTray = false
)

type popoverAnchor struct{}

func popoverPhysicalBounds(dipW, dipH int, prev *popoverAnchor) (rectI, *popoverAnchor, bool) {
	return rectI{}, nil, false
}

func resizeKeepingTop(unsafe.Pointer, int, int) bool { return false }

func roundPopoverCorners(unsafe.Pointer) {}
