package agent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
