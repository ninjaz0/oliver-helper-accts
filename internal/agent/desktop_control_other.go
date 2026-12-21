//go:build !darwin || !cgo

package agent

import "errors"

// Never translate a normal desktop quit into TerminateProcess on Windows.
func (*MacDesktopController) StopRunning() ([]DesktopApp, error) {
	return nil, errors.New("此平台不支持自动退出桌面应用")
}
func (*MacDesktopController) Relaunch([]DesktopApp) error {
	return errors.New("此平台不支持自动打开桌面应用")
}
