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

// A reader that denies even FILE_SHARE_READ can block the first comparison,
// before the rename retry loop starts. A save during that delay must still win.
func TestWindowsReplaceWaitsForExclusiveReader(t *testing.T) {
	for _, save := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "auth.json")
		writeTestFile(t, path, "old!")
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			t.Fatal(err)
		}
		h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			t.Fatal(err)
		}
		f := os.NewFile(uintptr(h), path)
		done := make(chan error, 1)
		time.AfterFunc(35*time.Millisecond, func() {
			var e error
			if save {
				_, e = f.WriteAt([]byte("mine"), 0)
			}
			if closeErr := f.Close(); e == nil {
				e = closeErr
			}
			done <- e
		})
		w := &CodexWriter{}
		err = w.changeFrom(path, []byte("old!"), []byte("managed"), false)
		if e := <-done; e != nil {
			t.Fatal(e)
		}
		if save {
			if err == nil {
				t.Fatal("ignored a concurrent save")
			}
			wantFile(t, path, "mine")
		} else {
			if err != nil {
				t.Fatal(err)
			}
			wantFile(t, path, "managed")
		}
	}
}

// A checked write is bound to the original pathname. Resolving a link
// would let check inspect one file and the rename replace another.
func TestWindowsCheckedReplaceNeverFollowsLink(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "staged"), filepath.Join(dir, "auth.json")
	target := filepath.Join(dir, "personal")
	writeTestFile(t, src, "staged")
	writeTestFile(t, target, "mine")
	if err := os.Symlink(target, dst); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := replaceFile(src, dst, func() error { return nil }); err == nil {
		t.Fatal("checked write followed a symlink")
	}
	wantFile(t, target, "mine")
}

func TestWindowsFallbackRechecksDestination(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "staged"), filepath.Join(dir, "auth.json")
	writeTestFile(t, src, "staged")
	writeTestFile(t, dst, "mine")
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		t.Fatal(err)
	}
	to, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		t.Fatal(err)
	}
	if err := moveFallback(from, to, func() error { return checkUnchanged(dst, []byte("old")) }); err == nil {
		t.Fatal("ignored a later login")
	}
	wantFile(t, dst, "mine")
}

// Somebody has the login open without letting others delete it. That is over in a
// moment, for example with a virus scanner.
func TestRemoveWaitsForAReader(t *testing.T) {
	hold := func(t *testing.T, path string, share uint32) windows.Handle {
		t.Helper()
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			t.Fatal(err)
		}
		h, err := windows.CreateFile(name, windows.GENERIC_READ, share, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	before := []byte("hosted")
	for name, share := range map[string]uint32{"shares reading": windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE, "shares nothing": 0} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth.json")
			writeTestFile(t, path, "hosted")
			w := &CodexWriter{}
			h := hold(t, path, share)
			timer := time.AfterFunc(100*time.Millisecond, func() { windows.CloseHandle(h) })
			defer timer.Stop()
			if err := w.changeFrom(path, before, nil, false); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("still there", err)
			}
		})
	}
	t.Run("somebody signs in meanwhile", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		writeTestFile(t, path, "hosted")
		h := hold(t, path, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
		done := make(chan error, 1)
		time.AfterFunc(60*time.Millisecond, func() {
			err := os.WriteFile(path, []byte("their own"), 0600)
			windows.CloseHandle(h)
			done <- err
		})
		err := removeUnchanged(path, func() error { return checkUnchanged(path, before) })
		if e := <-done; e != nil || err == nil {
			t.Fatal("removed their login", e, err)
		}
		wantFile(t, path, "their own")
	})
	t.Run("for good", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		writeTestFile(t, path, "hosted")
		h := hold(t, path, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
		from := time.Now()
		err := removeFile(path)
		took := time.Since(from)
		windows.CloseHandle(h)
		if err == nil || took < 200*time.Millisecond || took > 3*time.Second {
			t.Fatal(err, took)
		}
		wantFile(t, path, "hosted")
	})
}
