//go:build !windows && (!darwin || !cgo)

package agent

import (
	"errors"
	"runtime"
)

func newPlatformDesktopController() DesktopController {
	if runtime.GOOS == "darwin" {
		return unsupportedDesktopController{}
	}
	return noopDesktopController{}
}

// unsupportedDesktopController is for a Mac build without cgo. It can see a
// running app but not ask it to quit, so the login must not change either.
type unsupportedDesktopController struct{}

func (unsupportedDesktopController) StopRunning(bool) ([]DesktopApp, error) {
	return nil, errors.New("此版本不支持自动退出桌面应用")
}
func (unsupportedDesktopController) Relaunch([]DesktopApp) error {
	return errors.New("此版本不支持自动打开桌面应用")
}
