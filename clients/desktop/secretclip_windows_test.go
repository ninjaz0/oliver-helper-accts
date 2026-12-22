package main

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

// Runs in CI only: it replaces the contents of the real clipboard.
func TestSecretClipboardWindows(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("replaces the system clipboard")
	}
	const secret = "假密码-p@ss 1"
	token, err := setSecretClipboard(t.Context(), secret)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := w32.GetClipboardText(); err != nil || got != secret {
		t.Fatal("copy cannot be pasted", err)
	}
	if err := withClipboard(t.Context(), func() error {
		for _, name := range []string{"ExcludeClipboardContentFromMonitorProcessing", "CanIncludeInClipboardHistory", "CanUploadToCloudClipboard"} {
			if data := clipRead(clipFormat(name)); len(data) < 4 || data[0] != 0 {
				t.Error("missing", name)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wrong := token
	wrong.marker++
	if clearSecretClipboard(t.Context(), wrong) != clearReplaced {
		t.Fatal("wrong marker")
	}
	if got, _ := w32.GetClipboardText(); got != secret {
		t.Fatal("cleared by another copy's timer")
	}
	if clearSecretClipboard(t.Context(), token) != clearCleared {
		t.Fatal("clear failed")
	}
	if got, _ := w32.GetClipboardText(); got != "" {
		t.Fatal("secret left on the clipboard")
	}
	if token, err = setSecretClipboard(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
	if err := w32.SetClipboardText("later"); err != nil {
		t.Fatal(err)
	}
	if clearSecretClipboard(t.Context(), token) != clearReplaced {
		t.Fatal("expected replacement")
	}
	if got, _ := w32.GetClipboardText(); got != "later" {
		t.Fatal("removed what the user copied later")
	}
}

func TestClipboardContentionWindows(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("replaces the system clipboard")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	token, err := setSecretClipboard(ctx, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	opened, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		// Another program holds it through a window. Opening without one does
		// not keep out others who do the same.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		class, _ := windows.UTF16PtrFromString("STATIC")
		const messageOnly = ^uintptr(2) // HWND_MESSAGE
		hwnd, _, err := clipUser32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(class)), 0, 0, 0, 0, 0, 0, messageOnly, 0, 0, 0)
		if hwnd == 0 {
			done <- err
			return
		}
		defer clipUser32.NewProc("DestroyWindow").Call(hwnd)
		for {
			if ok, _, _ := clipOpen.Call(hwnd); ok != 0 {
				break
			}
			if ctx.Err() != nil {
				done <- ctx.Err()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(opened)
		select {
		case <-ctx.Done():
		case <-release:
		}
		clipClose.Call()
		done <- nil
	}()
	select {
	case <-opened:
	case err := <-done:
		t.Fatal("clipboard not opened", err)
	case <-ctx.Done():
		t.Fatal("clipboard not opened")
	}
	wait, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	result := clearSecretClipboard(wait, token)
	stop()
	close(release)
	if err := <-done; err != nil || result != clearRetryableError {
		t.Fatal(err, result)
	}
	if clearSecretClipboard(ctx, token) != clearCleared {
		t.Fatal("retry failed")
	}
}
