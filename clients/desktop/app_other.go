//go:build !darwin && !windows

package main

import (
	"fmt"
	"os"
)

// run: the desktop shell targets macOS and Windows only. Other platforms still build
// the platform-agnostic bridge, assets and icon code so they can be tested in CI.
func run() int {
	fmt.Fprintln(os.Stderr, "Oliver ACCTS 桌面端仅支持 macOS 和 Windows。")
	return 1
}
