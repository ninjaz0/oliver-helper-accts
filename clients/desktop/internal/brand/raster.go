// Package brand renders the Oliver ACCTS brand mark (tile + ring + dot) and the
// menu-bar / tray glyph with pure Go, so app icons and tray icons are generated at
// build or run time instead of being checked in as binary blobs.
package brand

import (
	"image"
	"image/color"
	"math"
)

// canvas is a premultiplied, linear-alpha float RGBA buffer. Shapes are composited
// with analytic signed-distance anti-aliasing, which stays crisp at 16 px and 1024 px.
type canvas struct {
	w, h int
	px   []float64 // premultiplied r, g, b, a in 0..1
}

func newCanvas(w, h int) *canvas {
	return &canvas{w: w, h: h, px: make([]float64, w*h*4)}
}

// sdf returns the signed distance (in pixels) from the pixel centre (x, y) to a shape
// edge: negative inside, positive outside.
type sdf func(x, y float64) float64

// paint is the colour of a shape at a pixel centre (non-premultiplied, 0..1).
type paint func(x, y float64) (r, g, b, a float64)

func solid(c color.NRGBA) paint {
	r, g, b, a := float64(c.R)/255, float64(c.G)/255, float64(c.B)/255, float64(c.A)/255
	return func(_, _ float64) (float64, float64, float64, float64) { return r, g, b, a }
}

// verticalGradient blends from top to bottom between y0 and y1 (pixel rows).
func verticalGradient(top, bottom color.NRGBA, y0, y1 float64) paint {
	return func(_, y float64) (float64, float64, float64, float64) {
		t := 0.0
		if y1 > y0 {
			t = clamp01((y - y0) / (y1 - y0))
		}
		mix := func(a, b uint8) float64 { return (float64(a)*(1-t) + float64(b)*t) / 255 }
		return mix(top.R, bottom.R), mix(top.G, bottom.G), mix(top.B, bottom.B), mix(top.A, bottom.A)
	}
}

func clamp01(v float64) float64 { return math.Max(0, math.Min(1, v)) }

// coverage converts a signed distance into pixel coverage (1 px wide box filter).
func coverage(d float64) float64 { return clamp01(0.5 - d) }

// fill composites paint p through shape s with source-over.
func (c *canvas) fill(s sdf, p paint) {
	c.fillCoverage(func(x, y float64) float64 { return coverage(s(x, y)) }, p)
}

func (c *canvas) fillCoverage(cov func(x, y float64) float64, p paint) {
	for y := 0; y < c.h; y++ {
		cy := float64(y) + 0.5
		for x := 0; x < c.w; x++ {
			cx := float64(x) + 0.5
			k := cov(cx, cy)
			if k <= 0 {
				continue
			}
			r, g, b, a := p(cx, cy)
			a *= k
			i := (y*c.w + x) * 4
			inv := 1 - a
			c.px[i+0] = r*a + c.px[i+0]*inv
			c.px[i+1] = g*a + c.px[i+1]*inv
			c.px[i+2] = b*a + c.px[i+2]*inv
			c.px[i+3] = a + c.px[i+3]*inv
		}
	}
}

// erase punches shape s out of everything drawn so far (destination-out).
func (c *canvas) erase(s sdf) {
	for y := 0; y < c.h; y++ {
		cy := float64(y) + 0.5
		for x := 0; x < c.w; x++ {
			k := coverage(s(float64(x)+0.5, cy))
			if k <= 0 {
				continue
			}
			i := (y*c.w + x) * 4
			for j := 0; j < 4; j++ {
				c.px[i+j] *= 1 - k
			}
		}
	}
}

// image converts the premultiplied buffer to a straight-alpha NRGBA image.
func (c *canvas) image() *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, c.w, c.h))
	for i := 0; i < c.w*c.h; i++ {
		a := c.px[i*4+3]
		o := i * 4
		if a <= 0 {
			continue
		}
		un := func(v float64) uint8 { return uint8(math.Round(clamp01(v/a) * 255)) }
		img.Pix[o+0] = un(c.px[i*4+0])
		img.Pix[o+1] = un(c.px[i*4+1])
		img.Pix[o+2] = un(c.px[i*4+2])
		img.Pix[o+3] = uint8(math.Round(clamp01(a) * 255))
	}
	return img
}

func circle(cx, cy, r float64) sdf {
	return func(x, y float64) float64 { return math.Hypot(x-cx, y-cy) - r }
}

// ring is a stroked circle of radius r (stroke centred on r) and stroke width w.
func ring(cx, cy, r, w float64) sdf {
	return func(x, y float64) float64 { return math.Abs(math.Hypot(x-cx, y-cy)-r) - w/2 }
}

// roundRect is an axis-aligned rectangle [x0,x1]×[y0,y1] with corner radius r.
func roundRect(x0, y0, x1, y1, r float64) sdf {
	cx, cy := (x0+x1)/2, (y0+y1)/2
	hx, hy := (x1-x0)/2-r, (y1-y0)/2-r
	return func(x, y float64) float64 {
		qx, qy := math.Abs(x-cx)-hx, math.Abs(y-cy)-hy
		outside := math.Hypot(math.Max(qx, 0), math.Max(qy, 0))
		inside := math.Min(math.Max(qx, qy), 0)
		return outside + inside - r
	}
}

// squircle is a superellipse |x/a|^n + |y/a|^n = 1 centred on (cx, cy). Edge pixels
// are supersampled because a superellipse has no cheap exact distance function.
func squircleCoverage(cx, cy, a, n float64) func(x, y float64) float64 {
	inside := func(x, y float64) bool {
		return math.Pow(math.Abs(x-cx)/a, n)+math.Pow(math.Abs(y-cy)/a, n) <= 1
	}
	const ss = 6
	return func(x, y float64) float64 {
		// Fast path: pixels well inside or outside the shape.
		v := math.Pow(math.Abs(x-cx)/a, n) + math.Pow(math.Abs(y-cy)/a, n)
		edge := 2.5 * n / a // ≈ |∇v| · 2.5 px near the boundary
		if v < 1-edge {
			return 1
		}
		if v > 1+edge {
			return 0
		}
		hit := 0
		for sy := 0; sy < ss; sy++ {
			for sx := 0; sx < ss; sx++ {
				px := x - 0.5 + (float64(sx)+0.5)/ss
				py := y - 0.5 + (float64(sy)+0.5)/ss
				if inside(px, py) {
					hit++
				}
			}
		}
		return float64(hit) / (ss * ss)
	}
}
