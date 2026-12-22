package main

// newAutostart uses SMAppService.mainApp (macOS 13+) through Wails. It is only offered
// when running from the .app bundle: a LaunchAgent pointing at a development binary
// would silently break after the next build.
func newAutostart(b autostartBackend) autostarter {
	if !runningFromAppBundle() || b == nil {
		return unsupportedAutostart{}
	}
	return backendAutostart{b: silentLogin(b)}
}

// migrateAutostart: SMAppService login items carry no arguments; login launches
// are recognised from the launch Apple event (launch_darwin.go).
func migrateAutostart(autostarter) {}

func systemLoginItemStatus(enabled bool) string {
	if nativeService(4) == 2 {
		return "requiresApproval"
	}
	if enabled {
		return "enabled"
	}
	return "disabled"
}
