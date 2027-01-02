package main

import (
	"encoding/base64"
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

// trayIconSet is everything SystemTray needs for one visual.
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

// A gauge is independent of the normal status colour. Its integer percentage
// is part of the icon cache key, never the raw reading or its timestamp.
const toneGauge = "gauge"

type trayVisual struct {
	tone    string
	percent int
}

func visualForTone(tone string) trayVisual {
	return trayVisual{tone: normalizeTone(tone)}
}

func (v trayVisual) panelImage() string {
	if v.tone != toneGauge && v.tone != toneYellow && v.tone != toneRed {
		return ""
	}
	img := v.draw(54, false, inkWhite, color.NRGBA{})
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(brand.PNG(img))
}

func (v trayVisual) draw(size int, mac bool, ink, dot color.NRGBA) image.Image {
	inset := 0
	if mac {
		inset = 4 // 18 pt inside the 22 pt status bar, at 2x
	}
	switch v.tone {
	case toneGauge:
		return brand.GaugeIcon(size, inset, v.percent, ink)
	case toneYellow, toneRed:
		if !mac {
			ink = brand.BadgeWarn
			if v.tone == toneRed {
				ink = brand.BadgeDanger
			}
		}
		return brand.AttentionIcon(size, inset, ink)
	}
	opts := brand.TrayOptions{Size: size, Ink: ink, Dot: dot}
	if mac {
		opts.Padding = 2
		opts.Dot = ink
	}
	if v.tone == toneGray {
		opts.Opacity = .55
	}
	return brand.TrayIcon(opts)
}

func (v trayVisual) render(platform string) trayIconSet {
	if platform == "mac" {
		return trayIconSet{Template: true, Icon: brand.PNG(v.draw(macTrayPixels, true, inkBlack, inkBlack))}
	}
	render := func(ink, dot color.NRGBA) []byte {
		imgs := make([]image.Image, 0, len(windowsTraySizes))
		for _, s := range windowsTraySizes {
			imgs = append(imgs, v.draw(s, false, ink, dot))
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
	switch v.tone {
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

// Keep a small working set even if the user visits every percentage.
// The platform is fixed for the lifetime of a shell.
const maxTrayIcons = 16

type trayIconCache map[trayVisual]trayIconSet

func (cache trayIconCache) get(frame trayVisual, platform string) trayIconSet {
	if set, ok := cache[frame]; ok {
		return set
	}
	if len(cache) >= maxTrayIcons {
		clear(cache)
	}
	set := frame.render(platform)
	cache[frame] = set
	return set
}
