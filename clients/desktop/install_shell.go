//go:build darwin || windows

package main

import (
	"os"
	"path/filepath"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/appinstall"
)

// newInstallJobs returns the one for ChatGPT and the one for the Codex command line.
func newInstallJobs(s *Shell) (chatgpt, codex *appinstall.Job) {
	cache, err := os.UserCacheDir()
	if err != nil {
		cache = os.TempDir()
	}
	cache = filepath.Join(cache, agent.DataFolder)
	chatgpt, codex = appinstall.NewJob(filepath.Join(cache, "install")), appinstall.NewCodexJob(filepath.Join(cache, "install-codex"))
	chatgpt.Running = agent.IsDesktopAppRunning
	chatgpt.Changed = func(st appinstall.State) { s.queue.push(pushEvent{"install_state", st}) }
	codex.Changed = func(st appinstall.State) { s.queue.push(pushEvent{"codex_state", st}) }
	for _, job := range []*appinstall.Job{chatgpt, codex} {
		job.Open = s.openURL
		job.Log = func(text string) {
			_ = agent.ProcessLog(s.bridge.fallback.Dir, "desktop").Line("INFO", "install", text)
		}
	}
	return chatgpt, codex
}
