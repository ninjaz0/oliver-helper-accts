package brand

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
)

// Brand colours (docs/desktop-ui-design.md §3).
var (
	TileTop    = color.NRGBA{0x1E, 0x20, 0x28, 0xFF}
	TileBottom = color.NRGBA{0x11, 0x13, 0x18, 0xFF}
	RingWhite  = color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF}
	DotCobalt  = color.NRGBA{0x3B, 0x82, 0xF6, 0xFF}

	// Tray badge colours (§3.2).
	BadgeWarn   = color.NRGBA{0xF5, 0x9E, 0x0B, 0xFF}
	BadgeDanger = color.NRGBA{0xEF, 0x44, 0x44, 0xFF}
)

// The brand mark lives on a 64-unit grid (web/favicon.svg):
//
//	<rect width="64" height="64" rx="15"/>
//	<circle cx="24" cy="32" r="10" stroke-width="6"/>   ring
//	<circle cx="45.5" cy="32" r="5.5"/>                 dot
const (
	markGrid     = 64.0
	markTileR    = 15.0
	markRingCX   = 24.0
	markRingCY   = 32.0
	markRingR    = 10.0
	markRingW    = 6.0
	markDotCX    = 45.5
	markDotCY    = 32.0
	markDotR     = 5.5
	macIconInset = 100.0 / 1024.0 // Apple macOS icon grid: 824 pt artwork on a 1024 canvas
	macIconShape = 824.0 / 1024.0
)

// drawMark paints ring + dot for a tile whose top-left is (ox, oy) and side is side px.
func drawMark(c *canvas, ox, oy, side float64) {
	u := side / markGrid
	c.fill(ring(ox+markRingCX*u, oy+markRingCY*u, markRingR*u, markRingW*u), solid(RingWhite))
	c.fill(circle(ox+markDotCX*u, oy+markDotCY*u, markDotR*u), solid(DotCobalt))
}

// TileIcon renders the full-bleed rounded brand tile used for Windows .ico files and
// generic PNG icons (identical geometry to web/favicon.svg).
func TileIcon(size int) *image.NRGBA {
	s := float64(size)
	c := newCanvas(size, size)
	c.fill(roundRect(0, 0, s, s, markTileR*s/markGrid), verticalGradient(TileTop, TileBottom, 0, s))
	drawMark(c, 0, 0, s)
	return c.image()
}

// MacIcon renders the macOS app icon on Apple's icon grid: an 824/1024 superellipse
// ("squircle") with a soft drop shadow, the brand gradient and the ring + dot mark.
func MacIcon(size int) *image.NRGBA {
	s := float64(size)
	c := newCanvas(size, size)
	side := s * macIconShape
	ox := s * macIconInset
	oy := s * macIconInset
	cx, cy := ox+side/2, oy+side/2

	// Shadow: Gaussian falloff of a rounded rectangle approximating the squircle.
	if size >= 32 {
		sigma := s * 10.0 / 1024.0
		offset := s * 8.0 / 1024.0
		rr := roundRect(ox, oy+offset, ox+side, oy+side+offset, side*0.225)
		c.fillCoverage(func(x, y float64) float64 {
			d := rr(x, y)
			return 0.28 * 0.5 * math.Erfc(d/(sigma*math.Sqrt2))
		}, solid(color.NRGBA{0, 0, 0, 0xFF}))
	}
	c.fillCoverage(squircleCoverage(cx, cy, side/2, 5), verticalGradient(TileTop, TileBottom, oy, oy+side))
	drawMark(c, ox, oy, side)
	return c.image()
}

// TrayOptions describes one menu-bar / notification-area glyph.
//
// The glyph is the 18-unit template from §3.2 — ring (cx 6.75, cy 9, r 3.5, stroke 2)
// plus dot (cx 13.5, cy 9, r 2) — without the tile.
type TrayOptions struct {
	// Size is the output edge in pixels.
	Size int
	// Padding is extra empty space (in 18-unit glyph units) on every side, e.g. 2 to
	// centre an 18 pt glyph inside the 22 pt macOS status bar thickness.
	Padding float64
	// Ink colours the ring (and dot unless Dot is set).
	Ink color.NRGBA
	// Dot overrides the dot colour (zero value = Ink).
	Dot color.NRGBA
	// Opacity scales the glyph alpha (0 = 1.0); used for the idle/offline state.
	Opacity float64
	// Badge, when non-zero, draws the 4 px status dot in the bottom-right corner with
	// a 1-unit knockout so it reads on any background.
	Badge color.NRGBA
}

const (
	trayGrid   = 18.0
	trayRingCX = 6.75
	trayRingCY = 9.0
	trayRingR  = 3.5
	trayRingW  = 2.0
	trayDotCX  = 13.5
	trayDotCY  = 9.0
	trayDotR   = 2.0
	// Badge: 4 px (r 2) dot tucked into the bottom-right corner.
	trayBadgeCX = 15.5
	trayBadgeCY = 15.0
	trayBadgeR  = 2.0
	trayBadgeKO = 1.0
)

// TrayIcon renders the tray glyph described by o.
func TrayIcon(o TrayOptions) *image.NRGBA {
	s := float64(o.Size)
	c := newCanvas(o.Size, o.Size)
	u := s / (trayGrid + 2*o.Padding)
	off := o.Padding * u
	at := func(v float64) float64 { return off + v*u }

	ink := o.Ink
	dot := o.Dot
	if dot == (color.NRGBA{}) {
		dot = ink
	}
	if o.Opacity > 0 && o.Opacity < 1 {
		ink.A = uint8(math.Round(float64(ink.A) * o.Opacity))
		dot.A = uint8(math.Round(float64(dot.A) * o.Opacity))
	}
	c.fill(ring(at(trayRingCX), at(trayRingCY), trayRingR*u, trayRingW*u), solid(ink))
	c.fill(circle(at(trayDotCX), at(trayDotCY), trayDotR*u), solid(dot))
	if o.Badge != (color.NRGBA{}) {
		c.erase(circle(at(trayBadgeCX), at(trayBadgeCY), (trayBadgeR+trayBadgeKO)*u))
		c.fill(circle(at(trayBadgeCX), at(trayBadgeCY), trayBadgeR*u), solid(o.Badge))
	}
	return c.image()
}

// PNG encodes img with the default compression.
func PNG(img image.Image) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err) // encoding an in-memory NRGBA image cannot fail
	}
	return buf.Bytes()
}
