package main

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

func TestCoverPaint(t *testing.T) {
	c := coverTheme(false)
	at := func(p *picture, x, y int) rgb { return rgb(p.pix[y*p.w+x]) }

	b := newPicture(80, 34, c.plate)
	b.button(accentColour, accentColour, 9, 1)
	if at(b, 40, 17) != accentColour || at(b, 0, 0) != c.plate || at(b, 79, 33) != c.plate || at(b, 40, 0) != accentColour {
		t.Fatalf("button %06x %06x %06x", at(b, 40, 17), at(b, 0, 0), at(b, 40, 0))
	}
	plain := newPicture(80, 34, c.plate)
	plain.button(c.button, c.edge, 9, 1)
	if at(plain, 40, 17) != c.button || at(plain, 40, 0) != c.edge {
		t.Fatalf("edge %06x", at(plain, 40, 0))
	}
	ring := newPicture(18, 18, c.plate)
	ring.ring(c.edge, accentColour, 2.4, 0) // from the right to the bottom
	if at(ring, 9, 9) != c.plate || at(ring, 14, 14) == at(ring, 3, 3) {
		t.Fatalf("ring %06x %06x %06x", at(ring, 9, 9), at(ring, 14, 14), at(ring, 3, 3))
	}
	turned := newPicture(18, 18, c.plate)
	turned.ring(c.edge, accentColour, 2.4, .5)
	if at(turned, 14, 14) != at(ring, 3, 3) {
		t.Fatal("does not turn")
	}
	half := newPicture(28, 28, c.plate)
	half.left(c.edge, accentColour, 2.4, .5) // from the top to the bottom, on the right
	if at(half, 26, 14) != accentColour || at(half, 1, 14) != c.edge || at(half, 14, 14) != c.plate {
		t.Fatalf("countdown %06x %06x", at(half, 26, 14), at(half, 1, 14))
	}
	mark := newPicture(18, 18, c.plate)
	mark.alert(c.warn, c.plate)
	if at(mark, 3, 9) != c.warn || at(mark, 9, 6) == c.warn || at(mark, 0, 0) != c.plate {
		t.Fatalf("alert %06x %06x", at(mark, 3, 9), at(mark, 9, 6))
	}
	if dir := os.Getenv("PAINT"); dir != "" {
		for name, p := range map[string]*picture{"button": b, "plain": plain, "ring": ring, "left": half, "alert": mark} {
			img := image.NewRGBA(image.Rect(0, 0, p.w*8, p.h*8))
			for y := range p.h * 8 {
				for x := range p.w * 8 {
					v := p.pix[y/8*p.w+x/8]
					img.Set(x, y, color.RGBA{uint8(v >> 16), uint8(v >> 8), uint8(v), 255})
				}
			}
			f, err := os.Create(filepath.Join(dir, name+".png"))
			if err == nil {
				err = png.Encode(f, img)
				_ = f.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestCoverSays(t *testing.T) {
	now := time.UnixMilli(1_000_000)
	c := coverState{}
	c.set(signin.Status{Step: "填写密码"}, now)
	if s := c.says(now); s != (coverSays{"正在登录", "填写密码", "填写密码", -1, false}) || !c.covered() {
		t.Fatalf("%+v", s)
	}
	until := now.Add(10 * time.Minute).UnixMilli()
	c.set(signin.Status{Step: signin.StepMailWait, Until: until}, now)
	if s := c.says(now.Add(28 * time.Second)); s.Title != signin.StepMailWait || s.Detail != "还剩 9:32" || s.Urgent || s.Share < .95 || s.Share > .96 {
		t.Fatalf("%+v", s)
	}
	// A correction of the time does not fill the ring again.
	c.set(signin.Status{Step: signin.StepMailWait, Until: until - 2000, Note: "网络连接失败"}, now.Add(5*time.Minute))
	if s := c.says(now.Add(9*time.Minute + 3*time.Second)); s.Detail != "还剩 0:55，网络连接失败" || !s.Urgent || s.Share > .1 {
		t.Fatalf("%+v", s)
	}
	if s := c.says(now.Add(time.Hour)); s.Detail != "还剩 0:00，网络连接失败" || s.Share != 0 {
		t.Fatalf("%+v", s)
	}
	c.set(signin.Status{Step: "还没收到验证码", Show: signin.ShowLate}, now)
	if s := c.says(now); s.Title != "还没收到验证码" || s.Detail != "" || s.Share != -1 || !c.covered() {
		t.Fatalf("%+v", s)
	}
	c.set(signin.Status{Step: signin.StepHuman, Note: "请点一下方框", Show: signin.ShowCheck}, now)
	if s := c.says(now); s.Bar != "请点一下方框" || c.covered() {
		t.Fatalf("%+v", s)
	}
}

func TestHoleLayout(t *testing.T) {
	small := layoutHole(signin.Rect{X: 100, Y: 340, W: 300, H: 65})
	if small != (holeLayout{Width: coverWidth, Height: 195, Left: 40, Top: 60}) {
		t.Fatalf("%+v", small)
	}
	// A puzzle needs more room, and the window grows with it.
	large := layoutHole(signin.Rect{W: 400, H: 580})
	if large.Width != 444 || large.Left != 22 || large.Height != 710 {
		t.Fatalf("%+v", large)
	}
	c := coverState{}
	c.set(signin.Status{Step: "完成邮箱验证", Note: "点一下，完成邮箱验证", Show: signin.ShowHole, Hole: signin.Rect{W: 300, H: 65}}, time.Now())
	if s := c.says(time.Now()); s.Title != "点一下，完成邮箱验证" || s.Detail != "" || !c.covered() {
		t.Fatalf("%+v", s)
	}
}
