//go:build darwin && !cgo

package main

import "unsafe"

// Fallbacks for CGO_ENABLED=0 type-checking builds. Release builds use cgo.

func watchLaunchEvent() {}

func launchedAtLogin() bool { return false }

func placeLaunchPopover(unsafe.Pointer, int, int) bool { return false }
