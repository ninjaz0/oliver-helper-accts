//go:build !darwin && !windows

package main

// newAutostart is unsupported outside macOS and Windows.
func newAutostart(autostartBackend) autostarter { return unsupportedAutostart{} }

func systemLoginItemStatus(enabled bool) string { return "unsupported" }
