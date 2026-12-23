package main

import (
	"os"
	"runtime"
	"strconv"
)

// runtimeInfo describes the running desktop shell. It is injected into the Core's
// check_update / apply_update parameters and returned by get_desktop_state.
type runtimeInfo struct {
	// AppPath is the installed bundle (macOS: the enclosing *.app directory) or the
	// executable (Windows). Empty when it cannot be determined, e.g. `go run`.
	AppPath  string `json:"appPath"`
	Version  string `json:"version"`
	Build    int    `json:"build"`
	PID      int    `json:"pid"`
	Platform string `json:"platform"` // mac | windows | linux
	OS       string `json:"os"`
	Arch     string `json:"arch"`
}

func currentRuntimeInfo() runtimeInfo {
	return runtimeInfo{
		AppPath:  detectAppPath(),
		Version:  AppVersion,
		Build:    appBuildNumber(),
		PID:      os.Getpid(),
		Platform: platformName,
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
	}
}

// buildText is how a build number appears in the hello of a helper.
func buildText(build int) string { return strconv.Itoa(build) }
