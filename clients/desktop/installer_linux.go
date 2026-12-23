package main

import (
	"os/exec"

	"golang.org/x/sys/unix"
)

// Linux has no desktop client. This is for the tests of the shared parts.
func exchangePrograms(app, stage string) error {
	return unix.Renameat2(unix.AT_FDCWD, app, unix.AT_FDCWD, stage, unix.RENAME_EXCHANGE)
}

func launchProgram(app string, reopen bool) (int, error) {
	cmd := exec.Command(app)
	if !reopen {
		cmd.Args = append(cmd.Args, silentLaunchArg)
	}
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	return pid, nil
}

func findPrograms(string) []int { return nil } // launchProgram names them

func platformCall([]string) bool { return false }

func releaseService(string) error { return nil }
