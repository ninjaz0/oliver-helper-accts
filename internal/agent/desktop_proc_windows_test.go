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
	const fixture = `package main

import (
	"io"
	"os"
)

func main() { _, _ = io.Copy(io.Discard, os.Stdin) }
`
	if err := os.WriteFile(src, []byte(fixture), 0600); err != nil {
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
			// Only this test owns the pipe. Closing it lets the fixture exit
			// without terminating an arbitrary process by PID.
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = stdin.Close()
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
			if err := stdin.Close(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			if processAlive(pid) {
				t.Fatal("test process still active after EOF")
			}
		})
	}
}
