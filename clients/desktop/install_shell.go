//go:build darwin || windows

package main

import (
	"os"
	"path/filepath"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/appinstall"
)

func newInstallJob(s *Shell) *appinstall.Job {
	cache, err := os.UserCacheDir()
	if err != nil {
		cache = os.TempDir()
	}
	job := appinstall.NewJob(filepath.Join(cache, agent.DataFolder, "install"))
	job.Open, job.Running = s.openURL, agent.IsDesktopAppRunning
	job.Changed = func(st appinstall.State) { s.queue.push(pushEvent{"install_state", st}) }
	job.Log = func(text string) {
		_ = agent.ProcessLog(s.bridge.fallback.Dir, "desktop").Line("INFO", "install", text)
	}
	return job
}
