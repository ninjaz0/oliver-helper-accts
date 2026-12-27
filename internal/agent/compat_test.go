package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoppedLaunchDoesNotServe(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	c, err := NewCore(dir, []string{home})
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
				case "prepare_update":
					// An update may be what repairs this state.
					if err == nil || err.Error() != "更新交接参数无效" {
						t.Fatal(m, err)
					}
				case "set_update_lock":
					if err == nil || err.Error() != "参数格式无效" {
						t.Fatal(m, err)
					}
				case "export_diagnostics", "get_snapshot", "checkup_state":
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
		if !InspectLocal(dir, []string{t.TempDir()}).View.Lifecycle.ReadOnly {
			t.Errorf("invalid %s not read-only", file)
		}
	}
}

func TestIncompatibleStashIsPreserved(t *testing.T) {
	for _, raw := range []string{"null", `{"version":2,"futureSlots":["fixture"]}`} {
		c, home := newTestCore(t)
		writeTestFile(t, c.personalStash.path, raw)
		writeTestFile(t, filepath.Join(home, "auth.json"), string(personalAuthJSON(t, "local@test", "ws", "at", "rt")))
		if !InspectLocal(c.stateDir, []string{home}).View.Lifecycle.ReadOnly {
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
