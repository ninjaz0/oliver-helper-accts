//go:build !windows && !(darwin && cgo)

package main

// The pure-Go stub build has no clipboard, and must not import Wails: that
// needs cgo and GTK on Linux. Releases use the Windows and cgo macOS versions.
func setSecretClipboard(string) (uint64, error) { return 0, errCopy }

func clearSecretClipboard(uint64) {}
