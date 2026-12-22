package main

// newAutostart registers the running .exe under
// HKCU\Software\Microsoft\Windows\CurrentVersion\Run through Wails (no admin rights),
// with silentLaunchArg so login launches stay in the tray.
func newAutostart(b autostartBackend) autostarter {
	if b == nil {
		return unsupportedAutostart{}
	}
	return backendAutostart{b: silentLogin(b)}
}

// migrateAutostart adds silentLaunchArg to a Run entry written by an older build.
func migrateAutostart(a autostarter) { _ = refreshLoginEntry(a) }

func systemLoginItemStatus(enabled bool) string {
	if enabled {
		return "registered"
	}
	return "disabled"
}
