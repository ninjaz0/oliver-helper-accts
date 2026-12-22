package main

import (
	"os"
	"testing"

	"github.com/wailsapp/wails/v3/pkg/w32"
)

// Runs in CI only: it replaces the contents of the real clipboard.
func TestSecretClipboardWindows(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("replaces the system clipboard")
	}
	const secret = "假密码-p@ss 1"
	token, err := setSecretClipboard(secret)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := w32.GetClipboardText(); err != nil || got != secret {
		t.Fatal("copy cannot be pasted", err)
	}
	if err := withClipboard(func() error {
		for _, name := range []string{"ExcludeClipboardContentFromMonitorProcessing", "CanIncludeInClipboardHistory", "CanUploadToCloudClipboard"} {
			if data := clipRead(clipFormat(name)); len(data) < 4 || data[0] != 0 {
				t.Error("missing", name)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	clearSecretClipboard(token + 1)
	if got, _ := w32.GetClipboardText(); got != secret {
		t.Fatal("cleared by another copy's timer")
	}
	clearSecretClipboard(token)
	if got, _ := w32.GetClipboardText(); got != "" {
		t.Fatal("secret left on the clipboard")
	}
	if token, err = setSecretClipboard(secret); err != nil {
		t.Fatal(err)
	}
	if err := w32.SetClipboardText("later"); err != nil {
		t.Fatal(err)
	}
	clearSecretClipboard(token)
	if got, _ := w32.GetClipboardText(); got != "later" {
		t.Fatal("removed what the user copied later")
	}
}
