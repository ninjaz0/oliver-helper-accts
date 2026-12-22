package main

// newNotifier wraps the Wails notifications service. UNUserNotificationCenter needs a
// bundle identifier, so outside a .app bundle (go run, bare binary) this is a no-op
// instead of a crash; inside the bundle the user is asked once on first delivery. Focus checks never prompt.
func newNotifier(b notifyBackend) notifier {
	if !runningFromAppBundle() {
		return noopNotifier{}
	}
	return &backendNotifier{b: b, needsConsent: true}
}
