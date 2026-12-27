package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows tray behaviour: left click toggles the popover next to the notification
// area, right click opens a native context menu (打开主面板 / 设置… / 退出). The popover
// uses solid Graphite Tonal and DWM rounded corners (§7.1); it is placed with Win32
// monitor work areas so it works with the taskbar on any edge, multiple monitors and
// mixed DPI. Light and dark .ico sets follow the taskbar theme.
const (
	trayWindowOffset     = popoverMargin
	trayRightClickMenu   = true
	popoverAnchorsToTray = false
)

var (
	user32               = windows.NewLazySystemDLL("user32.dll")
	shcore               = windows.NewLazySystemDLL("shcore.dll")
	procGetCursorPos     = user32.NewProc("GetCursorPos")
	procMonitorFromPoint = user32.NewProc("MonitorFromPoint")
	procGetMonitorInfoW  = user32.NewProc("GetMonitorInfoW")
	procGetDpiForMonitor = shcore.NewProc("GetDpiForMonitor")
	procGetDpiForSystem  = user32.NewProc("GetDpiForSystem")
)

type winPoint struct{ X, Y int32 }

type winRect struct{ Left, Top, Right, Bottom int32 }

func (r winRect) toRect() rectI {
	return rectI{X: int(r.Left), Y: int(r.Top), W: int(r.Right - r.Left), H: int(r.Bottom - r.Top)}
}

type monitorInfo struct {
	CbSize    uint32
	RcMonitor winRect
	RcWork    winRect
	DwFlags   uint32
}

const (
	monitorDefaultToNearest = 2
	mdtEffectiveDPI         = 0
)

// popoverAnchor remembers the monitor point the popover was opened from, so later
// height changes re-anchor on the same monitor and taskbar edge.
type popoverAnchor struct {
	cursor winPoint
}

// popoverPhysicalBounds computes the popover rectangle in physical pixels. The first
// call (prev == nil) samples the cursor — the tray icon that was just clicked.
func popoverPhysicalBounds(dipW, dipH int, prev *popoverAnchor) (rectI, *popoverAnchor, bool) {
	anchor := prev
	if anchor == nil {
		var pt winPoint
		if r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt))); r == 0 {
			return rectI{}, nil, false
		}
		anchor = &popoverAnchor{cursor: pt}
	}
	mi, dpi, ok := monitorAt(anchor.cursor)
	if !ok {
		return rectI{}, nil, false
	}
	w, h := scaleDIP(dipW, dpi), scaleDIP(dipH, dpi)
	margin := scaleDIP(popoverMargin, dpi)
	rect, _ := placePopover(mi.RcMonitor.toRect(), mi.RcWork.toRect(), int(anchor.cursor.X), int(anchor.cursor.Y), w, h, margin)
	return rect, anchor, true
}

// monitorAt describes the monitor at a point, or the one nearest to it.
func monitorAt(pt winPoint) (mi monitorInfo, dpi uint32, ok bool) {
	// MonitorFromPoint takes a POINT by value; on every supported ABI (amd64, arm64)
	// the 8-byte struct is passed packed in one register.
	packed := uintptr(uint32(pt.X)) | uintptr(uint32(pt.Y))<<32
	mon, _, _ := procMonitorFromPoint.Call(packed, monitorDefaultToNearest)
	if mon == 0 {
		return mi, 0, false
	}
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	if r, _, _ := procGetMonitorInfoW.Call(mon, uintptr(unsafe.Pointer(&mi))); r == 0 {
		return mi, 0, false
	}
	return mi, monitorDPI(mon), true
}

// monitorDPI returns the effective DPI of mon (Windows 8.1+), falling back to the
// system DPI and finally 96.
func monitorDPI(mon uintptr) uint32 {
	if procGetDpiForMonitor.Find() == nil {
		var dx, dy uint32
		if hr, _, _ := procGetDpiForMonitor.Call(mon, mdtEffectiveDPI, uintptr(unsafe.Pointer(&dx)), uintptr(unsafe.Pointer(&dy))); hr == 0 && dx > 0 {
			return dx
		}
	}
	if procGetDpiForSystem.Find() == nil {
		if d, _, _ := procGetDpiForSystem.Call(); d > 0 {
			return uint32(d)
		}
	}
	return 96
}

// resizeKeepingTop is a macOS concern; Windows re-anchors via popoverPhysicalBounds.
func resizeKeepingTop(unsafe.Pointer, int, int) bool { return false }

// roundPopoverCorners is a macOS concern; DWM rounds the popover on Windows 11.
func roundPopoverCorners(unsafe.Pointer) {}

// SPI_GETCLIENTAREAANIMATION. A failed read disables optional motion.
func reduceTrayMotion() bool {
	var enabled int32
	ok, _, _ := user32.NewProc("SystemParametersInfoW").Call(0x1042, 0, uintptr(unsafe.Pointer(&enabled)), 0)
	return ok == 0 || enabled == 0
}
