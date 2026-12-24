package main

import "math"

// The cover of the sign-in window on Windows is made of system controls, which
// people can reach with the keyboard and a screen reader. What those cannot
// draw, round corners and the turning ring, is painted here, pixel by pixel.

type rgb uint32 // 0xRRGGBB, as in web/tokens.css

type coverColours struct{ plate, ink, soft, edge, button, bar, warn rgb }

const accentColour rgb = 0x2563EB

func coverTheme(dark bool) coverColours {
	if dark {
		return coverColours{plate: 0x191C24, ink: 0xEEF1F6, soft: 0xA9B2C2, edge: 0x363C49, button: 0x20242E, bar: 0x3A3222, warn: 0xFBBF24}
	}
	return coverColours{plate: 0xFFFFFF, ink: 0x11141A, soft: 0x4B5565, edge: 0xDDE2EA, button: 0xFFFFFF, bar: 0xF7ECE6, warn: 0x92400E}
}

// picture is a small image of opaque pixels, the top row first.
type picture struct {
	w, h int
	pix  []uint32 // 0x00RRGGBB, which is how Windows takes them
}

func newPicture(w, h int, ground rgb) *picture {
	p := &picture{w: w, h: h, pix: make([]uint32, w*h)}
	for i := range p.pix {
		p.pix[i] = uint32(ground)
	}
	return p
}

// mix lays a colour over a pixel. share goes from 0 to 1.
func (p *picture) mix(x, y int, c rgb, share float64) {
	if share <= 0 {
		return
	}
	share = min(share, 1)
	old, out := p.pix[y*p.w+x], uint32(0)
	for shift := 0; shift < 24; shift += 8 {
		a, b := float64(old>>shift&255), float64(uint32(c)>>shift&255)
		out |= uint32(math.Round(a+(b-a)*share)) << shift
	}
	p.pix[y*p.w+x] = out
}

// shape fills all points that are inside: depth says how far, in pixels.
func (p *picture) shape(c rgb, depth func(x, y float64) float64) {
	for y := range p.h {
		for x := range p.w {
			p.mix(x, y, c, depth(float64(x)+.5, float64(y)+.5)+.5)
		}
	}
}

// button fills the picture with a rounded button.
func (p *picture) button(fill, edge rgb, radius, line float64) {
	inside := func(inset float64) func(x, y float64) float64 {
		w, h, r := float64(p.w)/2, float64(p.h)/2, radius-inset
		return func(x, y float64) float64 {
			dx, dy := math.Abs(x-w)-(w-inset-r), math.Abs(y-h)-(h-inset-r)
			return r - math.Hypot(max(dx, 0), max(dy, 0)) - min(max(dx, dy), 0)
		}
	}
	p.shape(edge, inside(0))
	p.shape(fill, inside(line))
}

// ring draws the turning ring. turn goes from 0 to 1.
func (p *picture) ring(track, c rgb, line, turn float64) {
	mid := float64(p.w) / 2
	r := mid - line/2 - .5
	band := func(x, y float64) float64 { return line/2 - math.Abs(math.Hypot(x-mid, y-mid)-r) }
	p.shape(track, band)
	p.shape(c, func(x, y float64) float64 {
		at := math.Mod(math.Atan2(y-mid, x-mid)/(2*math.Pi)+2-turn, 1)
		if at > .25 {
			return -1
		}
		return band(x, y)
	})
}

// alert draws a disc with an exclamation mark.
func (p *picture) alert(c, mark rgb) {
	mid, r := float64(p.w)/2, float64(p.w)/2-.5
	p.shape(c, func(x, y float64) float64 { return r - math.Hypot(x-mid, y-mid) })
	half := r / 8
	p.shape(mark, func(x, y float64) float64 {
		return min(half-math.Abs(x-mid), r*.38-math.Abs(y-mid+r*.18))
	})
	p.shape(mark, func(x, y float64) float64 { return half*1.25 - math.Hypot(x-mid, y-mid-r*.52) })
}

// Sizes of the window in points of 1/96 inch.
const (
	coverWidth, coverHeight = 380, 168
	pageWidth               = 540
)
