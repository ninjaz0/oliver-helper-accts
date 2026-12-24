package main

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

func TestCoverPaint(t *testing.T) {
	c := coverTheme(false)
	at := func(p *picture, x, y int) rgb { return rgb(p.pix[y*p.w+x]) }

	b := newPicture(80, 36, c.canvas)
	b.button(accentColour, accentColour, 10, 1)
	if at(b, 40, 17) != accentColour || at(b, 0, 0) != c.canvas || at(b, 79, 35) != c.canvas || at(b, 40, 0) != accentColour {
		t.Fatalf("button %06x %06x %06x", at(b, 40, 17), at(b, 0, 0), at(b, 40, 0))
	}
	plain := newPicture(80, 36, c.canvas)
	plain.button(c.button, c.edge, 10, 1)
	if at(plain, 40, 17) != c.button || at(plain, 40, 0) != c.edge {
		t.Fatalf("edge %06x", at(plain, 40, 0))
	}
	half := newPicture(278, 6, c.canvas)
	half.meter(c.track, accentColour, .5)
	if at(half, 100, 3) != accentColour || at(half, 180, 3) != c.track || at(half, 0, 0) == accentColour {
		t.Fatalf("bar %06x %06x", at(half, 100, 3), at(half, 180, 3))
	}
	full, none := newPicture(278, 6, c.canvas), newPicture(278, 6, c.canvas)
	full.meter(c.track, accentColour, 1)
	none.meter(c.track, accentColour, 0)
	if at(full, 274, 3) != accentColour || at(none, 3, 3) != c.track {
		t.Fatalf("ends %06x %06x", at(full, 274, 3), at(none, 3, 3))
	}
	logo := newPicture(40, 40, c.canvas)
	logo.brand(c.tile)
	if at(logo, 20, 5) != c.tile || at(logo, 28, 20) != 0x3B82F6 || at(logo, 15, 14) != 0xFFFFFF || at(logo, 0, 0) != c.canvas {
		t.Fatalf("mark %06x %06x %06x", at(logo, 20, 5), at(logo, 28, 20), at(logo, 15, 14))
	}
	mark := newPicture(40, 40, c.canvas)
	mark.alert(c.warnTile, c.warn)
	if at(mark, 5, 20) != c.warnTile || at(mark, 19, 18) != c.warn || at(mark, 0, 0) != c.canvas {
		t.Fatalf("alert %06x %06x", at(mark, 5, 20), at(mark, 19, 18))
	}
	if dir := os.Getenv("PAINT"); dir != "" {
		for name, p := range map[string]*picture{"button": b, "plain": plain, "bar": half, "brand": logo, "alert": mark} {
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
	fill := func(step string) float64 {
		t.Helper()
		c.set(signin.Status{Step: step, Note: "?"}, now)
		s := c.says(now)
		if s.Title != "正在登录" || s.Detail != "" || s.Time != "" || s.Alert || !c.covered() {
			t.Fatalf("%+v", s)
		}
		return s.Fill
	}
	// It goes on with every step, and never back.
	last := 0.0
	for _, step := range []string{"正在打开登录页", signin.StepEmail, signin.StepUsePassword, signin.StepPassword, signin.StepCode, signin.StepConsent, signin.StepFinish} {
		if at := fill(step); at <= last || at >= 1 {
			t.Fatal(step, at, last)
		} else {
			last = at
		}
	}
	for _, step := range []string{"正在重新打开登录页", signin.StepEmail, "等下一个两步码"} {
		if fill(step) != last {
			t.Fatal("back at", step)
		}
	}
	if fill(stepSignedIn) != 1 {
		t.Fatal("not full at the end")
	}

	c = coverState{}
	until := now.Add(10 * time.Minute).UnixMilli()
	c.set(signin.Status{Step: signin.StepMailWait, Until: until}, now)
	if s := c.says(now.Add(28 * time.Second)); s.Title != signin.StepMailWait || s.Time != "还剩 9:32" || !s.Counting || s.Urgent || s.Fill < .95 || s.Fill > .96 {
		t.Fatalf("%+v", s)
	}
	// A correction of the time does not fill the bar again.
	c.set(signin.Status{Step: signin.StepMailWait, Until: until - 2000}, now.Add(5*time.Minute))
	if s := c.says(now.Add(9*time.Minute + 3*time.Second)); s.Time != "还剩 0:55" || !s.Urgent || s.Fill > .1 {
		t.Fatalf("%+v", s)
	}
	if s := c.says(now.Add(time.Hour)); s.Time != "还剩 0:00" || s.Fill != 0 {
		t.Fatalf("%+v", s)
	}
	// After the wait it goes on from where it was.
	if at := fill(signin.StepMail); at != signinProgress[signin.StepMail] {
		t.Fatal(at)
	}
	c.set(signin.Status{Step: "已暂停", Note: "换 IP 后自动恢复。", Show: signin.ShowPause}, now)
	if s := c.says(now); !c.covered() || !s.Alert || s.Fill >= 0 || s.Title != "已暂停" || s.Detail != "换 IP 后自动恢复。" {
		t.Fatalf("%+v", s)
	}
	c.set(signin.Status{Step: "还没收到验证码", Show: signin.ShowLate}, now)
	if s := c.says(now); s.Title != "还没收到验证码" || s.Detail != "" || s.Fill >= 0 || !s.Alert || !c.covered() {
		t.Fatalf("%+v", s)
	}
	if fill("正在打开登录页") != progressMin {
		t.Fatal("another try does not begin at the beginning")
	}
	c.set(signin.Status{Step: signin.StepHuman, Note: "请点一下方框", Show: signin.ShowCheck}, now)
	if s := c.says(now); s.Strip != "请点一下方框" || c.covered() {
		t.Fatalf("%+v", s)
	}
}

// The colours have to be the client's own.
func TestCoverColoursAreTheClients(t *testing.T) {
	raw, err := os.ReadFile("../../web/tokens.css")
	if err != nil {
		t.Fatal(err)
	}
	light, dark, _ := strings.Cut(string(raw), `[data-theme="dark"]`)
	for i, css := range []string{light, dark} {
		c := coverTheme(i == 1)
		for name, want := range map[string]rgb{"canvas": c.canvas, "ink-1": c.ink, "ink-2": c.soft, "surface-3": c.track, "surface-1": c.button, "warn-ink": c.warn, "warn": c.warnFill, "accent": accentColour, "accent-press": accentPress, "brand-tile": c.tile} {
			_, rest, ok := strings.Cut(css, "--"+name+":")
			if got := strings.ToUpper(strings.TrimSpace(rest)); !ok || !strings.HasPrefix(got, fmt.Sprintf("#%06X", uint32(want))) {
				t.Errorf("--%s is %.8s here, the cover has %06X", name, got, uint32(want))
			}
		}
	}
}

func TestHoleLayout(t *testing.T) {
	small := layoutHole(signin.Rect{X: 100, Y: 340, W: 300, H: 65})
	if small != (holeLayout{Width: coverWidth, Height: 209, Left: 40, Top: 72}) {
		t.Fatalf("%+v", small)
	}
	c := coverState{}
	c.set(signin.Status{Step: "完成邮箱验证", Note: "点一下，完成邮箱验证", Show: signin.ShowHole, Hole: signin.Rect{W: 300, H: 65}}, time.Now())
	if s := c.says(time.Now()); s.Title != "点一下，完成邮箱验证" || s.Detail != "" || s.Fill >= 0 || s.Alert || !c.covered() {
		t.Fatalf("%+v", s)
	}
}
