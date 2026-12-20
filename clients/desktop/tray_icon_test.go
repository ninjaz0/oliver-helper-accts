package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/clients/desktop/internal/brand"
)

func decodePNG(t *testing.T, b []byte) *image.NRGBA {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("not a PNG: %v", err)
	}
	n, ok := img.(*image.NRGBA)
	if !ok {
		t.Fatalf("PNG decoded as %T, want NRGBA", img)
	}
	return n
}

// hasColor reports whether any fully opaque pixel matches c within ±2 per channel.
func hasColor(img *image.NRGBA, c color.NRGBA) bool {
	near := func(a, b uint8) bool { d := int(a) - int(b); return d >= -2 && d <= 2 }
	for i := 0; i+3 < len(img.Pix); i += 4 {
		p := img.Pix[i : i+4]
		if p[3] == 0xFF && near(p[0], c.R) && near(p[1], c.G) && near(p[2], c.B) {
			return true
		}
	}
	return false
}

func maxAlpha(img *image.NRGBA) uint8 {
	var m uint8
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] > m {
			m = img.Pix[i]
		}
	}
	return m
}

var allTones = []string{toneGray, toneBlue, toneGreen, toneYellow, toneRed}

func TestTrayIconsMac(t *testing.T) {
	for _, tone := range append(allTones, "bogus", "") {
		for _, dark := range []bool{false, true} {
			set := renderTrayIcons(tone, "mac", dark)
			if set.DarkIcon != nil {
				t.Errorf("%s: macOS has no separate dark icon", tone)
			}
			img := decodePNG(t, set.Icon)
			if b := img.Bounds(); b.Dx() != macTrayPixels || b.Dy() != macTrayPixels {
				t.Errorf("%s: %v, want %dx%d", tone, b, macTrayPixels, macTrayPixels)
			}
			abnormal := tone == toneYellow || tone == toneRed
			if set.Template == abnormal {
				t.Errorf("%s: template=%v (badged icons must keep their colour)", tone, set.Template)
			}
			if set.Template && hasColor(img, brand.BadgeWarn) {
				t.Errorf("%s: template image carries colour", tone)
			}
			if c := img.NRGBAAt(0, 0); c.A != 0 {
				t.Errorf("%s: corner not transparent: %v", tone, c)
			}
		}
	}
	gray := decodePNG(t, renderTrayIcons(toneGray, "mac", false).Icon)
	blue := decodePNG(t, renderTrayIcons(toneBlue, "mac", false).Icon)
	if a, b := maxAlpha(gray), maxAlpha(blue); a >= b || a < 100 {
		t.Errorf("idle glyph alpha %d should be dimmed relative to %d", a, b)
	}
	if !hasColor(decodePNG(t, renderTrayIcons(toneYellow, "mac", true).Icon), brand.BadgeWarn) {
		t.Error("yellow tone lacks the warn badge")
	}
	red := decodePNG(t, renderTrayIcons(toneRed, "mac", true).Icon)
	if !hasColor(red, brand.BadgeDanger) || !hasColor(red, inkWhite) {
		t.Error("red tone on a dark menu bar needs a white glyph and a danger badge")
	}
	if !hasColor(decodePNG(t, renderTrayIcons(toneRed, "mac", false).Icon), inkBlack) {
		t.Error("red tone on a light menu bar needs a black glyph")
	}
}

func TestTrayIconsWindows(t *testing.T) {
	for _, tone := range append(allTones, "bogus") {
		set := renderTrayIcons(tone, "windows", false)
		if set.Template {
			t.Errorf("%s: Windows icons are never templates", tone)
		}
		for name, ico := range map[string][]byte{"light": set.Icon, "dark": set.DarkIcon} {
			entries, err := brand.ParseICO(ico)
			if err != nil {
				t.Fatalf("%s/%s: %v", tone, name, err)
			}
			if len(entries) != len(windowsTraySizes) {
				t.Fatalf("%s/%s: %d entries, want %d", tone, name, len(entries), len(windowsTraySizes))
			}
			for i, e := range entries {
				if e.Width != windowsTraySizes[i] || e.Height != windowsTraySizes[i] {
					t.Errorf("%s/%s entry %d is %dx%d", tone, name, i, e.Width, e.Height)
				}
			}
		}
		if bytes.Equal(set.Icon, set.DarkIcon) {
			t.Errorf("%s: light and dark taskbar icons are identical", tone)
		}
	}
}

func TestTrayIconsOtherPlatforms(t *testing.T) {
	dot := func(tone string, dark bool) *image.NRGBA {
		set := renderTrayIcons(tone, "linux", false)
		b := set.Icon
		if dark {
			b = set.DarkIcon
		}
		img := decodePNG(t, b)
		if img.Bounds().Dx() != 32 {
			t.Fatalf("%s: generic tray icon is %v, want 32 px", tone, img.Bounds())
		}
		return img
	}
	if !hasColor(dot(toneBlue, false), brand.DotCobalt) || !hasColor(dot(toneBlue, true), brand.DotCobalt) {
		t.Error("blue tone lacks the cobalt dot")
	}
	if !hasColor(dot(toneGreen, false), dotGreenLt) || !hasColor(dot(toneGreen, true), dotGreenDk) {
		t.Error("green tone lacks the green dot")
	}
	if !hasColor(dot(toneYellow, false), brand.BadgeWarn) || !hasColor(dot(toneRed, true), brand.BadgeDanger) {
		t.Error("abnormal tones lack their badge")
	}
	if hasColor(dot(toneGray, false), inkTaskLight) {
		t.Error("gray tone should be dimmed, not fully opaque")
	}
}

func TestNormalizeTone(t *testing.T) {
	for in, want := range map[string]string{
		"blue": "blue", "green": "green", "yellow": "yellow", "red": "red",
		"gray": "gray", "": "gray", "purple": "gray", "BLUE": "gray",
	} {
		if got := normalizeTone(in); got != want {
			t.Errorf("normalizeTone(%q) = %q, want %q", in, got, want)
		}
	}
}
