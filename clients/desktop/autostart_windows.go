package main

// newAutostart registers the running .exe under
// HKCU\Software\Microsoft\Windows\CurrentVersion\Run through Wails (no admin rights).
func newAutostart(b autostartBackend) autostarter {
	if b == nil {
		return unsupportedAutostart{}
	}
	return backendAutostart{b: b}
}
