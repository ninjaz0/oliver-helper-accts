package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"golang.org/x/sys/unix"
)

var (
	openCommand    = "/usr/bin/open"
	launchPatience = 20 * time.Second // it has been seen to hang
)

func exchangePrograms(app, stage string) error { return unix.RenamexNp(app, stage, unix.RENAME_SWAP) }

// launchProgram opens the application like a person does. The system does not
// tell which process that is. Without reopen it starts in the menu bar.
func launchProgram(app string, reopen bool) (int, error) {
	args := []string{"-n", app}
	if !reopen {
		args = append(args, "--args", silentLaunchArg)
	}
	ctx, cancel := context.WithTimeout(context.Background(), launchPatience)
	defer cancel()
	err := exec.CommandContext(ctx, openCommand, args...).Run()
	if ctx.Err() != nil {
		return 0, nil // It may have opened it all the same. Whoever waits for the program will see.
	}
	return 0, err
}

// releaseService has the installed application end its background service. The
// system knows the service only as a part of that.
func releaseService(app string) error {
	ctx, cancel := context.WithTimeout(context.Background(), updateReleaseWait)
	defer cancel()
	return exec.CommandContext(ctx, programIn(app), releaseArg).Run()
}

// findPrograms lists the processes that were started from the application.
func findPrograms(app string) []int { return listPrograms(app + "/Contents/MacOS/OliverACCTS") }

func platformCall(args []string) bool {
	if len(args) == 2 && args[1] == "--notify-accts-intervention" {
		notifyIntervention()
		return true
	}
	if len(args) == 2 && args[1] == releaseArg {
		if err := releaseOwnService(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return true
	}
	return false
}

func releaseOwnService() error {
	s := systemService{}
	if s.status() != "enabled" {
		return nil
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	if err := agent.KeepService(filepath.Join(cfg, agent.DataFolder), true); err != nil {
		return err
	}
	return s.forget()
}
