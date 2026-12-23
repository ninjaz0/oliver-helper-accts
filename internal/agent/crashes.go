package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/report"
)

type PendingCrash struct {
	ID       string `json:"id"`
	Process  string `json:"process"`
	At       string `json:"at"`
	Summary  string `json:"summary"`
	Kind     string `json:"kind"`
	ExitCode int    `json:"exitCode"`
	Stack    string `json:"stack,omitempty"`
}

// reportLock waits for the other process for up to patience.
func reportLock(folder string, patience time.Duration) (func(), error) {
	if err := ensurePrivateDir(folder); err != nil {
		return nil, err
	}
	for range patience / (10 * time.Millisecond) {
		if unlock, err := acquireFileLock(filepath.Join(folder, ".lock")); err == nil {
			return unlock, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, errors.New("无法锁定上报目录")
}

func RecordCrash(dir, process, kind string, exit int, detail string) {
	if dir == "" {
		return
	}
	folder := filepath.Join(dir, "crashes")
	if ensurePrivateDir(folder) != nil {
		return
	}
	name := fmt.Sprintf("%s-%d-%d-%s-%d.log", process, time.Now().UnixNano(), os.Getpid(), kind, exit)
	text := report.Bytes(report.Diagnostic(detail), 256<<10)
	logger := process
	if kind == "helper" {
		logger = "desktop"
	}
	_ = ProcessLog(dir, logger).Line("ERROR", kind, "检测到异常退出或崩溃")
	_ = atomicWriteFile(filepath.Join(folder, name), []byte(text), 0600)
}

// Both processes share a state directory. Consume raw files only after
// atomically publishing the sanitized index and never follow symlinks.
func updateCrashes(dir string, edit func([]PendingCrash) []PendingCrash) ([]PendingCrash, error) {
	folder := filepath.Join(dir, "crashes")
	// The desktop program does this before it shows a window.
	unlock, err := reportLock(folder, time.Second)
	if err != nil {
		return nil, err
	}
	defer unlock()
	path := filepath.Join(folder, "pending.json")
	list := []PendingCrash{}
	if raw, err := readOptionalFile(path); err != nil {
		return nil, err
	} else if len(raw) > 0 && json.Unmarshal(raw, &list) != nil {
		return nil, errors.New("崩溃记录损坏")
	}
	files, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	var consumed []string
	for _, entry := range files {
		name := entry.Name()
		process, _, _ := strings.Cut(name, "-")
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".log") || process != "agent" && process != "desktop" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.Size() == 0 {
			// An empty crash sink belongs to a process that has not crashed. Its
			// own cleanup is skipped on os.Exit/log.Fatal, so reap it once dead.
			if pid, ok := crashSinkPID(name); ok && pid != os.Getpid() && !processAlive(pid) && time.Since(info.ModTime()) > time.Minute {
				_ = os.Remove(filepath.Join(folder, name))
			}
			continue
		}
		file := filepath.Join(folder, name)
		f, err := os.Open(file)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(f, 256<<10))
		f.Close()
		if err != nil {
			continue
		}
		text := report.Diagnostic(string(raw))
		summary, _, _ := strings.Cut(text, "\n")
		c := PendingCrash{ID: name, Process: process, At: info.ModTime().UTC().Format(time.RFC3339Nano), Summary: report.Limit(summary, 240), Stack: text, Kind: "crash"}
		if strings.Contains(name, "-recovered_panic-") {
			c.Kind = "recovered_panic"
		}
		if _, tail, ok := strings.Cut(name, "-helper-"); ok {
			c.Kind = "helper"
			_, _ = fmt.Sscanf(tail, "%d.log", &c.ExitCode)
		}
		if !slices.ContainsFunc(list, func(x PendingCrash) bool { return x.ID == name }) {
			list = append(list, c)
		}
		consumed = append(consumed, file)
	}
	if len(consumed) > 0 || edit != nil {
		// RFC3339Nano trims trailing zeros, so compare parsed times, not strings.
		slices.SortFunc(list, func(a, b PendingCrash) int { return crashTime(b).Compare(crashTime(a)) })
		if edit != nil {
			list = edit(list)
		}
		list = list[:min(len(list), 5)]
		raw, _ := json.Marshal(list)
		if err = atomicWriteFile(path, raw, 0600); err != nil {
			return nil, err
		}
		for _, file := range consumed {
			_ = os.Remove(file)
		}
	}
	return list, nil
}

func crashTime(c PendingCrash) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, c.At)
	return t
}

// crashSinkPID parses the runtime crash sink name "<process>-<unix>-<pid>.log"
// written by StartProcessLog; RecordCrash names carry more fields.
func crashSinkPID(name string) (int, bool) {
	parts := strings.Split(strings.TrimSuffix(name, ".log"), "-")
	if len(parts) != 3 {
		return 0, false
	}
	pid, err := strconv.Atoi(parts[2])
	return pid, err == nil && pid > 0
}

// RecordHelperExit records an unexpected helper exit unless the helper's own
// runtime crash sink already captured it; a fatal panic is printed to both the
// sink and stderr, so recording both would show one crash twice.
func RecordHelperExit(dir string, pid, code int, detail string) {
	if dir == "" || code == 0 {
		return
	}
	if pid > 0 {
		// Attribute the runtime trace to this session under the index lock.
		// The shell must still be able to offer it after the helper has died.
		found := false
		_, err := updateCrashes(dir, func(list []PendingCrash) []PendingCrash {
			for i, c := range list {
				if p, ok := crashSinkPID(c.ID); ok && p == pid && c.Process == "agent" && c.Kind == "crash" {
					list[i].Kind, list[i].ExitCode = "helper", code
					found = true
					break
				}
			}
			return list
		})
		if err == nil && found {
			return
		}
	}
	RecordCrash(dir, "agent", "helper", code, detail)
}

func PendingCrashes(dir string) ([]PendingCrash, error) {
	list, err := updateCrashes(dir, nil)
	for i := range list {
		list[i].Stack = ""
	}
	return list, err
}

func DismissCrashes(dir string, ids []string, all bool) error {
	_, err := updateCrashes(dir, func(list []PendingCrash) []PendingCrash {
		return slices.DeleteFunc(list, func(c PendingCrash) bool { return all || slices.Contains(ids, c.ID) })
	})
	return err
}
