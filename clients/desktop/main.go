// Command OliverACCTS is the cross-platform (macOS + Windows) Wails v3 desktop client.
// It renders the Graphite Tonal v1 UI
// (docs/desktop-ui-design.md) from embedded HTML/CSS/JS.
package main

import "os"

func main() {
	if handleInstaller() {
		return
	}
	// Windows: verify the WebView2 runtime before Wails touches it (P6).
	if !checkWebView2Runtime() {
		os.Exit(1)
	}
	os.Exit(run())
}
