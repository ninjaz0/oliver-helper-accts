package main

import (
	"errors"
	"testing"
)

type fakeAutostart struct {
	on       bool
	fail     error
	enables  int
	disables int
}

func (f *fakeAutostart) Enable() error {
	f.enables++
	if f.fail != nil {
		return f.fail
	}
	f.on = true
	return nil
}

func (f *fakeAutostart) Disable() error {
	f.disables++
	if f.fail != nil {
		return f.fail
	}
	f.on = false
	return nil
}

func (f *fakeAutostart) IsEnabled() (bool, error) { return f.on, f.fail }

func TestBackendAutostart(t *testing.T) {
	f := &fakeAutostart{}
	a := backendAutostart{b: f}
	if !a.supported() {
		t.Fatal("backend autostart should be supported")
	}
	if err := a.setEnabled(true); err != nil || !f.on || f.enables != 1 {
		t.Fatalf("enable: %v on=%v", err, f.on)
	}
	if on, err := a.enabled(); err != nil || !on {
		t.Fatalf("enabled() = %v, %v", on, err)
	}
	if err := a.setEnabled(false); err != nil || f.on || f.disables != 1 {
		t.Fatalf("disable: %v on=%v", err, f.on)
	}

	// Platform errors become user-facing copy (no raw OS errors in the UI).
	f.fail = errors.New("SMAppService: Operation not permitted")
	if err := a.setEnabled(true); err == nil || err.Error() != "无法开启开机自启" {
		t.Errorf("enable failure = %v", err)
	}
	if err := a.setEnabled(false); err == nil || err.Error() != "无法关闭开机自启" {
		t.Errorf("disable failure = %v", err)
	}
}

func TestUnsupportedAutostart(t *testing.T) {
	for _, a := range []autostarter{backendAutostart{}, unsupportedAutostart{}} {
		if a.supported() {
			t.Errorf("%T should be unsupported", a)
		}
		if on, err := a.enabled(); on || err != nil {
			t.Errorf("%T enabled() = %v, %v", a, on, err)
		}
		if err := a.setEnabled(true); !errors.Is(err, errAutostartUnsupported) {
			t.Errorf("%T setEnabled = %v", a, err)
		}
	}
}
