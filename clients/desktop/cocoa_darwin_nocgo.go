//go:build darwin && !cgo

package main

import "unsafe"

// Fallbacks for CGO_ENABLED=0 (Wails "purego" builds, cross type-checking). Release
// builds always use cgo (scripts/build-macos.sh).

func reduceTrayMotion() bool   { return true }
func reduceTransparency() bool { return false }

func setAppAppearance(int) {}

func nativeResizeKeepTop(unsafe.Pointer, int, int) bool { return false }
func nativeRoundWindow(unsafe.Pointer, float64)         {}
func nativeService(int) int                             { return -1 }
func bundledAgentReady(string) bool                     { return false }
func userQuitEvent() bool                               { return false }
func systemEndEvent() bool                              { return false }

func notifyIntervention() {}
