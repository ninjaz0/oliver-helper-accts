package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestReplaceFile(t *testing.T) {
	for _, name := range []string{"create", "replace", "symlink", "temporary read lock"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "staged"), filepath.Join(dir, "auth.json")
			writeTestFile(t, src, "new")
			staged, err := os.Stat(src)
			if err != nil {
				t.Fatal(err)
			}
			// Windows resolves the file ID lazily. Pin it before the path changes.
			if !os.SameFile(staged, staged) {
				t.Fatal("could not read file identity")
			}
			target := dst
			switch name {
			case "create":
			case "replace":
				writeTestFile(t, dst, "old")
			case "symlink":
				if runtime.GOOS != "windows" {
					t.Skip("Unix rename replaces the link itself")
				}
				target = filepath.Join(dir, "target")
				writeTestFile(t, target, "old")
				if err := os.Symlink(target, dst); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			case "temporary read lock":
				writeTestFile(t, dst, "old")
				f, err := os.Open(dst)
				if err != nil {
					t.Fatal(err)
				}
				// Windows os.Open omits FILE_SHARE_DELETE. Retry until the reader closes.
				done := make(chan struct{})
				time.AfterFunc(35*time.Millisecond, func() { _ = f.Close(); close(done) })
				defer func() { <-done }()
			}
			if err := replaceFile(src, dst, nil); err != nil {
				t.Fatal(err)
			}
			wantFile(t, dst, "new")
			if name == "symlink" {
				if _, err := os.Readlink(dst); err != nil {
					t.Fatal(err)
				}
				wantFile(t, target, "new")
			}
			if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("source still present: %v", err)
			}
			if after, err := os.Stat(dst); err != nil || !os.SameFile(staged, after) {
				t.Fatalf("staged file not published by rename: %v", err)
			}
		})
	}
}

// Whoever reads a login while it is replaced, like Codex does, finds the old one
// or the new one, never none and never half of one.
func TestReplacedFileIsNeverGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	content := func(i int) string { return fmt.Sprintf("%04d%1000s%04d", i, "", i) }
	writeTestFile(t, path, content(0))
	var wg sync.WaitGroup
	stop, reads := make(chan struct{}), 0
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			b, err := readShared(path)
			if err != nil || len(b) != 1008 || string(b[:4]) != string(b[1004:]) {
				t.Errorf("read %d: %.10q (%d bytes) %v", reads, b, len(b), err)
				return
			}
			reads++
		}
	})
	w := &CodexWriter{}
	for i := range 300 {
		if err := w.replaceUnchanged(path, []byte(content(i)), []byte(content(i+1))); err != nil {
			t.Error(err)
			break
		}
	}
	close(stop)
	wg.Wait()
	t.Log(reads, "reads")
}

// A replacement that fails changes nothing.
func TestFailedReplaceLeavesTheOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	writeTestFile(t, path, "old")
	lost := errors.New("somebody else")
	if err := replaceFile(filepath.Join(dir, "missing"), path, nil); err == nil {
		t.Fatal("replaced a file with none")
	}
	if err := replaceFile(path, path, func() error { return lost }); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	wantFile(t, path, "old")
}

// A login that somebody saved in the meantime is not removed.
func TestRemoveLeavesALaterLogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	before := []byte("hosted")
	writeTestFile(t, path, "their own")
	if err := removeUnchanged(path, func() error { return checkUnchanged(path, before) }); err == nil {
		t.Fatal("removed another login")
	}
	wantFile(t, path, "their own")
	writeTestFile(t, path, "hosted")
	if err := removeUnchanged(path, func() error { return checkUnchanged(path, before) }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := removeFile(path); err != nil {
		t.Fatal("it is gone already", err)
	}
}
