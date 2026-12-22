//go:build windows

package agent

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsReplaceWithOpenReader(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "new"), filepath.Join(dir, "old")
	writeTestFile(t, src, "new")
	writeTestFile(t, dst, "old")
	ptr, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	reader := os.NewFile(uintptr(h), dst)
	defer reader.Close()
	if err := replaceFile(src, dst, nil); err != nil {
		t.Fatal(err)
	}
	wantFile(t, dst, "new")
	if got, err := io.ReadAll(reader); err != nil || string(got) != "old" {
		t.Fatalf("existing reader got %q, %v", got, err)
	}
}

// A program that keeps the file open delays the replacement. What it saves
// before closing must win.
func TestWindowsReplaceKeepsLateSave(t *testing.T) {
	for _, save := range []string{"mine", ""} {
		dst := filepath.Join(t.TempDir(), "auth.json")
		writeTestFile(t, dst, "old!")
		done := make(chan error, 1)
		opened := false
		w := &CodexWriter{beforeReplace: func(p string) {
			ptr, err := windows.UTF16PtrFromString(p)
			if err != nil {
				t.Fatal(err)
			}
			h, err := windows.CreateFile(ptr, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
			if err != nil {
				t.Fatal(err)
			}
			f := os.NewFile(uintptr(h), p)
			opened = true
			time.AfterFunc(35*time.Millisecond, func() {
				_, err := f.WriteAt([]byte(save), 0)
				if e := f.Close(); err == nil {
					err = e
				}
				done <- err
			})
		}}
		err := w.replaceUnchanged(dst, []byte("old!"), []byte("managed"))
		if !opened {
			t.Fatal("not reached", err)
		}
		if e := <-done; e != nil {
			t.Fatal(e)
		}
		if save == "" {
			if err != nil {
				t.Fatal(err)
			}
			wantFile(t, dst, "managed")
			continue
		}
		if err == nil {
			t.Fatal("a later save was overwritten")
		}
		wantFile(t, dst, save)
	}
}
