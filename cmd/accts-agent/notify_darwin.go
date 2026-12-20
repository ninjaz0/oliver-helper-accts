package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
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
