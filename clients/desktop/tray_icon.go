package main

import (
	"image"
	"image/color"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
)

// Tray tones produced by agent.SnapshotView.TrayTone.
const (
	toneGray   = "gray"   // not signed in / offline
	toneBlue   = "blue"   // online, shared account
	toneGreen  = "green"  // online, exclusive account in use
	toneYellow = "yellow" // needs attention (paused, returning, cert expired, …)
	toneRed    = "red"    // revoked
)

// trayIconSet is everything SystemTray needs for one tone.
type trayIconSet struct {
	// Template marks Icon as a macOS template image (alpha only, tinted by the menu bar).
	Template bool
	// Icon is the PNG (macOS) or multi-size .ico (Windows) for light menu bars/taskbars.
	Icon []byte
	// DarkIcon is the Windows variant for dark taskbars (nil on macOS).
	DarkIcon []byte
}

// macTrayPixels is 22 pt (status bar thickness, which Wails sizes the image to) @2x.
const macTrayPixels = 44

// windowsTraySizes cover SM_CXSMICON at 100–400 % scaling; Wails picks the best entry.
var windowsTraySizes = []int{16, 20, 24, 32, 40, 48, 64}

var (
	inkBlack     = color.NRGBA{0x00, 0x00, 0x00, 0xFF}
	inkWhite     = color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF}
	inkTaskLight = color.NRGBA{0x1B, 0x1F, 0x27, 0xFF} // glyph on a light taskbar
	dotGreenLt   = color.NRGBA{0x05, 0x96, 0x69, 0xFF}
	dotGreenDk   = color.NRGBA{0x34, 0xD3, 0x99, 0xFF}
)

// normalizeTone maps unknown tones to gray.
func normalizeTone(tone string) string {
	switch tone {
	case toneBlue, toneGreen, toneYellow, toneRed:
		return tone
	default:
		return toneGray
	}
}

// toneBadge returns the §3.2 overlay colour for abnormal tones.
func toneBadge(tone string) color.NRGBA {
	switch tone {
	case toneYellow:
		return brand.BadgeWarn
	case toneRed:
		return brand.BadgeDanger
	}
	return color.NRGBA{}
}

// renderTrayIcons builds the icon set for a tone on a platform ("mac", "windows",
// anything else). darkMenuBar only matters for non-template macOS badges.
func renderTrayIcons(tone, platform string, darkMenuBar bool) trayIconSet {
	tone = normalizeTone(tone)
	badge := toneBadge(tone)
	opacity := 0.0
	if tone == toneGray {
		opacity = 0.55
	}
	if platform == "mac" {
		if badge == (color.NRGBA{}) {
			return trayIconSet{
				Template: true,
				Icon: brand.PNG(brand.TrayIcon(brand.TrayOptions{
					Size: macTrayPixels, Padding: 2, Ink: inkBlack, Opacity: opacity,
				})),
			}
		}
		ink := inkBlack
		if darkMenuBar {
			ink = inkWhite
		}
		return trayIconSet{
			Icon: brand.PNG(brand.TrayIcon(brand.TrayOptions{
				Size: macTrayPixels, Padding: 2, Ink: ink, Badge: badge,
			})),
		}
	}

	render := func(ink, dot color.NRGBA) []byte {
		imgs := make([]image.Image, 0, len(windowsTraySizes))
		for _, s := range windowsTraySizes {
			imgs = append(imgs, brand.TrayIcon(brand.TrayOptions{
				Size: s, Ink: ink, Dot: dot, Opacity: opacity, Badge: badge,
			}))
		}
		if platform != "windows" {
			return brand.PNG(imgs[3]) // 32 px PNG for generic trays
		}
		ico, err := brand.EncodeICO(imgs)
		if err != nil {
			return brand.PNG(imgs[3])
		}
		return ico
	}
	var dotLight, dotDark color.NRGBA
	switch tone {
	case toneBlue:
		dotLight, dotDark = brand.DotCobalt, brand.DotCobalt
	case toneGreen:
		dotLight, dotDark = dotGreenLt, dotGreenDk
	}
	return trayIconSet{
		Icon:     render(inkTaskLight, dotLight),
		DarkIcon: render(inkWhite, dotDark),
	}
}
