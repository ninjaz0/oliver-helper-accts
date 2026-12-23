//go:build unix

package main

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var systemInstall = installOps{exchange: exchangePrograms, launch: launchProgram, find: findPrograms, alive: processRuns, end: endProgram, identify: identifyProgram}

func processRuns(pid int) bool { return pid > 0 && !errors.Is(unix.Kill(pid, 0), unix.ESRCH) }

func identifyProgram(app string) string {
	var st unix.Stat_t
	if unix.Lstat(app, &st) != nil || st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

func listPrograms(exe string) (pids []int) {
	out, err := exec.Command("/bin/ps", "-axo", "pid=,comm=").Output()
	if err != nil {
		return nil
	}
	for l := range strings.Lines(string(out)) {
		pid, name, _ := strings.Cut(strings.TrimSpace(l), " ")
		if n, err := strconv.Atoi(pid); err == nil && strings.TrimSpace(name) == exe {
			pids = append(pids, n)
		}
	}
	return pids
}

// endProgram ends only a process that runs from the application.
func endProgram(pid int, app string) {
	out, err := exec.Command("/bin/ps", "-p", fmt.Sprint(pid), "-o", "command=").Output()
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(out)), app) {
		return
	}
	_ = unix.Kill(pid, unix.SIGTERM)
	for until := time.Now().Add(10 * time.Second); processRuns(pid); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(until) {
			_ = unix.Kill(pid, unix.SIGKILL)
			return
		}
	}
}

func detachProcess(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
