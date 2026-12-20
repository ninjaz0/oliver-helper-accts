//go:build !windows

package main

// checkWebView2Runtime is a no-op outside Windows: macOS ships WKWebView.
func checkWebView2Runtime() bool { return true }
