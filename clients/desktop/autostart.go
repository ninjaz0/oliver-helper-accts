package main

import "errors"

// autostartBackend is satisfied by *application.AutostartManager (SMAppService on
// macOS 13+ bundles, HKCU\…\Run on Windows); tests use a fake.
type autostartBackend interface {
	Enable() error
	Disable() error
	IsEnabled() (bool, error)
}

// autostarter is the shell's launch-at-login control.
type autostarter interface {
	supported() bool
	enabled() (bool, error)
	setEnabled(on bool) error
}

var errAutostartUnsupported = errors.New("当前运行方式不支持开机自启")

type backendAutostart struct{ b autostartBackend }

func (a backendAutostart) supported() bool { return a.b != nil }

func (a backendAutostart) enabled() (bool, error) {
	if a.b == nil {
		return false, nil
	}
	return a.b.IsEnabled()
}

func (a backendAutostart) setEnabled(on bool) error {
	if a.b == nil {
		return errAutostartUnsupported
	}
	var err error
	if on {
		err = a.b.Enable()
	} else {
		err = a.b.Disable()
	}
	if err != nil {
		if on {
			return errors.New("无法开启开机自启")
		}
		return errors.New("无法关闭开机自启")
	}
	return nil
}

type unsupportedAutostart struct{}

func (unsupportedAutostart) supported() bool        { return false }
func (unsupportedAutostart) enabled() (bool, error) { return false, nil }
func (unsupportedAutostart) setEnabled(bool) error  { return errAutostartUnsupported }

// silentLoginBackend registers the login entry with silentLaunchArg so a login
// launch starts in the tray instead of popping the main panel (Windows Run key;
// SMAppService takes no arguments and is detected natively instead).
type silentLoginBackend struct {
	autostartBackend
	enableWithArgs func(args []string) error
}

func (b silentLoginBackend) Enable() error { return b.enableWithArgs([]string{silentLaunchArg}) }

// refreshLoginEntry rewrites an existing login entry so registrations made by
// older builds (without silentLaunchArg) stop opening the panel at login.
// A disabled or unsupported entry is left alone.
func refreshLoginEntry(a autostarter) error {
	if !a.supported() {
		return nil
	}
	on, err := a.enabled()
	if err != nil || !on {
		return err
	}
	return a.setEnabled(true)
}

func loginItemStatus(enabled, supported bool, err error) string {
	if !supported {
		return "unsupported"
	}
	if err != nil {
		return "unknown"
	}
	return systemLoginItemStatus(enabled)
}
