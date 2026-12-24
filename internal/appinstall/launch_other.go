//go:build !darwin && !windows

package appinstall

import "errors"

func launchApp(string) error { return errors.New("not on this system") }
