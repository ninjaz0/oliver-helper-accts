package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// The menu-bar executable owns the notification entitlement and bundle ID.
// Its notification-only entry point neither displays UI nor requests permission.
func watchIntervention(ctx context.Context, s *agent.LocalIPCServer) {
	exe, err := os.Executable()
	if err != nil || filepath.Base(filepath.Dir(exe)) != "Helpers" {
		return
	}
	app := filepath.Join(filepath.Dir(filepath.Dir(exe)), "MacOS", "OliverACCTS")
	go func() {
		if s.WaitReady(ctx) != nil {
			return
		}
		events := make(chan struct{}, 1)
		defer s.Subscribe(func(event string, _ any) {
			if event == "snapshot" {
				select {
				case events <- struct{}{}:
				default:
				}
			}
		})()
		last := ""
		for {
			snap := s.Snapshot()
			state := snap.View.Lifecycle.State
			switch state {
			case "pending_return", "conflict", "server_upgrade", "incompatible":
			default:
				state = ""
				if snap.ConnectionState == "revoked" || snap.ConnectionState == "cert_expired" {
					state = snap.ConnectionState
				}
			}
			if state != "" && state != last && !s.HasViewers() && ctx.Err() == nil {
				send, cancel := context.WithTimeout(ctx, 5*time.Second)
				_ = exec.CommandContext(send, app, "--notify-accts-intervention").Run()
				cancel()
			}
			last = state
			select {
			case <-ctx.Done():
				return
			case <-events:
			}
		}
	}()
}

// watchUpdate opens the application when this service is all that runs and the
// server wants another version. Only the application can replace itself.
func watchUpdate(ctx context.Context, s *agent.LocalIPCServer, dir string) {
	exe, err := os.Executable()
	if err != nil || filepath.Base(filepath.Dir(exe)) != "Helpers" {
		return
	}
	app := filepath.Dir(filepath.Dir(filepath.Dir(exe)))
	build, err := strconv.Atoi(agent.Build)
	if err != nil {
		return
	}
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		var last time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			p := s.Snapshot().ClientUpdate
			if p == nil || p.Build <= build || s.HasViewers() || time.Since(last) < 30*time.Minute || agent.ReadUpdateNotes(dir).Refuses(p.Build) {
				continue
			}
			last = time.Now()
			open, cancel := context.WithTimeout(ctx, 20*time.Second)
			_ = exec.CommandContext(open, "/usr/bin/open", "-g", app, "--args", "--silent-launch").Run()
			cancel()
		}
	}()
}
