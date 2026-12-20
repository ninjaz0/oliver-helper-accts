package agent

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/report"
)

type LogFile struct {
	Path string
	Max  int
}

var logMu sync.Mutex

func ProcessLog(dir, process string) LogFile {
	size := 2 << 20
	if process == "desktop" {
		size = 1 << 20
	}
	return LogFile{filepath.Join(dir, "logs", process+".log"), size}
}

func (l LogFile) Write(p []byte) (int, error) {
	level := "INFO"
	text := string(p)
	if strings.Contains(text, "level=ERROR") || strings.Contains(text, "失败") {
		level = "ERROR"
	} else if strings.Contains(text, "level=WARN") {
		level = "WARN"
	}
	return len(p), l.Line(level, "runtime", text)
}

func (l LogFile) Line(level, component, msg string) error {
	msg = strings.ReplaceAll(strings.TrimSpace(report.Diagnostic(msg)), "\n", " ")
	line := time.Now().UTC().Format("2006-01-02T15:04:05.000Z") + " " + level + " " + component + " " + msg
	line = report.Bytes(line, l.Max-1) + "\n"
	logMu.Lock()
	defer logMu.Unlock()
	if err := ensurePrivateDir(filepath.Dir(l.Path)); err != nil {
		return err
	}
	info, err := os.Lstat(l.Path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return os.ErrInvalid
		}
		if info.Size()+int64(len(line)) > int64(l.Max) {
			for i := 3; i >= 1; i-- {
				src := l.Path
				if i > 1 {
					src += "." + strconv.Itoa(i-1)
				}
				if err = os.Rename(src, l.Path+"."+strconv.Itoa(i)); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
	}
	f, err := os.OpenFile(l.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line)
	return err
}

func (l LogFile) Tail(n int) string {
	logMu.Lock()
	defer logMu.Unlock()
	info, err := os.Lstat(l.Path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(l.Path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if info.Size() > int64(n) {
		if _, err = f.Seek(-int64(n), io.SeekEnd); err != nil {
			return ""
		}
	}
	b, _ := io.ReadAll(io.LimitReader(f, int64(n)))
	text := string(b)
	if info.Size() > int64(n) {
		_, text, _ = strings.Cut(text, "\n")
	}
	return text
}

// StartProcessLog installs the runtime crash sink. On panic keep the sink
// installed until the runtime finishes printing the fatal traceback.
func StartProcessLog(dir, process, version string) func() {
	if version == "" {
		version = handshake("", 2, SnapshotSchemaVersion).Build
	}
	l := ProcessLog(dir, process)
	prev := log.Writer()
	log.SetOutput(io.MultiWriter(prev, l))
	_ = l.Line("INFO", "startup", fmt.Sprintf("version=%s os=%s pid=%d", version, runtime.GOOS, os.Getpid()))
	folder := filepath.Join(dir, "crashes")
	path := filepath.Join(folder, fmt.Sprintf("%s-%d-%d.log", process, time.Now().Unix(), os.Getpid()))
	if ensurePrivateDir(folder) == nil {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
			_ = debug.SetCrashOutput(f, debug.CrashOptions{})
			f.Close()
		}
	}
	_, _ = PendingCrashes(dir)
	return func() {
		if v := recover(); v != nil {
			panic(v)
		}
		log.SetOutput(prev)
		_ = l.Line("INFO", "shutdown", "")
		_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
		if info, err := os.Stat(path); err == nil && info.Size() == 0 {
			_ = os.Remove(path)
		}
	}
}
