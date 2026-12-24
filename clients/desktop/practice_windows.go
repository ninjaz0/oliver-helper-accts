//go:build practice

package main

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"unsafe"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
	"golang.org/x/sys/windows"
)

func practiceLoop(do func() int) int { return do() }

// practiceShot takes a picture of the whole screen: the window belongs to
// another process.
func practiceShot(w signinWindow, name string) error {
	const script = `Add-Type -AssemblyName System.Windows.Forms, System.Drawing
$b = [System.Windows.Forms.Screen]::PrimaryScreen.Bounds
$i = New-Object System.Drawing.Bitmap $b.Width, $b.Height
[System.Drawing.Graphics]::FromImage($i).CopyFromScreen($b.Location, [System.Drawing.Point]::Empty, $b.Size)
$i.Save('FILE')`
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", strings.ReplaceAll(script, "FILE", strings.ReplaceAll(name+"-screen.png", "'", "''"))).CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	if child, ok := w.(*signinChild); ok {
		return onScreen(uint32(child.cmd.Process.Pid))
	}
	return nil
}

// onScreen checks that no part of a window is off the screen. Its title shows
// how far the sign-in is, and the window cannot be moved without it.
func onScreen(pid uint32) (problem error) {
	rectOf := user32.NewProc("GetWindowRect")
	found := false
	look := windows.NewCallback(func(h windows.HWND, _ uintptr) uintptr {
		var owner uint32
		var r winRect
		if _, err := windows.GetWindowThreadProcessId(h, &owner); err != nil || owner != pid || !windows.IsWindowVisible(h) {
			return 1
		}
		if ok, _, _ := rectOf.Call(uintptr(h), uintptr(unsafe.Pointer(&r))); ok == 0 || r.Right-r.Left < 300 {
			return 1
		}
		found = true
		got := r.toRect()
		screen, _, ok := monitorAt(winPoint{r.Left + int32(got.W/2), r.Top + int32(got.H/2)})
		if work := screen.RcWork.toRect(); !ok || got.X < work.X || got.Y < work.Y || got.right() > work.right() || got.bottom() > work.bottom() {
			problem = fmt.Errorf("the window %+v is not inside the free part of the screen %+v", got, work)
		}
		return 1
	})
	if err := windows.EnumWindows(look, nil); err != nil {
		return err
	}
	if !found {
		return errors.New("the window is not on the screen")
	}
	return problem
}

// practiceWindow finds the window of the other process, if it is on the screen.
func practiceWindow(w signinWindow) (main uintptr) {
	child, ok := w.(*signinChild)
	if !ok {
		return 0
	}
	practiceLook.Lock()
	defer practiceLook.Unlock()
	practiceLook.pid, practiceLook.found = uint32(child.cmd.Process.Pid), 0
	if windows.EnumWindows(practiceEach, nil) != nil {
		return 0
	}
	return practiceLook.found
}

// Go can only make a limited number of these, so all looks share one.
var practiceEach = windows.NewCallback(func(h windows.HWND, _ uintptr) uintptr {
	var owner uint32
	var r winRect
	if _, err := windows.GetWindowThreadProcessId(h, &owner); err != nil || owner != practiceLook.pid || !windows.IsWindowVisible(h) {
		return 1
	}
	if uRect.Call(uintptr(h), uintptr(unsafe.Pointer(&r))); r.Right-r.Left >= 300 {
		practiceLook.found = uintptr(h)
	}
	return 1
})

var practiceLook struct {
	sync.Mutex
	pid   uint32
	found uintptr
}

func practiceShown(w signinWindow) bool { return practiceWindow(w) != 0 }

// practiceClick clicks into the hole of the cover like somebody with a mouse. It
// is for the button of this program's own practice page.
func practiceClick(w signinWindow, hole signin.Rect) bool {
	main := practiceWindow(w)
	if main == 0 {
		return false
	}
	dpi, _, _ := uDPI.Call(main)
	l := layoutHole(hole)
	at := winPoint{int32(scaleDIP(l.Left+hole.W/2, uint32(dpi))), int32(scaleDIP(l.Top+hole.H/2, uint32(dpi)))}
	user32.NewProc("ClientToScreen").Call(main, uintptr(unsafe.Pointer(&at)))
	user32.NewProc("SetCursorPos").Call(uintptr(at.X), uintptr(at.Y))
	press := user32.NewProc("mouse_event")
	press.Call(0x2, 0, 0, 0, 0)
	press.Call(0x4, 0, 0, 0, 0)
	fmt.Println("  点了一下小框")
	return true
}
