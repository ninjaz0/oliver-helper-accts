//go:build windows

package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsDesktopProbe(t *testing.T) {
	if os.Getenv("ACCTS_DESKTOP_PROBE_CHILD") == "1" {
		time.Sleep(30 * time.Second)
		return
	}
	if _, ok := DefaultDesktopController().(noopDesktopController); !ok {
		t.Fatal("Windows must not auto-restart desktop apps")
	}
	// Use a private copy of the test process, never a user's running application.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(t.TempDir(), "CoDeX.exe")
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(child, data, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := newHiddenCommand(t.Context(), child, "-test.run=^TestWindowsDesktopProbe$")
	cmd.Env = append(os.Environ(), "ACCTS_DESKTOP_PROBE_CHILD=1")
	if a := cmd.SysProcAttr; a == nil || !a.HideWindow || a.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatal("desktop probe could create a console window")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	pid := cmd.Process.Pid
	if !processAlive(pid) || !isPlatformDesktopAppRunning() {
		t.Fatal("missed running desktop test process")
	}
	if err := signalTerm(pid); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if processAlive(pid) {
		t.Fatal("terminated test process still active")
	}
}
