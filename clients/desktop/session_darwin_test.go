package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

func init() { fakeSession = serveFakeSession }

// serveFakeSession never touches a real ChatGPT.
func serveFakeSession(dir string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv, err := agent.NewLocalIPCServer(dir, "", []string{filepath.Join(dir, "home")})
	if err != nil {
		return 1
	}
	srv.HostMode = "session"
	srv.DesktopRunning = func() bool { return false }
	if srv.Serve(ctx) != nil {
		return 1
	}
	return 0
}

// The last session was lost through a crash. The shell starts its process again,
// but only then: opening the program alone starts nothing.
func TestShellContinuesAnInterruptedSession(t *testing.T) {
	var up unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &up); err != nil {
		t.Fatal(err)
	}
	boot := time.Now().Add(-time.Duration(up.Nano())).Unix()
	for name, tc := range map[string]struct {
		intent string
		boot   int64
		lost   bool
		want   bool
	}{
		"crash":              {"session", boot, true, true},
		"quit in order":      {"session", boot, false, false},
		"computer restarted": {"session", boot - 3600, true, false},
		"stopped":            {"stopped", boot, true, false},
		"in the background":  {"auto", boot, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := stateDir(t)
			raw, _ := json.Marshal(map[string]any{"version": 1, "intent": tc.intent, "epoch": 1, "sessionBoot": tc.boot, "sessionLost": tc.lost,
				"targetGrant": map[string]string{"serverUrl": "https://127.0.0.1:1", "tenantId": "t", "deviceId": "d", "grantId": "g", "mode": "share"}})
			if err := os.WriteFile(filepath.Join(dir, "lifecycle.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			if got := agent.InterruptedSession(dir); got != tc.want {
				t.Fatal("interrupted", got)
			}
			h := testHost(dir, &fakeService{state: "notRegistered"})
			h.helper = os.Args[0]
			h.sessionUntil = time.Now().Add(sessionPatience)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			h.reconnect(ctx)
			if started := h.ownsSession(); started != tc.want {
				t.Fatal("started", started, fmt.Sprintf("%+v", h.background()))
			}
			h.detach()
			if err := h.waitChild(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
