package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

func TestChoiceIntent(t *testing.T) {
	snap := func(intent string, l agent.LifecycleSnapshot) agent.LocalSnapshot {
		l.Intent, l.ProtocolVersion = intent, 2
		s := agent.LocalSnapshot{Enrolled: true, ConnectionState: "disconnected", Lifecycle: l}
		s.View = agent.BuildSnapshotView(s, time.Now())
		return s
	}
	stopped := snap("stopped", agent.LifecycleSnapshot{})
	connect := json.RawMessage(nil)
	cloud := json.RawMessage(`{"source":"cloud","id":"g"}`)
	for _, tc := range []struct {
		name, method  string
		raw           json.RawMessage
		mode, service string
		s             agent.LocalSnapshot
		want          string
	}{
		{"session start", "connect", connect, "session", "notRegistered", stopped, "session"},
		{"session cloud pick", "switch_account", cloud, "session", "notRegistered", stopped, "session"},
		{"session confirmed cloud pick", "switch_account_if_match", cloud, "session", "notRegistered", stopped, "session"},
		{"background confirmed cloud pick", "switch_account_if_match", cloud, "background", "enabled", stopped, "auto"},
		{"confirmed personal pick", "switch_account_if_match", json.RawMessage(`{"source":"personal","id":"p"}`), "session", "notRegistered", stopped, ""},
		{"session exclusive card", "set_exclusive_current", json.RawMessage(`{"id":"exc_1"}`), "session", "notRegistered", stopped, "session"},
		{"background exclusive card", "set_exclusive_current", json.RawMessage(`{"id":"exc_1"}`), "background", "enabled", stopped, "auto"},
		{"exclusive secret", "exclusive_secret", json.RawMessage(`{"id":"exc_1","field":"code"}`), "session", "notRegistered", stopped, ""},
		{"session already", "connect", connect, "session", "notRegistered", snap("session", agent.LifecycleSnapshot{}), ""},
		// keep_local after a conflict leaves an enabled service stopped.
		{"background stopped start", "connect", connect, "background", "enabled", stopped, "auto"},
		{"background stopped cloud pick", "switch_account", cloud, "background", "enabled", stopped, "auto"},
		{"background running", "connect", connect, "background", "enabled", snap("auto", agent.LifecycleSnapshot{}), ""},
		{"background not approved", "connect", connect, "background", "requiresApproval", stopped, ""},
		{"background pending return", "connect", connect, "background", "enabled", snap("stopped", agent.LifecycleSnapshot{PendingReturn: &agent.PendingReturn{Stage: "uploading"}}), ""},
		{"background conflict", "connect", connect, "background", "enabled", snap("stopped", agent.LifecycleSnapshot{Conflicts: map[string]string{"/h": "x"}}), ""},
		{"personal pick", "switch_account", json.RawMessage(`{"source":"personal","id":"p"}`), "background", "enabled", stopped, ""},
		{"not a choice", "pull_now", nil, "background", "enabled", stopped, ""},
		{"login never starts", "login", nil, "session", "notRegistered", stopped, ""},
	} {
		if got := choiceIntent(tc.method, tc.raw, tc.mode, tc.service, tc.s); got != tc.want {
			t.Errorf("%s: choiceIntent = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestExitDimensionsAreIndependent(t *testing.T) {
	r := withStopExit(agent.StopResult{LocalCleaned: true, PendingReturn: &agent.PendingReturn{}}, "disabled")
	if !r.Exit.LocalCleaned || r.Exit.CloudStatus != "unconfirmed" || r.Exit.SystemStatus != "disabled" {
		t.Fatal(r.Exit)
	}
	snap := agent.LocalSnapshot{Exit: &agent.ExitStatus{LocalCleaned: true, CloudStatus: "confirmed", SystemStatus: "unknown"}}
	result := withSystemExit(snap, "unconfirmed")
	if !result.Exit.LocalCleaned || result.Exit.CloudStatus != "confirmed" || result.Exit.SystemStatus != "unconfirmed" || snap.Exit.SystemStatus != "unknown" {
		t.Fatal(result.Exit)
	}
}

// A Core that cannot read the state on disk becomes ready all the same, and never
// writes. A new version with that is not a version that works.
func TestCoreThatCannotReadIsNotReady(t *testing.T) {
	for name, file := range map[string][2]string{
		"works":         {"", ""},
		"settings":      {"ui-config.json", `{"serverUrl":["x"]}`},
		"hosting":       {"lifecycle.json", `{"version":99}`},
		"hosted login":  {"agent-state.json", "{"},
		"personal ones": {"personal-stash.json", "{"},
	} {
		// The statistics write their last file after the Core has ended.
		dir, err := os.MkdirTemp("", "accts-core-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		home := t.TempDir()
		if file[0] != "" {
			if err := os.WriteFile(filepath.Join(dir, file[0]), []byte(file[1]), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		c, err := agent.NewCore(dir, []string{home})
		if err != nil {
			t.Fatal(name, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); _ = c.Run(ctx) }()
		if err := c.WaitReady(ctx); err != nil {
			t.Fatal(name, err)
		}
		if err := readable(c.Snapshot()); (err == nil) != (file[0] == "") {
			t.Errorf("%s: %v", name, err)
		}
		cancel()
		<-done
	}
	old := agent.LocalSnapshot{Lifecycle: agent.LifecycleSnapshot{ProtocolVersion: 2, ServerUpgradeRequired: true}}
	old.View = agent.BuildSnapshotView(old, time.Now())
	if !old.View.Lifecycle.ReadOnly || readable(old) != nil {
		t.Fatal("blames this program for an old server")
	}
}
