package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func TestDesktopVersionProbeIsIsolated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	cli := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\n[ \"$1\" = --version ] || exit 1\necho \"codex-cli $CODEX_HOME\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	got := probeCodexVersion(cli)
	if got == "" || got == home {
		t.Fatal("version probe did not use a private home")
	}
	wantAbsent(t, got)
}

func managedShare(t *testing.T, original string) (*Core, string) {
	t.Helper()
	c, home := newTestCore(t)
	home = resolveHome(home)
	writeTestFile(t, filepath.Join(home, "auth.json"), personalLogin)
	if original != "" {
		writeTestFile(t, filepath.Join(home, "config.toml"), original)
	}
	applyTestGrant(t, c.daemon.Writer, "g", "share")
	c.daemon.state = LocalState{GrantID: "g", AccountID: "account", Mode: "share", Generation: 42}
	c.life.Intent = "session"
	c.life.TargetGrant = &TargetGrant{GrantID: "g", Mode: "share"}
	return c, home
}

func TestDesktopPreferencesSurviveWatchRefreshAndRestore(t *testing.T) {
	const edits = "[projects.'test']\ntrust_level = 'trusted'\n"
	for _, tc := range []struct{ name, original, edited, restored string }{
		{"generated", "", fileStoreSetting + "\n" + edits, edits},
		{"existing", "model = 'old'\n", fileStoreSetting + "\nmodel = 'new'\n" + edits, "model = 'new'\n" + edits},
		{"quoted", "'cli_auth_credentials_store' = 'keyring'\n", "\uFEFF'cli_auth_credentials_store' = 'file' # keep\r\n" + edits, "\uFEFF'cli_auth_credentials_store' = 'keyring' # keep\r\n" + edits},
		{"already file", fileStoreSetting + "\n", fileStoreSetting + "\n" + edits, fileStoreSetting + "\n" + edits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, home := managedShare(t, tc.original)
			cfg := filepath.Join(home, "config.toml")
			writeTestFile(t, cfg, tc.edited)
			c.DesktopRunning = func() bool { return true }
			if err := c.verifyFiles(c.daemon); err != nil {
				t.Fatalf("watch paused hosting after a preference edit: %v", err)
			}
			msg := hub.ServerMessage{Type: "token_push", Decision: "active", ReqID: "r", ConnID: 2, GrantID: "g", Mode: "share", AccountID: "account", Generation: 43, ServerTime: time.Now().UTC().Format(time.RFC3339), AccessToken: "next", ChatGPTAccountID: "leased"}
			var err error
			c.confirm, err = confirmed(msg, c.clock())
			if err != nil {
				t.Fatal(err)
			}
			stream := &v2Stream{core: c, d: c.daemon, verified: msg}
			if _, err = stream.apply(t.Context(), msg); err != nil {
				t.Fatalf("same-account refresh failed: %v", err)
			}
			wantFile(t, cfg, tc.edited)
			if err = c.verifyFiles(c.daemon); err != nil {
				t.Fatal(err)
			}
			c.DesktopRunning = func() bool { return false }
			if err = c.cleanup(c.daemon, false); err != nil || len(c.life.Conflicts) > 0 {
				t.Fatalf("restore: %v, conflicts: %v", err, c.life.Conflicts)
			}
			wantFile(t, cfg, tc.restored)
			wantFile(t, filepath.Join(home, "auth.json"), personalLogin)
			wantAbsent(t, filepath.Join(home, managedMarkerFile))
			if err = c.cleanup(c.daemon, false); err != nil || len(c.life.Conflicts) > 0 {
				t.Fatal("not idempotent", err, c.life.Conflicts)
			}
		})
	}
}

func TestDesktopConflictPreservesFilesAndHidesStaleAccount(t *testing.T) {
	for name, cfg := range map[string]string{
		"missing": "", "other store": "cli_auth_credentials_store = 'keyring'\n",
		"nested": "[profile]\n" + fileStoreSetting, "comment": "# " + fileStoreSetting,
		"duplicate": fileStoreSetting + "\n" + fileStoreSetting, "broken": fileStoreSetting + "\n[broken",
		"changed login": fileStoreSetting + "\nmodel = 'other'\n",
	} {
		t.Run(name, func(t *testing.T) {
			c, h := managedShare(t, "")
			config, auth := filepath.Join(h, "config.toml"), filepath.Join(h, "auth.json")
			writeTestFile(t, config, cfg)
			if name == "changed login" {
				writeTestFile(t, auth, personalLogin)
			}
			before := readTestFile(t, auth)
			if c.verifyFiles(c.daemon) == nil || len(c.life.Conflicts) == 0 {
				t.Fatal("accepted unowned changes")
			}
			configureLife(t, c, "https://example.invalid")
			c.connectionState = "disconnected"
			// The device is still assigned this account, but the conflicting
			// files must prevent the switcher from marking it as active.
			c.cloudGrants = []store.DeviceGrantView{{ID: "g", Kind: "share", Status: "active"}}
			s := c.Snapshot()
			if s.ActiveAccount.Source == "cloud" || len(s.View.SwitcherItems) != 1 || s.View.SwitcherItems[0].IsActive ||
				len(s.View.HomeItems) != 1 || !strings.HasPrefix(s.View.HomeItems[0].Detail, "已暂停") ||
				len(s.View.PrimaryActions) != 0 || s.View.StatusText != "已暂停" || s.View.PillTone != "warn" || s.View.Restore.Enabled {
				t.Fatalf("stale account shown as live: %s %s %+v", s.ActiveAccount.Source, s.View.StatusText, s.View.PrimaryActions)
			}
			wantFile(t, auth, before)
			wantFile(t, config, cfg)
		})
	}
}

func TestDesktopConfigChangeOnLeaseRecovery(t *testing.T) {
	c, h := newTestCore(t)
	seedLease(t, c, h)
	cfg := filepath.Join(h, "config.toml")
	const extra = "[features]\nexample = true\n"
	writeTestFile(t, cfg, fileStoreSetting+"\n"+extra)
	startCore(t, c)
	if len(c.Snapshot().Lifecycle.Conflicts) > 0 {
		t.Fatal("lease recovery rejected unrelated desktop preferences")
	}
	wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
	wantFile(t, cfg, extra)
	raw, err := os.ReadFile(c.daemon.offlineParkPath())
	var parked OfflinePark
	if err != nil || json.Unmarshal(raw, &parked) != nil || parked.GrantID != "g" || parked.Generation != 7 {
		t.Fatal("lease was not parked")
	}
}

func TestDesktopRecheckPreviousConflictWhileOnline(t *testing.T) {
	c, h := managedShare(t, "model = 'before'\n")
	gw := newFakeGateway(t, nil, nil)
	configureLife(t, c, gw.URL)
	config := filepath.Join(h, "config.toml")
	const edits = "model = 'after'\n"
	writeTestFile(t, config, fileStoreSetting+"\n"+edits)
	saveFixture(t, c.daemon.stateFilePath(), c.daemon.state)
	c.conflict(h, changedLogin)
	saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), c.life)
	startCore(t, c)
	lifeWait(t, func() bool { return gw.states.Load() > 0 })
	count := gw.states.Load()
	c.refreshIdlePresence()
	lifeWait(t, func() bool { return gw.states.Load() > count })
	if gw.seen("POST ") != 0 || gw.seen("GET /agent/v2/stream") != 0 || len(c.Snapshot().Lifecycle.Conflicts) != 1 {
		t.Fatal("presence changed the hosting state")
	}
	wantFile(t, config, fileStoreSetting+"\n"+edits)
	lifeCall(t, c, "resolve_conflict", `{"action":"recheck"}`)
	s := c.Snapshot()
	if len(s.Lifecycle.Conflicts) != 0 {
		t.Fatal("recheck did not resolve the old preference conflict")
	}
	if len(s.View.PrimaryActions) != 1 || s.View.PrimaryActions[0].Label != "开启托管" || len(s.View.Notices) == 0 || strings.Contains(s.View.Notices[0].Text, "断线") {
		t.Fatal("recheck left a false disconnection notice or no way to resume")
	}
	wantFile(t, config, edits)
	wantFile(t, filepath.Join(h, "auth.json"), personalLogin)
	wantAbsent(t, filepath.Join(h, managedMarkerFile))
}

func TestDesktopResumeInterruptedConfigRestore(t *testing.T) {
	for _, changed := range []bool{false, true} {
		c, h := managedShare(t, "model = 'before'\n")
		const merged = "model = 'after'\n"
		c.life.Op = &LocalOp{"previous", "restore", "restoring", map[string]HomeOpState{h: {"restoring_files", "g"}}}
		c.life.Baselines[h] = baseline([]byte(personalLogin), []byte(merged))
		saveFixture(t, filepath.Join(c.stateDir, "lifecycle.json"), c.life)
		m, err := ReadMarker(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.write(h, phaseRestoring); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{"auth.json.bak", "config.toml.bak"} {
			if err := os.Remove(filepath.Join(c.daemon.Writer.homeStashDir(h), file)); err != nil {
				t.Fatal(err)
			}
		}
		writeTestFile(t, filepath.Join(h, "auth.json"), personalLogin)
		cfg := merged
		if changed {
			cfg += fileStoreSetting + "\n"
		}
		writeTestFile(t, filepath.Join(h, "config.toml"), cfg)
		stop := startCore(t, c)
		if (len(c.Snapshot().Lifecycle.Conflicts) > 0) != changed {
			t.Fatalf("wrong decision after consuming the backups, changed=%v", changed)
		}
		if !changed {
			wantAbsent(t, filepath.Join(h, managedMarkerFile))
		}
		wantFile(t, filepath.Join(h, "config.toml"), cfg)
		_ = stop()
	}
}

func TestRunningDesktopDoesNotBlockReadOnlyPreflight(t *testing.T) {
	for _, parked := range []bool{false, true} {
		c, _ := managedShare(t, "")
		if parked {
			if err := c.cleanup(c.daemon, false); err != nil {
				t.Fatal(err)
			}
		}
		c.DesktopRunning = func() bool { return true }
		s := &v2Stream{core: c, d: c.daemon}
		if err := s.checkHomes(); err != nil || len(c.life.Conflicts) != 0 {
			t.Fatal("preflight changed the login", err)
		}
	}
}
