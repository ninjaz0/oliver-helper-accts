//go:build darwin || linux

package agent

import (
	"os/exec"
	"syscall"
)

// spawnBundleSwapper starts the detached /bin/sh bundle swapper in its own
// session so it outlives both the app and this helper. args are passed as
// positional parameters, never interpolated into the script.
func spawnBundleSwapper(args []string) error {
	cmd := exec.Command("/bin/sh", append([]string{"-c", bundleSwapScript, "oliver-accts-updater"}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
