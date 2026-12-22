package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckCompatReadOnly(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "state")
	home := filepath.Join(root, "home")
	check := func(ok bool) {
		t.Helper()
		h, err := CheckCompat(dir, []string{home}, 2, SnapshotSchemaVersion)
		if (err == nil) != ok || h.Compatible != ok || h.Build == "" {
			t.Fatalf("hello=%+v err=%v", h, err)
		}
	}
	check(true)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("created state")
	}
	if _, err := CheckCompat(dir, []string{home}, 1, SnapshotSchemaVersion); err == nil {
		t.Fatal("incompatible protocol")
	}
	if _, err := CheckCompat(dir, []string{home}, 2, 0); err == nil {
		t.Fatal("missing schemaVersion")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(home, managedMarkerFile)
	if err := os.WriteFile(marker, []byte(`{"managed_by":"oliver-accts","phase":"managed"}`), 0600); err != nil {
		t.Fatal(err)
	}
	check(true)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("created lifecycle files")
	}
	for _, path := range []string{marker, filepath.Join(dir, "lifecycle.json"), filepath.Join(dir, "ui-config.json"), filepath.Join(dir, "offline-park.json"), filepath.Join(dir, "pending-upload.json")} {
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		check(false)
		if raw, _ := os.ReadFile(path); string(raw) != "{" {
			t.Fatal("changed file")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}
func TestStoppedLaunchDoesNotServe(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	c, err := NewCore(dir, "", []string{home})
	if err != nil {
		t.Fatal(err)
	}
	c.HostMode = "background"
	c.SystemLaunch = true
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := c.run(ctx, func() error { t.Fatal("bound socket despite stop"); return nil }); err != nil || ctx.Err() != nil {
		t.Fatal(err, ctx.Err())
	}
	release, err := AcquireStateLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := os.Stat(filepath.Join(dir, "lifecycle.json")); err != nil {
		t.Fatal("cleanup skipped", err)
	}
}
func TestSocketFallback(t *testing.T) {
	dir := strings.Repeat("文", 30)
	p := DefaultSocketPath(dir)
	if filepath.Dir(p) != filepath.Clean(os.TempDir()) || !strings.HasPrefix(filepath.Base(p), "oliver-accts-") || p == DefaultSocketPath(dir+"x") {
		t.Fatal(p)
	}
}

func TestCLIRefusesUnfinishedUpdate(t *testing.T) {
	for _, phase := range []string{"prepared", "ready", "swapping", "committed", "invalid"} {
		t.Run(phase, func(t *testing.T) {
			c, home := newTestCore(t)
			app := filepath.Join(c.stateDir, "test.app")
			record := UpdateRecord{App: app, Stage: stagePath(app, 1), HostPID: 2, HelperPID: 1, Phase: phase}
			if err := record.Save(c.stateDir); err != nil {
				t.Fatal(err)
			}
			if _, release, err := LockCLI(c.stateDir, "", []string{home}); err == nil {
				release()
				t.Fatal("admitted CLI during update")
			}
			wantAbsent(t, filepath.Join(c.stateDir, "lifecycle.json"))
			wantAbsent(t, filepath.Join(home, ".accts-home.lock"))
			release, err := AcquireStateLock(c.stateDir)
			if err != nil {
				t.Fatal(err)
			}
			release()
		})
	}
}

func TestReadOnlyCoreRejectsMutations(t *testing.T) {
	for _, reason := range []string{"invalid", "old-server"} {
		t.Run(reason, func(t *testing.T) {
			c, _ := newTestCore(t)
			want := oldServer
			if reason == "invalid" {
				want = badState
				writeTestFile(t, filepath.Join(c.stateDir, "lifecycle.json"), "{")
			}
			startCore(t, c)
			c.lifeMu.Lock()
			c.upgradeRequired = reason == "old-server"
			c.lifeMu.Unlock()
			if !c.Snapshot().View.Lifecycle.ReadOnly {
				t.Error("missing read-only state")
			}
			for _, m := range CoreMethods {
				_, err := c.Call(t.Context(), m, []byte("{"))
				switch m {
				case "retry_crash_report", "get_report_outbox", "delete_queued_report", "get_pending_crashes", "dismiss_crash", "preview_report", "submit_report":
					if err == nil || err.Error() != "上报参数无效" {
						t.Fatalf("%s 应在只读模式下可用: %v", m, err)
					}
				case "hello":
					continue
				case "export_diagnostics", "get_snapshot":
					if err != nil {
						t.Fatal(m, err)
					}
				default:
					if err == nil || err.Error() != want {
						t.Errorf("%s passed the read-only guard: %v", m, err)
					}
				}
			}
		})
	}
}

func TestDisconnectedInvalidStateIsReadOnly(t *testing.T) {
	for _, file := range []string{"ui-config.json", "lifecycle.json"} {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, file), "{")
		if !InspectLocal(dir, "", []string{t.TempDir()}).View.Lifecycle.ReadOnly {
			t.Errorf("invalid %s not read-only", file)
		}
		if _, err := CheckLocalUpdate(t.Context(), dir, []byte("{")); err == nil || err.Error() != badState {
			t.Errorf("check-update passed invalid %s: %v", file, err)
		}
	}
}

func TestIncompatibleStashIsPreserved(t *testing.T) {
	for _, raw := range []string{"null", `{"version":2,"futureSlots":["fixture"]}`} {
		c, home := newTestCore(t)
		writeTestFile(t, c.personalStash.path, raw)
		writeTestFile(t, filepath.Join(home, "auth.json"), string(personalAuthJSON(t, "local@test", "ws", "at", "rt")))
		if _, err := CheckCompat(c.stateDir, []string{home}, 2, SnapshotSchemaVersion); err == nil {
			t.Error("incompatible stash accepted by update check")
		}
		if !InspectLocal(c.stateDir, "", []string{home}).View.Lifecycle.ReadOnly {
			t.Error("disconnected UI allowed writes")
		}
		stop := startCore(t, c)
		if !c.Snapshot().View.Lifecycle.ReadOnly {
			t.Error("writer ignored incompatible stash")
		}
		_ = stop()
		if data, err := os.ReadFile(c.personalStash.path); err != nil || string(data) != raw {
			t.Fatal("incompatible stash overwritten")
		}
	}
}

func TestPausedPersonalWatcherDoesNotAdoptLogin(t *testing.T) {
	for _, handoff := range []bool{true, false} {
		c, home := newTestCore(t)
		c.handoff.Store(handoff)
		c.upgradeRequired = !handoff
		writeTestFile(t, filepath.Join(home, "auth.json"), string(personalAuthJSON(t, "local@test", "ws", "at", "rt")))
		if _, err := c.syncPersonal(); err != nil {
			t.Fatal(err)
		}
		wantAbsent(t, c.personalStash.path)
	}
}

func TestUpdateProgressRedactsCredentials(t *testing.T) {
	c, _ := newTestCore(t)
	var detail string
	c.sinks[1] = func(_ string, data any) { detail = data.(UpdateProgress).Detail }
	(&progressReporter{c: c}).report("failed", 0, "fetch https://example.test/file?access_token=fixture-secret", true)
	if detail == "" || strings.Contains(detail, "fixture-secret") {
		t.Fatal("unsafe update error sent to subscribers")
	}
}
