package main

import (
	"os"
	"path/filepath"
	"strings"
)

const platformName = "mac"

// detectAppPath walks up from the resolved executable to the enclosing *.app bundle
// (…/OliverACCTS.app/Contents/MacOS/OliverACCTS → …/OliverACCTS.app).
func detectAppPath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return enclosingAppBundle(exe)
}

// enclosingAppBundle returns the nearest ancestor directory of p named *.app, or "".
func enclosingAppBundle(p string) string {
	for dir := filepath.Dir(filepath.Clean(p)); ; dir = filepath.Dir(dir) {
		if strings.HasSuffix(strings.ToLower(filepath.Base(dir)), ".app") {
			return dir
		}
		if parent := filepath.Dir(dir); parent == dir {
			return ""
		}
	}
}

// runningFromAppBundle reports whether this process was launched from a .app bundle;
// notifications and SMAppService only work there.
func runningFromAppBundle() bool { return detectAppPath() != "" }
