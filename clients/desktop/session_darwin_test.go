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
	if _, err := os.Stat(filepath.Join(dir, "slow")); err == nil {
		time.Sleep(2 * time.Second) // ChatGPT takes its time to quit
	}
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

// The last session was lost through a crash, and its user quits before anybody has
// gone on with it. The next program must hear of that all the same.
func TestQuittingAnInterruptedSession(t *testing.T) {
	var up unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &up); err != nil {
		t.Fatal(err)
	}
	dir := stateDir(t)
	raw, _ := json.Marshal(map[string]any{"version": 1, "intent": "session", "epoch": 1, "sessionBoot": time.Now().Add(-time.Duration(up.Nano())).Unix(), "sessionLost": true,
		"targetGrant": map[string]string{"serverUrl": "https://127.0.0.1:1", "tenantId": "t", "deviceId": "d", "grantId": "g", "mode": "share"}})
	if err := os.WriteFile(filepath.Join(dir, "lifecycle.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	h := testHost(dir, &fakeService{state: "notRegistered"})
	h.helper = os.Args[0]
	if !agent.InterruptedSession(dir) {
		t.Fatal("the test proves nothing")
	}
	if err := h.quitSession("a", numbered(clicked(t.Context()), nil)); err != nil {
		t.Fatal(err)
	}
	h.detach()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := h.waitChild(ctx); err != nil {
		t.Fatal(err)
	}
	var l struct{ Quit []string }
	raw, _ = os.ReadFile(filepath.Join(dir, "lifecycle.json"))
	if err := json.Unmarshal(raw, &l); err != nil || len(l.Quit) != 1 || agent.InterruptedSession(dir) {
		t.Fatal("goes on", err, string(raw))
	}
	// Without anything to go on with, nothing is started for it.
	if err := h.quitSession("b", nil); err != nil || h.hasSession() || h.childDone != nil {
		t.Fatal(err)
	}
}

// Nobody waits any longer for the process of a session, but then it is there. It
// would end soon if this program only looked on.
func TestShellClaimsASessionThatWasSlow(t *testing.T) {
	dir := stateDir(t)
	if err := os.WriteFile(filepath.Join(dir, "slow"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	h := testHost(dir, &fakeService{state: "notRegistered"})
	h.helper = os.Args[0]
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := h.startSessionWithin(ctx, 500*time.Millisecond); err == nil {
		t.Fatal("the process was not slow")
	}
	pid := h.childPID
	for h.client == nil && ctx.Err() == nil {
		h.reconnect(ctx)
		time.Sleep(50 * time.Millisecond)
	}
	if !h.ownsSession() || h.parent.hello.PID != pid {
		t.Fatal("only looks on")
	}
	h.detach()
	if err := h.waitChild(ctx); err != nil {
		t.Fatal(err)
	}
}
