//go:build darwin && cgo && practice

package main

/*
#include <stdlib.h>
#include "practice_darwin.h"
*/
import "C"

import (
	"errors"
	"runtime"
	"unsafe"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

func init() { runtime.LockOSThread() } // AppKit needs the first thread

// practiceLoop runs the application, which windows need, while do works.
func practiceLoop(do func() int) int {
	code := 1
	go func() {
		code = do()
		C.acctsPracticeStop()
	}()
	C.acctsPracticeRun()
	return code
}

// practiceShown: there it is on the screen before its page begins to load.
func practiceShown(signinWindow) bool { return true }

func practiceShot(w signinWindow, name string) error {
	mac, ok := w.(*macSignin)
	if !ok {
		return errNoSigninWindow
	}
	mac.mu.Lock()
	native := mac.native
	mac.mu.Unlock()
	if native == nil {
		return errNoSigninWindow
	}
	base := C.CString(name)
	defer C.free(unsafe.Pointer(base))
	if C.acctsPracticeShot(native, base) == 0 {
		return errors.New("the window could not be drawn")
	}
	return nil
}

// practiceClick is left to the person in front of the window.
func practiceClick(signinWindow, signin.Rect) bool { return true }
