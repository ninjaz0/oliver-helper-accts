package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const personalizeKey = `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`

// micaMinBuild is the first build with DWMWA_SYSTEMBACKDROP_TYPE (Windows 11 22H2);
// Wails only applies Mica from this build on (§7.1).
const micaMinBuild = 22621

var (
	dwmapi                    = windows.NewLazySystemDLL("dwmapi.dll")
	procDwmSetWindowAttribute = dwmapi.NewProc("DwmSetWindowAttribute")
)

func windowsBuild() uint32 {
	return windows.RtlGetVersion().BuildNumber
}

func readPersonalizeDWORD(name string, def uint64) uint64 {
	k, err := registry.OpenKey(registry.CURRENT_USER, personalizeKey, registry.QUERY_VALUE)
	if err != nil {
		return def
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue(name)
	if err != nil {
		return def
	}
	return v
}

// transparencyEnabled mirrors Settings → Personalization → Colors → Transparency effects.
func transparencyEnabled() bool { return readPersonalizeDWORD("EnableTransparency", 1) != 0 }

// appsUseDarkMode mirrors "Choose your default app mode".
func appsUseDarkMode() bool { return readPersonalizeDWORD("AppsUseLightTheme", 1) == 0 }

// detectBackdrop: the tray popover is always solid Graphite Tonal (final decision in
// §7.1); settings and login use Mica on Windows 11 22H2+ while transparency effects
// are on, and solid elsewhere.
func detectBackdrop(window string) string {
	if window == windowPopover {
		return backdropSolid
	}
	if windowsBuild() >= micaMinBuild && transparencyEnabled() {
		return backdropTranslucent
	}
	return backdropSolid
}

// applyNativeTheme switches the title bar and Mica tint with
// DWMWA_USE_IMMERSIVE_DARK_MODE (20; 19 before build 18985).
func applyNativeTheme(theme string, handles []unsafe.Pointer) {
	dark := theme == "dark" || (theme != "light" && appsUseDarkMode())
	attr := uintptr(20)
	if windowsBuild() < 18985 {
		attr = 19
	}
	var v int32
	if dark {
		v = 1
	}
	for _, h := range handles {
		if h == nil {
			continue
		}
		procDwmSetWindowAttribute.Call(uintptr(h), attr, uintptr(unsafe.Pointer(&v)), unsafe.Sizeof(v))
	}
}

// watchAccessibility reports changes of the "Transparency effects" setting.
func watchAccessibility(stop <-chan struct{}, onChange func()) {
	pollAccessibility(stop, transparencyEnabled, onChange)
}
