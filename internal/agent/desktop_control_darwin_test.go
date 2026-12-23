//go:build darwin && cgo

package agent

import (
	"testing"
	"time"
)

func TestMacDesktopControllerDefaults(t *testing.T) {
	if _, ok := DefaultDesktopController().(noopDesktopController); !ok {
		t.Fatal("tests must not control the host's ChatGPT")
	}
	ctrl, ok := newPlatformDesktopController().(*macDesktopController)
	if !ok || ctrl.GracefulTimeout < 15*time.Second {
		t.Fatalf("unexpected macOS controller: %#v", ctrl)
	}
	if left := ctrl.Starting(); left < 0 || left > desktopStart { // only looks
		t.Fatal("wrong time since the start", left)
	}
}
