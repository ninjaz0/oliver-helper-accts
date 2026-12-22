package main

// newNotifier wraps the Wails notifications service (WinRT toast). Windows needs no
// runtime consent prompt; failures to register the toast activator disable it.
func newNotifier(b notifyBackend) notifier {
	// Wails exposes only authorization stubs on Windows. Report backend
	// availability, never an inferred OS authorization.
	b.Check, b.Authorize = nil, nil
	return &backendNotifier{b: b}
}
