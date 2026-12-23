//go:build !trial

package agent

// What makes this program Oliver ACCTS on a computer. A trial build has others,
// see program_trial.go.
const (
	// DataFolder lies in the configuration folder of the user.
	DataFolder = "oliver-accts"
	// BundleID is the application for macOS, with ".agent" its background service.
	BundleID = "com.oliver.accts"
	Trial    = false
)
