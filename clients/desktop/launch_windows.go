package main

import "unsafe"

// Windows marks login launches with silentLaunchArg in the Run entry (see
// autostart_windows.go), so there is no native launch reason to watch.
func watchLaunchEvent() {}

func launchedAtLogin() bool { return false }

// placeLaunchPopover defers to popoverPhysicalBounds: the corner of the work area
// next to the notification area on the monitor under the cursor is already a
// visible spot, whether or not the icon sits in the overflow flyout.
func placeLaunchPopover(unsafe.Pointer, int, int) bool { return false }
