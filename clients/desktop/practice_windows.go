//go:build practice

package main

import (
	"errors"
	"os/exec"
	"strings"
)

func practiceLoop(do func() int) int { return do() }

// practiceShot takes a picture of the whole screen: the window belongs to
// another process.
func practiceShot(_ signinWindow, name string) error {
	const script = `Add-Type -AssemblyName System.Windows.Forms, System.Drawing
$b = [System.Windows.Forms.Screen]::PrimaryScreen.Bounds
$i = New-Object System.Drawing.Bitmap $b.Width, $b.Height
[System.Drawing.Graphics]::FromImage($i).CopyFromScreen($b.Location, [System.Drawing.Point]::Empty, $b.Size)
$i.Save('FILE')`
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", strings.ReplaceAll(script, "FILE", strings.ReplaceAll(name+"-screen.png", "'", "''"))).CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return nil
}
