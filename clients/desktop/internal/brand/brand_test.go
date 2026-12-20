package brand

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestEncodeICORoundTrip(t *testing.T) {
	sizes := []int{16, 24, 32, 48, 64, 128, 256}
	imgs := make([]image.Image, 0, len(sizes))
	for _, s := range sizes {
		imgs = append(imgs, TileIcon(s))
	}
	ico, err := EncodeICO(imgs)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := ParseICO(ico)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(sizes) {
		t.Fatalf("%d entries, want %d", len(entries), len(sizes))
	}
	for i, e := range entries {
		if e.Width != sizes[i] || e.Height != sizes[i] {
			t.Errorf("entry %d is %dx%d, want %d", i, e.Width, e.Height, sizes[i])
		}
		// Entries below 256 px are 32-bit DIBs for the widest compatibility;
		// 256 px is PNG-compressed (Vista+).
		if e.PNG != (sizes[i] >= 256) {
			t.Errorf("entry %d (%d px): PNG=%v", i, sizes[i], e.PNG)
		}
	}
	if _, err := EncodeICO(nil); err == nil {
		t.Error("EncodeICO(nil) should fail")
	}
	if _, err := EncodeICO([]image.Image{image.NewNRGBA(image.Rect(0, 0, 300, 300))}); err == nil {
		t.Error("EncodeICO should reject images larger than 256 px")
	}
}

func TestParseICORejectsCorruptFiles(t *testing.T) {
	good, err := EncodeICO([]image.Image{TileIcon(16), TileIcon(256)})
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(f func(b []byte) []byte) []byte {
		return f(append([]byte(nil), good...))
	}
	cases := map[string][]byte{
		"empty":     nil,
		"bad type":  mutate(func(b []byte) []byte { b[2] = 2; return b }),
		"no images": mutate(func(b []byte) []byte { b[4], b[5] = 0, 0; return b }),
		"truncated": good[:20],
		"bad offset": mutate(func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[6+12:], uint32(len(b)))
			return b
		}),
		"size mismatch": mutate(func(b []byte) []byte { b[6+16] = 32; return b }), // 2nd entry claims 32 px
	}
	for name, data := range cases {
		if _, err := ParseICO(data); err == nil {
			t.Errorf("%s: ParseICO accepted a corrupt file", name)
		}
	}
}

func TestIconShapes(t *testing.T) {
	for _, s := range []int{16, 64, 1024} {
		tile := TileIcon(s)
		if tile.Bounds().Dx() != s || tile.Bounds().Dy() != s {
			t.Fatalf("TileIcon(%d) bounds %v", s, tile.Bounds())
		}
		if tile.NRGBAAt(0, 0).A != 0 || tile.NRGBAAt(s-1, s-1).A != 0 {
			t.Errorf("TileIcon(%d): rounded corners must be transparent", s)
		}
		if c := tile.NRGBAAt(s/2, s/8); c.A != 0xFF {
			t.Errorf("TileIcon(%d): tile body not opaque: %v", s, c)
		}
		mac := MacIcon(s)
		inset := s * 100 / 1024
		if mac.NRGBAAt(inset/2, s/2).A != 0 {
			t.Errorf("MacIcon(%d): the Apple grid margin must be transparent", s)
		}
		if mac.NRGBAAt(s/2, s/2).A != 0xFF {
			t.Errorf("MacIcon(%d): centre must be opaque", s)
		}
	}
	// The 1024 px tile shows the white ring and cobalt dot.
	big := TileIcon(1024)
	ringX := int(float64(1024) * (markRingCX - markRingR) / markGrid)
	if c := big.NRGBAAt(ringX, 512); c.R < 0xF0 || c.G < 0xF0 || c.B < 0xF0 {
		t.Errorf("ring pixel = %v, want white", c)
	}
	dotX := int(float64(1024) * markDotCX / markGrid)
	if c := big.NRGBAAt(dotX, 512); c != DotCobalt {
		t.Errorf("dot pixel = %v, want %v", c, DotCobalt)
	}
}

func TestTrayIconOptions(t *testing.T) {
	plain := TrayIcon(TrayOptions{Size: 36, Ink: color.NRGBA{0, 0, 0, 0xFF}})
	dim := TrayIcon(TrayOptions{Size: 36, Ink: color.NRGBA{0, 0, 0, 0xFF}, Opacity: 0.5})
	badged := TrayIcon(TrayOptions{Size: 36, Ink: color.NRGBA{0, 0, 0, 0xFF}, Badge: BadgeDanger})
	alpha := func(img *image.NRGBA) (m uint8) {
		for i := 3; i < len(img.Pix); i += 4 {
			m = max(m, img.Pix[i])
		}
		return m
	}
	if alpha(plain) != 0xFF || alpha(dim) > 0x80 || alpha(dim) < 0x7E {
		t.Errorf("opacity: plain %d, dim %d", alpha(plain), alpha(dim))
	}
	bx, by := int(36*trayBadgeCX/trayGrid), int(36*trayBadgeCY/trayGrid)
	if c := badged.NRGBAAt(bx, by); c != BadgeDanger {
		t.Errorf("badge pixel = %v", c)
	}
	if c := plain.NRGBAAt(bx, by); c.A != 0 {
		t.Errorf("unbadged corner = %v, want transparent", c)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, plain); err != nil || !bytes.Equal(PNG(plain), buf.Bytes()) {
		t.Error("PNG() should match image/png")
	}
}
