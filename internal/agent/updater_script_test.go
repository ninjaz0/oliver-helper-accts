//go:build darwin || linux

package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runSwap executes the real swapper script with stubbed `open` / `xattr`.
func runSwap(t *testing.T, openExit int, app, staging, backup string) string {
	t.Helper()
	log, _ := runSwapWithPIDs(t, openExit, app, staging, backup, "0", "0", "")
	return log
}

func runSwapWithPIDs(t *testing.T, openExit int, app, staging, backup, hostPID, helperPID, prelude string) (string, string) {
	t.Helper()
	stub := t.TempDir()
	logPath := filepath.Join(stub, "log")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(stub, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("open", `echo "open $*" >> "`+logPath+`"; exit `+string(rune('0'+openExit))+"\n")
	write("xattr", `echo "xattr $*" >> "`+logPath+`"`+"\n")
	cmd := exec.Command("/bin/sh", "-xc", prelude+bundleSwapScript, "oliver-accts-updater", hostPID, app, staging, backup, helperPID)
	cmd.Env = append(os.Environ(), "PATH="+stub+":/usr/bin:/bin")
	out, err := cmd.CombinedOutput()
	if err != nil && openExit == 0 {
		t.Fatalf("swapper failed: %v\n%s", err, out)
	}
	b, _ := os.ReadFile(logPath)
	return string(b), string(out)
}

func mkBundle(t *testing.T, dir, marker string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Contents", "Info.plist"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBundleSwapScript(t *testing.T) {
	// Spaces and quotes in paths must survive positional-argument passing.
	root := filepath.Join(t.TempDir(), `Apps "Oliver" $HOME`)
	app := filepath.Join(root, "OliverACCTS.app")
	staging := filepath.Join(root, ".OliverACCTS.app.staging-1")
	backup := filepath.Join(root, ".OliverACCTS.app.prev-1")

	mkBundle(t, app, "old")
	mkBundle(t, staging, "new")
	log := runSwap(t, 0, app, staging, backup)
	if got, _ := os.ReadFile(filepath.Join(app, "Contents", "Info.plist")); string(got) != "new" {
		t.Fatalf("app not swapped: %q", got)
	}
	for _, p := range []string{staging, backup} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s should be cleaned up", p)
		}
	}
	if !strings.Contains(log, "xattr -dr com.apple.quarantine "+app) || !strings.Contains(log, "open -n "+app) {
		t.Fatalf("unexpected commands: %s", log)
	}

	// A failed relaunch restores the previous bundle.
	mkBundle(t, staging, "newer")
	runSwap(t, 1, app, staging, backup)
	if got, _ := os.ReadFile(filepath.Join(app, "Contents", "Info.plist")); string(got) != "new" {
		t.Fatalf("failed launch must roll back to the previous bundle, got %q", got)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatal("backup must be moved back into place")
	}
}

func TestBundleSwapSingleProcess(t *testing.T) {
	root := t.TempDir()
	app, staging, backup := filepath.Join(root, "OliverACCTS.app"), filepath.Join(root, "stage"), filepath.Join(root, "backup")
	mkBundle(t, app, "old")
	mkBundle(t, staging, "new")
	// Simulate a live Wails process that exits during the first poll. Never
	// send a signal to a real PID, even if the script regresses.
	const host = `
running=yes
kill() { [ "$1" = -0 ] && [ "$2" = 1234 ] && [ "$running" = yes ]; }
sleep() { running=no; }
`
	log, trace := runSwapWithPIDs(t, 0, app, staging, backup, "1234", "1234", host)
	if !strings.Contains(trace, "wait_gone 1234 60") || !strings.Contains(trace, "sleep 0.25") || strings.Count(trace, "wait_gone 1234 ") != 1 || strings.Contains(trace, "kill -TERM") {
		t.Fatalf("expected a single graceful host wait: %s", trace)
	}
	if got, err := os.ReadFile(filepath.Join(app, "Contents", "Info.plist")); err != nil || string(got) != "new" || strings.Count(log, "open -n "+app) != 1 {
		t.Fatalf("swap failed: %q %v %s", got, err, log)
	}
}
