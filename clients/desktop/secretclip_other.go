//go:build !windows && !(darwin && cgo)

package main

import "github.com/wailsapp/wails/v3/pkg/application"

// Development builds only: releases use the Windows and cgo macOS versions.
func setSecretClipboard(text string) (uint64, error) {
	app := application.Get()
	if app == nil || !app.Clipboard.SetText(text) {
		return 0, errCopy
	}
	return 0, nil
}

func clearSecretClipboard(uint64) {}
