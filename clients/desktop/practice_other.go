//go:build practice && !(darwin && cgo) && !windows

package main

import "errors"

func practiceLoop(do func() int) int { return do() }

func practiceShot(signinWindow, string) error { return errors.New("only on macOS") }
