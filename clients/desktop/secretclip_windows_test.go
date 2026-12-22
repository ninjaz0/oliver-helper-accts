package main

import (
	"context"
	"os"

	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/w32"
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
		done <- withClipboard(ctx, func() error {
			close(opened)
			select {
			case <-ctx.Done():
			case <-release:
			}
			return nil
		})
	}()
	select {
	case <-opened:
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
