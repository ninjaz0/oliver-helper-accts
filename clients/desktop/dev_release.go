//go:build !dev

package main

// devToolsEnabled keeps the WebView inspector off in release builds (docs §5, §7.4).
const devToolsEnabled = false
