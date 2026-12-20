package main

// newNotifier wraps the Wails notifications service (WinRT toast). Windows needs no
// runtime consent prompt; failures to register the toast activator disable it.
func newNotifier(b notifyBackend) notifier {
	return &backendNotifier{b: b}
}
