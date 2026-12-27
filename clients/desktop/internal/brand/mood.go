package brand

import (
	"image"
	"image/color"
	"math"
)

// Face is drawn inside the brand ring. The separate dot moves down as quota
// falls, so the states remain distinct even on a monochrome menu bar.
type Face uint8

const (
	Plain Face = iota
	Happy
	Awake
	Sleepy
	Asleep
	Blink
	Attention
)

// FaceIcon uses the full 16 px grid at the smallest Windows size. Mac keeps
// the same 18 pt drawing area and transparent padding as the regular mark.
func FaceIcon(size, inset int, face Face, ink, dot color.NRGBA) *image.NRGBA {
	c := newCanvas(size, size)
	scale := float64(size-2*inset) / 16
	at := func(x float64) float64 { return float64(inset) + scale*x }
	disk := func(x, y, r float64) sdf { return circle(at(x), at(y), scale*r) }
	pen := solid(ink)
	line := func(w, x1, y1, x2, y2 float64) sdf {
		dx, dy := (x2-x1)*scale, (y2-y1)*scale
		return func(x, y float64) float64 {
			x -= at(x1)
			y -= at(y1)
			t := clamp01((x*dx + y*dy) / (dx*dx + dy*dy))
			return math.Hypot(x-t*dx, y-t*dy) - w*scale/2
		}
	}
	stroke := func(w, x1, y1, x2, y2 float64) { c.fill(line(w, x1, y1, x2, y2), pen) }
	if face == Attention {
		c.fill(disk(6, 8, 6), pen)
		c.erase(line(1.95, 6, 4.65, 6, 8.35))
		c.erase(disk(6, 11.25, 1.08))
	} else {
		c.fill(ring(at(6), at(8), 5.12*scale, 1.76*scale), pen)
	}
	y := 8.0
	switch face {
	case Happy:
		y = 4
		for _, x := range []float64{4, 8} {
			stroke(1.25, x-1.04, 7.65, x, 6.1)
			stroke(1.25, x, 6.1, x+1.04, 7.65)
		}
		stroke(1.2, 4.45, 9.2, 5.3, 9.95)
		stroke(1.2, 5.3, 9.95, 6.7, 9.95)
		stroke(1.2, 6.7, 9.95, 7.55, 9.2)
	case Awake:
		c.fill(disk(4, 7.85, 1.13), pen)
		c.fill(disk(8, 7.85, 1.13), pen)
	case Sleepy, Blink:
		stroke(1.42, 3, 7.55, 4.85, 7.55)
		stroke(1.42, 7.15, 7.55, 9, 7.55)
		if face == Sleepy {
			y = 11.5
			c.fill(disk(6, 10.1, 1.05), pen)
		}
	case Asleep:
		y = 13
		stroke(1.6, 4, 5.65, 8, 5.65)
		stroke(1.6, 8, 5.65, 4, 10.35)
		stroke(1.6, 4, 10.35, 8, 10.35)
	}
	c.fill(disk(14.45, y, 1.55), solid(dot))
	return c.image()
}
