//go:build windows

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsDesktopProbe(t *testing.T) {
	if _, ok := DefaultDesktopController().(noopDesktopController); !ok {
		t.Fatal("Windows must not auto-restart desktop apps")
	}
	// Renaming a copy of the test runner only models the CLI. Link the same
	// harmless program for both Windows subsystems, with the same image name.
	src := filepath.Join(t.TempDir(), "fixture.go")
	if err := os.WriteFile(src, []byte("package main\nimport \"time\"\nfunc main() { time.Sleep(30*time.Second) }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		subsystem string
		cli       bool
	}{
		{"windows", true},
		{"windowsgui", false},
	} {
		t.Run(tc.subsystem, func(t *testing.T) {
			child := filepath.Join(t.TempDir(), "CoDeX.exe")
			build := newHiddenCommand(t.Context(), "go", "build", "-ldflags=-H="+tc.subsystem, "-o", child, src)
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("build fixture: %v: %s", err, out)
			}
			alreadyRunning := isPlatformDesktopAppRunning()
			cmd := newHiddenCommand(t.Context(), child)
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
			if !processAlive(pid) || isCodexCLI(uint32(pid)) != tc.cli {
				t.Fatalf("wrong classification for %s", tc.subsystem)
			}
			// A real desktop app may also be open on a developer's machine.
			if !alreadyRunning && isPlatformDesktopAppRunning() == tc.cli {
				t.Fatalf("desktop presence does not match %s", tc.subsystem)
			}
			if err := signalTerm(pid); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait()
			if processAlive(pid) {
				t.Fatal("terminated test process still active")
			}
		})
	}
}
