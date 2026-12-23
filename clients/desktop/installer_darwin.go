package main

import (
	"os/exec"

	"golang.org/x/sys/unix"
)

func exchangePrograms(app, stage string) error { return unix.RenamexNp(app, stage, unix.RENAME_SWAP) }

// launchProgram opens the application like a person does. The system does not
// tell which process that is. Without reopen it starts in the menu bar.
func launchProgram(app string, reopen bool) (int, error) {
	args := []string{"-n", app}
	if !reopen {
		args = append(args, "--args", silentLaunchArg)
	}
	return 0, exec.Command("/usr/bin/open", args...).Run()
}

func platformCall(args []string) bool {
	if len(args) == 2 && args[1] == "--notify-accts-intervention" {
		notifyIntervention()
		return true
	}
	return false
}
