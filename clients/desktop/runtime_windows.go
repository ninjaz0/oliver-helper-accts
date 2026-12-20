package main

import (
	"os"
	"path/filepath"
)

const platformName = "windows"

// detectAppPath returns the absolute path of the running .exe.
func detectAppPath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe
}
