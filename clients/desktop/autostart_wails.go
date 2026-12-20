//go:build darwin || windows

package main

import "github.com/wailsapp/wails/v3/pkg/application"

// silentLogin makes the Wails autostart manager register its login entry with
// silentLaunchArg: Windows writes it into the Run value, the macOS LaunchAgent
// fallback into ProgramArguments (SMAppService ignores it; launch_darwin.go
// recognises those launches natively).
func silentLogin(b autostartBackend) autostartBackend {
	m, ok := b.(interface {
		EnableWithOptions(application.AutostartOptions) error
	})
	if !ok {
		return b
	}
	return silentLoginBackend{b, func(args []string) error {
		return m.EnableWithOptions(application.AutostartOptions{Arguments: args})
	}}
}
