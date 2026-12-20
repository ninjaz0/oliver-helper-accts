package brand

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
)

// EncodeICO writes a multi-resolution Windows icon. Entries up to 128 px are stored
// as classic 32-bit BGRA DIBs (best compatibility with resource compilers, the shell
// and LoadImage); 256 px entries use PNG compression as Windows Vista+ expects.
func EncodeICO(images []image.Image) ([]byte, error) {
	if len(images) == 0 || len(images) > 0xFFFF {
		return nil, errors.New("ico: need 1..65535 images")
	}
	payloads := make([][]byte, len(images))
	for i, img := range images {
		b := img.Bounds()
		w, h := b.Dx(), b.Dy()
		if w < 1 || h < 1 || w > 256 || h > 256 {
			return nil, fmt.Errorf("ico: image %d is %dx%d, want 1..256", i, w, h)
		}
		if w >= 256 || h >= 256 {
			var buf bytes.Buffer
			if err := png.Encode(&buf, img); err != nil {
				return nil, err
			}
			payloads[i] = buf.Bytes()
		} else {
			payloads[i] = dib(img)
		}
	}

	var out bytes.Buffer
	le := binary.LittleEndian
	hdr := make([]byte, 6)
	le.PutUint16(hdr[2:], 1) // type: icon
	le.PutUint16(hdr[4:], uint16(len(images)))
	out.Write(hdr)
	offset := 6 + 16*len(images)
	for i, img := range images {
		b := img.Bounds()
		e := make([]byte, 16)
		e[0] = byte(b.Dx() & 0xFF) // 256 is stored as 0
		e[1] = byte(b.Dy() & 0xFF)
		le.PutUint16(e[4:], 1)  // colour planes
		le.PutUint16(e[6:], 32) // bits per pixel
		le.PutUint32(e[8:], uint32(len(payloads[i])))
		le.PutUint32(e[12:], uint32(offset))
		out.Write(e)
		offset += len(payloads[i])
	}
	for _, p := range payloads {
		out.Write(p)
	}
	return out.Bytes(), nil
}

// dib encodes img as a BITMAPINFOHEADER + bottom-up BGRA pixels + an all-zero AND
// mask (alpha carries transparency for 32-bit icons).
func dib(img image.Image) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	maskStride := ((w + 31) / 32) * 4
	var buf bytes.Buffer
	le := binary.LittleEndian
	ih := make([]byte, 40)
	le.PutUint32(ih[0:], 40)
	le.PutUint32(ih[4:], uint32(w))
	le.PutUint32(ih[8:], uint32(2*h)) // XOR + AND masks
	le.PutUint16(ih[12:], 1)
	le.PutUint16(ih[14:], 32)
	le.PutUint32(ih[20:], uint32(w*h*4+maskStride*h))
	buf.Write(ih)
	row := make([]byte, w*4)
	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			r, g, bl, a := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			// RGBA() is premultiplied; un-premultiply into straight BGRA.
			var R, G, B uint32
			if a > 0 {
				R, G, B = r*0xFFFF/a>>8, g*0xFFFF/a>>8, bl*0xFFFF/a>>8
			}
			row[x*4+0] = byte(B)
			row[x*4+1] = byte(G)
			row[x*4+2] = byte(R)
			row[x*4+3] = byte(a >> 8)
		}
		buf.Write(row)
	}
	buf.Write(make([]byte, maskStride*h))
	return buf.Bytes()
}

// ICOEntry describes one image found by ParseICO.
type ICOEntry struct {
	Width, Height int
	PNG           bool
	Size          int
}

// ParseICO validates an .ico container and every entry's payload header.
func ParseICO(data []byte) ([]ICOEntry, error) {
	le := binary.LittleEndian
	if len(data) < 6 || le.Uint16(data[0:]) != 0 || le.Uint16(data[2:]) != 1 {
		return nil, errors.New("ico: bad header")
	}
	n := int(le.Uint16(data[4:]))
	if n == 0 || len(data) < 6+16*n {
		return nil, errors.New("ico: truncated directory")
	}
	out := make([]ICOEntry, 0, n)
	for i := 0; i < n; i++ {
		e := data[6+16*i : 6+16*(i+1)]
		w, h := int(e[0]), int(e[1])
		if w == 0 {
			w = 256
		}
		if h == 0 {
			h = 256
		}
		size := int(le.Uint32(e[8:]))
		off := int(le.Uint32(e[12:]))
		if off < 6+16*n || size <= 0 || off+size > len(data) {
			return nil, fmt.Errorf("ico: entry %d out of bounds", i)
		}
		p := data[off : off+size]
		entry := ICOEntry{Width: w, Height: h, Size: size}
		if bytes.HasPrefix(p, []byte("\x89PNG\r\n\x1a\n")) {
			cfg, err := png.DecodeConfig(bytes.NewReader(p))
			if err != nil {
				return nil, fmt.Errorf("ico: entry %d: %w", i, err)
			}
			if cfg.Width != w || cfg.Height != h {
				return nil, fmt.Errorf("ico: entry %d PNG is %dx%d, directory says %dx%d", i, cfg.Width, cfg.Height, w, h)
			}
			entry.PNG = true
		} else {
			if len(p) < 40 || le.Uint32(p[0:]) != 40 {
				return nil, fmt.Errorf("ico: entry %d: bad DIB header", i)
			}
			dw, dh := int(int32(le.Uint32(p[4:]))), int(int32(le.Uint32(p[8:])))
			if dw != w || dh != 2*h || le.Uint16(p[14:]) != 32 {
				return nil, fmt.Errorf("ico: entry %d: DIB is %dx%d@%d", i, dw, dh, le.Uint16(p[14:]))
			}
			want := 40 + w*h*4 + ((w+31)/32)*4*h
			if len(p) != want {
				return nil, fmt.Errorf("ico: entry %d: DIB size %d, want %d", i, len(p), want)
			}
		}
		out = append(out, entry)
	}
	return out, nil
}
