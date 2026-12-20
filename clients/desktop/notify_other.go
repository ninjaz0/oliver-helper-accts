//go:build !darwin && !windows

package main

// newNotifier is a no-op on unsupported platforms.
func newNotifier(notifyBackend) notifier { return noopNotifier{} }
