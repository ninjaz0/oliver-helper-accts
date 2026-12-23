package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

var systemInstall = installOps{keep: keepProgram, install: moveProgram, restore: moveProgram, launch: launchProgram, alive: processRuns, end: endProgram}

// keepProgram copies the installed program. The copy is what the installer runs
// from, so that nobody uses the installed one and one rename can replace it.
func keepProgram(app, stage string) (string, error) {
	kept := strings.TrimSuffix(stage, filepath.Ext(stage)) + ".old" + filepath.Ext(stage)
	if err := os.Remove(kept); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	from, err := os.Open(app)
	if err != nil {
		return "", err
	}
	defer from.Close()
	to, err := os.OpenFile(kept, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(to, from)
	return kept, errors.Join(err, to.Sync(), to.Close())
}

// moveProgram puts another program in the place of the installed one, which must
// not run. The file system does that at once or not at all. Virus scanners open
// new programs for a moment, so it tries again for a while.
func moveProgram(app, from string) error {
	a, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	b, err := windows.UTF16PtrFromString(app)
	if err != nil {
		return err
	}
	for try := 0; ; try++ {
		err = windows.MoveFileEx(a, b, windows.MOVEFILE_WRITE_THROUGH|windows.MOVEFILE_REPLACE_EXISTING)
		busy := errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
		if err == nil || !busy || try == 60 {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func launchProgram(app string, reopen bool) (int, error) {
	cmd := exec.Command(app)
	if !reopen {
		cmd.Args = append(cmd.Args, silentLaunchArg)
	}
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	return pid, cmd.Process.Release()
}

func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: false, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
}

func processRuns(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		// It may belong to somebody else. That is not one of ours.
		return false
	}
	defer windows.CloseHandle(h)
	state, err := windows.WaitForSingleObject(h, 0)
	return err == nil && state == uint32(windows.WAIT_TIMEOUT)
}

// endProgram ends only a process that runs from the application.
func endProgram(pid int, app string) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) != nil || !strings.EqualFold(windows.UTF16ToString(buf[:n]), app) {
		return
	}
	if windows.TerminateProcess(h, 1) == nil {
		_, _ = windows.WaitForSingleObject(h, 10_000)
	}
}

func platformCall([]string) bool { return false }
