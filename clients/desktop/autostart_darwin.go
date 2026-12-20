package main

// newAutostart uses SMAppService.mainApp (macOS 13+) through Wails. It is only offered
// when running from the .app bundle: a LaunchAgent pointing at a development binary
// would silently break after the next build.
func newAutostart(b autostartBackend) autostarter {
	if !runningFromAppBundle() || b == nil {
		return unsupportedAutostart{}
	}
	return backendAutostart{b: b}
}
