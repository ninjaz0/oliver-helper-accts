//go:build practice && !(darwin && cgo) && !windows

package main

import (
	"errors"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

func practiceLoop(do func() int) int { return do() }

func practiceShown(signinWindow) bool { return true }

func practiceShot(signinWindow, string) error { return errors.New("only on macOS") }

// practiceClick is left to the person in front of the window.
func practiceClick(signinWindow, signin.Rect) bool { return true }
