package brand

import (
	"image"
	"image/color"
	"math"
)

// GaugeIcon draws an 18-unit clockwise arc with round ends. Blend coverage
// once so the antialiased edges don't get thicker where the strokes overlap.
func GaugeIcon(size, inset, percent int, ink color.NRGBA) *image.NRGBA {
	c := newCanvas(size, size)
	u := float64(size-2*inset) / trayGrid
	center := float64(size) / 2
	r, w := 6.5*u, 2.7*u
	track := ring(center, center, r, w)
	sweep := float64(percent) * (2 * math.Pi / 100)
	start := circle(center, center-r, w/2)
	end := circle(center+r*math.Sin(sweep), center-r*math.Cos(sweep), w/2)
	const dim = .28
	c.fillCoverage(func(x, y float64) float64 {
		base := coverage(track(x, y))
		if base == 0 || percent == 0 {
			return dim * base
		}
		angle := math.Atan2(x-center, center-y)
		if angle < 0 {
			angle += 2 * math.Pi
		}
		if angle <= sweep {
			return base
		}
		return dim*base + (1-dim)*coverage(min(start(x, y), end(x, y)))
	}, solid(ink))
	return c.image()
}

// AttentionIcon cuts the exclamation mark out of the disk so the same
// silhouette works on both coloured taskbars and the macOS template.
func AttentionIcon(size, inset int, ink color.NRGBA) *image.NRGBA {
	c := newCanvas(size, size)
	u := float64(size-2*inset) / trayGrid
	center := float64(size) / 2
	c.fill(circle(center, center, 8*u), solid(ink))
	c.erase(roundRect(center-1.05*u, center-5*u, center+1.05*u, center+1.6*u, 1.05*u))
	c.erase(circle(center, center+3.9*u, 1.2*u))
	return c.image()
}
