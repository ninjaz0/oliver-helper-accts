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

type rgb uint32 // 0xRRGGBB

// coverColours are those of the client, see web/tokens.css. Where a token lets
// something shine through, this is what comes of it on the canvas.
type coverColours struct {
	canvas, ink, soft, track rgb
	button, press, edge      rgb // the quiet button
	warn, warnFill, warnTile rgb
	tile                     rgb // of the brand mark
}

const (
	accentColour rgb = 0x2563EB
	accentPress  rgb = 0x1E40AF
)

func coverTheme(dark bool) coverColours {
	if dark {
		return coverColours{canvas: 0x111318, ink: 0xEEF1F6, soft: 0xA9B2C2, track: 0x292E3A, button: 0x191C24, press: 0x292E3A, edge: 0x1F2126,
			warn: 0xFBBF24, warnFill: 0xFBBF24, warnTile: 0x322B1A, tile: 0x2A2F3A}
	}
	return coverColours{canvas: 0xF4F6F9, ink: 0x11141A, soft: 0x4B5565, track: 0xE2E6EE, button: 0xFFFFFF, press: 0xE2E6EE, edge: 0xE9EBEF,
		warn: 0x92400E, warnFill: 0xB45309, warnTile: 0xEEE6E1, tile: 0x18181B}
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

// round is a rectangle with round corners, some pixels in from the edge.
func (p *picture) round(radius, inset float64) func(x, y float64) float64 {
	w, h, r := float64(p.w)/2, float64(p.h)/2, radius-inset
	return func(x, y float64) float64 {
		dx, dy := math.Abs(x-w)-(w-inset-r), math.Abs(y-h)-(h-inset-r)
		return r - math.Hypot(max(dx, 0), max(dy, 0)) - min(max(dx, dy), 0)
	}
}

// button fills the picture with a rounded button.
func (p *picture) button(fill, edge rgb, radius, line float64) {
	p.shape(edge, p.round(radius, 0))
	p.shape(fill, p.round(radius, line))
}

// meter draws a bar that is filled from the left. share goes from 0 to 1.
func (p *picture) meter(track, c rgb, share float64) {
	r := float64(p.h) / 2
	all := p.round(r, 0)
	p.shape(track, all)
	if share <= 0 {
		return
	}
	end := max(float64(p.w)*min(share, 1), 2*r)
	p.shape(c, func(x, y float64) float64 { return min(all(x, y), r-math.Hypot(max(x-end+r, 0), y-r)) })
}

// brand draws the mark of this program, see i-brand in icons.svg.
func (p *picture) brand(tile rgb) {
	k := float64(p.w) / 64
	p.shape(tile, p.round(15*k, 0))
	p.shape(0xFFFFFF, func(x, y float64) float64 { return 3*k - math.Abs(math.Hypot(x-24*k, y-32*k)-10*k) })
	p.shape(0x3B82F6, func(x, y float64) float64 { return 5.5*k - math.Hypot(x-45.5*k, y-32*k) })
}

// alert takes the place of the mark when something went wrong.
func (p *picture) alert(tile, mark rgb) {
	k := float64(p.w) / 64
	p.shape(tile, p.round(15*k, 0))
	p.shape(mark, func(x, y float64) float64 {
		return 2.6*k - math.Hypot(x-32*k, max(y-35*k, 20*k-y, 0))
	})
	p.shape(mark, func(x, y float64) float64 { return 3.2*k - math.Hypot(x-32*k, y-44*k) })
}

// signinProgress is how far a sign-in is at each step. A step that is not here
// leaves the bar where it is.
var signinProgress = map[string]float64{
	signin.StepEmail: .2, signin.StepUsePassword: .28, signin.StepPassword: .42, signin.StepUseMail: .48, signin.StepMailWait: .54, signin.StepMail: .58,
	signin.StepChoose: .64, signin.StepCode: .7, signin.StepSkip: .78, signin.StepNext: .8, signin.StepConsent: .86, signin.StepFinish: .93, stepSignedIn: 1,
}

const (
	stepSignedIn = "登录成功"
	progressMin  = .06 // the window is there, and the page on its way
)

// coverSays is what the window says about a status, on every system. The steps
// themselves are nobody's business: the bar shows that it goes on.
type coverSays struct {
	Title, Detail string
	Time          string  // that is left, beside the title
	Strip         string  // above the page, when it shows
	Fill          float64 // of the bar, negative without one
	Counting      bool    // the bar shows the time that is left
	Urgent        bool
	Alert         bool
}

// coverState remembers what a single status does not say.
type coverState struct {
	signin.Status
	from     time.Time // the beginning of a countdown
	progress float64
}

func (c *coverState) set(s signin.Status, now time.Time) {
	if s.Until > 0 && (c.Until == 0 || max(s.Until-c.Until, c.Until-s.Until) > 5000) {
		c.from = now
	}
	if c.failed() && s.Show == signin.ShowCover {
		c.progress = 0 // somebody has started again
	}
	c.progress = max(c.progress, progressMin, signinProgress[s.Step])
	c.Status = s
}

func (c *coverState) failed() bool {
	return c.Show == signin.ShowError || c.Show == signin.ShowLate || c.Show == signin.ShowPause
}

func (c *coverState) says(now time.Time) coverSays {
	out := coverSays{Title: "正在登录", Strip: c.Note, Fill: c.progress}
	if out.Strip == "" {
		out.Strip = c.Step
	}
	switch {
	case c.Show == signin.ShowHole:
		out.Title, out.Fill = c.Note, -1
	case c.failed():
		out.Title, out.Detail, out.Fill, out.Alert = c.Step, c.Note, -1, true
	case c.Until > 0:
		left := max(time.UnixMilli(c.Until).Sub(now), 0)
		s := int(math.Ceil(left.Seconds()))
		out.Title, out.Time, out.Counting, out.Urgent, out.Fill = c.Step, fmt.Sprintf("还剩 %d:%02d", s/60, s%60), true, s < 60, 0
		if all := time.UnixMilli(c.Until).Sub(c.from); all > 0 {
			out.Fill = min(left.Seconds()/all.Seconds(), 1)
		}
	}
	return out
}

func (c *coverState) covered() bool { return c.Show != signin.ShowCheck && c.Show != signin.ShowPage }

// holeLayout is where things are while a part of the page shows through the cover.
type holeLayout struct {
	Width, Height int // of the window, without the title bar
	Left, Top     int // of the hole in it
}

func layoutHole(h signin.Rect) holeLayout {
	const top = 18 + coverMark + 14
	w := max(coverWidth, h.W+2*coverSide)
	return holeLayout{Width: w, Height: top + h.H + 16 + coverButton + 20, Left: (w - h.W) / 2, Top: top}
}

// Sizes in points of 1/96 inch. The macOS window has the same, see
// signin_darwin.m, with its title bar as part of the canvas.
const (
	coverWidth, coverHeight = 380, 140
	pageWidth               = 540

	coverSide, coverMark      = 24, 40 // the space beside everything, and the mark
	coverText                 = coverSide + coverMark + 14
	coverButton, coverButtonS = 36, 28
	barTime                   = 220 * time.Millisecond
)

// ease is --ease-standard of the client, near enough for a short way.
func ease(x float64) float64 {
	x = min(max(x, 0), 1)
	return 1 - math.Pow(1-x, 3)
}
