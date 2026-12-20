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
