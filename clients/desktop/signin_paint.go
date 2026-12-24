package main

import (
	"fmt"
	"math"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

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

// left draws the ring of a countdown, like the one beside the two-step code. It
// begins at the top, and share goes from 1 to 0.
func (p *picture) left(track, c rgb, line, share float64) {
	mid := float64(p.w) / 2
	r := mid - line/2 - .5
	band := func(x, y float64) float64 { return line/2 - math.Abs(math.Hypot(x-mid, y-mid)-r) }
	p.shape(track, band)
	p.shape(c, func(x, y float64) float64 {
		if math.Mod(math.Atan2(y-mid, x-mid)/(2*math.Pi)+1.25, 1) > share {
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

// coverSays is what the window says about a status, on every system.
type coverSays struct {
	Title, Detail string
	Bar           string  // above the page, when it shows
	Share         float64 // of the time that is left, negative without a countdown
	Urgent        bool
}

// coverState remembers when a countdown began, for its ring.
type coverState struct {
	signin.Status
	from time.Time
}

func (c *coverState) set(s signin.Status, now time.Time) {
	if s.Until > 0 && (c.Until == 0 || max(s.Until-c.Until, c.Until-s.Until) > 5000) {
		c.from = now
	}
	c.Status = s
}

func (c *coverState) says(now time.Time) coverSays {
	out := coverSays{Title: "正在登录", Detail: c.Note, Bar: c.Note, Share: -1}
	if out.Bar == "" {
		out.Bar = c.Step
	}
	switch {
	case c.Show == signin.ShowHole:
		out.Title, out.Detail = c.Note, ""
	case c.Show == signin.ShowError || c.Show == signin.ShowLate:
		out.Title = c.Step
	case c.Until > 0:
		left := max(time.UnixMilli(c.Until).Sub(now), 0)
		s := int(math.Ceil(left.Seconds()))
		out.Title, out.Detail = c.Step, fmt.Sprintf("还剩 %d:%02d", s/60, s%60)
		if c.Note != "" {
			out.Detail += "，" + c.Note
		}
		out.Urgent = s < 60
		if all := time.UnixMilli(c.Until).Sub(c.from); all > 0 {
			out.Share = min(left.Seconds()/all.Seconds(), 1)
		} else {
			out.Share = 0
		}
	case c.Note == "":
		out.Detail = c.Step
	}
	return out
}

func (c *coverState) covered() bool {
	return c.Show != signin.ShowCheck && c.Show != signin.ShowPage
}

// holeLayout is where things are while a part of the page shows through the cover.
type holeLayout struct {
	Width, Height int // of the window
	Left, Top     int // of the hole in it
}

func layoutHole(h signin.Rect) holeLayout {
	w := max(coverWidth, h.W+2*22)
	return holeLayout{Width: w, Height: 60 + h.H + 18 + 34 + 18, Left: (w - h.W) / 2, Top: 60}
}

// Sizes of the window in points of 1/96 inch.
const (
	coverWidth, coverHeight = 380, 168
	pageWidth               = 540
)
