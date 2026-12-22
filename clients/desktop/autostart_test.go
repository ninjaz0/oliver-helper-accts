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

func TestSilentLoginBackend(t *testing.T) {
	f := &fakeAutostart{}
	var got []string
	b := silentLoginBackend{f, func(args []string) error {
		got = args
		f.on = true
		return nil
	}}
	a := backendAutostart{b: b}
	if err := a.setEnabled(true); err != nil || !f.on {
		t.Fatalf("enable: %v on=%v", err, f.on)
	}
	if len(got) != 1 || got[0] != silentLaunchArg {
		t.Fatalf("login entry args = %q, want [%q]", got, silentLaunchArg)
	}
	if f.enables != 0 {
		t.Fatal("plain Enable() must not be used: it writes the entry without the silent flag")
	}
	// Disable and status still go to the wrapped backend.
	if on, _ := a.enabled(); !on {
		t.Fatal("enabled() should report the wrapped state")
	}
	if err := a.setEnabled(false); err != nil || f.on || f.disables != 1 {
		t.Fatalf("disable: %v on=%v", err, f.on)
	}
}

func TestRefreshLoginEntry(t *testing.T) {
	newA := func(on bool) (*fakeAutostart, *int, autostarter) {
		f := &fakeAutostart{on: on}
		writes := 0
		return f, &writes, backendAutostart{b: silentLoginBackend{f, func([]string) error {
			writes++
			f.on = true
			return nil
		}}}
	}
	// An existing entry (possibly from an older build) is rewritten with the flag.
	if _, writes, a := newA(true); refreshLoginEntry(a) != nil || *writes != 1 {
		t.Errorf("enabled entry: writes = %d", *writes)
	}
	// A disabled entry is never turned back on.
	if f, writes, a := newA(false); refreshLoginEntry(a) != nil || *writes != 0 || f.on {
		t.Errorf("disabled entry: writes = %d on=%v", *writes, f.on)
	}
	// Status errors are reported, nothing is written.
	f, writes, a := newA(true)
	f.fail = errors.New("registry unavailable")
	if refreshLoginEntry(a) == nil || *writes != 0 {
		t.Errorf("status error: writes = %d", *writes)
	}
	if refreshLoginEntry(unsupportedAutostart{}) != nil {
		t.Error("unsupported autostart must be a no-op")
	}
}

func TestLoginItemReadFailureIsNotDisabled(t *testing.T) {
	if loginItemStatus(false, true, errAutostartUnsupported) != "unknown" || loginItemStatus(false, false, nil) != "unsupported" {
		t.Fatal("unavailable launch state reported as disabled")
	}
}
