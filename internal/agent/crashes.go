package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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

func reportLock(folder string) (func(), error) {
	if err := ensurePrivateDir(folder); err != nil {
		return nil, err
	}
	for range 100 {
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
	_ = ProcessLog(dir, process).Line("ERROR", kind, "检测到异常退出或崩溃")
	_ = atomicWriteFile(filepath.Join(folder, name), []byte(text), 0600)
}

// Both processes share a state directory. Consume raw files only after
// atomically publishing the sanitized index and never follow symlinks.
func updateCrashes(dir string, remove []string, all bool) ([]PendingCrash, error) {
	folder := filepath.Join(dir, "crashes")
	unlock, err := reportLock(folder)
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
		if err != nil || info.Size() == 0 {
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
	if len(consumed) > 0 || all || len(remove) > 0 {
		slices.SortFunc(list, func(a, b PendingCrash) int { return strings.Compare(b.At, a.At) })
		list = slices.DeleteFunc(list, func(c PendingCrash) bool { return all || slices.Contains(remove, c.ID) })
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

func PendingCrashes(dir string) ([]PendingCrash, error) {
	list, err := updateCrashes(dir, nil, false)
	for i := range list {
		list[i].Stack = ""
	}
	return list, err
}

func DismissCrashes(dir string, ids []string, all bool) error {
	_, err := updateCrashes(dir, ids, all)
	return err
}
