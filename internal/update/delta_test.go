package update

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/rand"
	"testing"
)

// pseudoBinary mimics a compiled binary: incompressible random code blocks
// interleaved with repetitive tables and zero padding.
func pseudoBinary(seed int64, size int) []byte {
	rng := rand.New(rand.NewSource(seed))
	out := make([]byte, 0, size)
	for len(out) < size {
		switch rng.Intn(4) {
		case 0, 1:
			blk := make([]byte, 512+rng.Intn(4096))
			rng.Read(blk)
			out = append(out, blk...)
		case 2:
			pat := []byte{0x48, 0x89, 0xe5, byte(rng.Intn(256)), 0x00, 0x00, 0x00, 0x00}
			for i := 0; i < 64+rng.Intn(256); i++ {
				out = append(out, pat...)
			}
		default:
			out = append(out, make([]byte, 128+rng.Intn(1024))...)
		}
	}
	return out[:size]
}

func gzipSize(t *testing.T, b []byte) int {
	t.Helper()
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	_, _ = zw.Write(b)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Len()
}

func roundTrip(t *testing.T, src, dst []byte) []byte {
	t.Helper()
	patch, err := CreateDelta(src, dst)
	if err != nil {
		t.Fatalf("CreateDelta: %v", err)
	}
	got, err := ApplyDelta(src, patch)
	if err != nil {
		t.Fatalf("ApplyDelta: %v", err)
	}
	if !bytes.Equal(got, dst) {
		t.Fatal("ApplyDelta output differs from target")
	}
	return patch
}

func TestDeltaIdentical(t *testing.T) {
	src := pseudoBinary(1, 3<<20)
	patch := roundTrip(t, src, src)
	if len(patch) > 256 {
		t.Fatalf("identical-file patch should be tiny, got %d bytes", len(patch))
	}
}

func TestDeltaEdgeSizes(t *testing.T) {
	cases := []struct{ src, dst []byte }{
		{nil, nil},
		{nil, []byte("hello")},
		{[]byte("hello"), nil},
		{[]byte("short"), []byte("shorter")},
		{pseudoBinary(2, 100), pseudoBinary(3, 31)},
		{pseudoBinary(4, 4096), pseudoBinary(4, 4096)[:33]},
	}
	for i, c := range cases {
		patch, err := CreateDelta(c.src, c.dst)
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		got, err := ApplyDelta(c.src, patch)
		if err != nil || !bytes.Equal(got, c.dst) {
			t.Fatalf("case %d: round trip failed err=%v", i, err)
		}
	}
}

func TestDeltaEditsInsertionsDeletions(t *testing.T) {
	src := pseudoBinary(7, 4<<20)
	rng := rand.New(rand.NewSource(99))

	dst := append([]byte(nil), src...)
	// Scattered byte edits (e.g. patched constants / addresses).
	for i := 0; i < 200; i++ {
		dst[rng.Intn(len(dst))] ^= 0xff
	}
	// Mid-file insertion shifts everything after it.
	ins := make([]byte, 6000)
	rng.Read(ins)
	at := len(dst) / 3
	dst = append(dst[:at], append(ins, dst[at:]...)...)
	// Deletion of a block near the end.
	del := len(dst) * 3 / 4
	dst = append(dst[:del], dst[del+9000:]...)
	// Appended tail section.
	tail := make([]byte, 20000)
	rng.Read(tail)
	dst = append(dst, tail...)

	patch := roundTrip(t, src, dst)
	full := gzipSize(t, dst)
	if len(patch)*10 > full {
		t.Fatalf("patch should be <10%% of gzipped target: patch=%d gz=%d", len(patch), full)
	}
	t.Logf("target=%d gz=%d patch=%d (%.2f%%)", len(dst), full, len(patch), 100*float64(len(patch))/float64(full))
}

func TestDeltaShiftedBinary(t *testing.T) {
	// Every section moves by a few bytes, as in a relinked binary.
	src := pseudoBinary(11, 2<<20)
	var dst []byte
	for off := 0; off < len(src); off += 64 << 10 {
		end := min(off+64<<10, len(src))
		dst = append(dst, []byte{0xde, 0xad, byte(off >> 16)}...)
		dst = append(dst, src[off:end]...)
	}
	patch := roundTrip(t, src, dst)
	if full := gzipSize(t, dst); len(patch)*20 > full {
		t.Fatalf("shifted sections should still match: patch=%d gz=%d", len(patch), full)
	}
}

func TestDeltaRejectsWrongSource(t *testing.T) {
	src := pseudoBinary(21, 64<<10)
	dst := append(append([]byte(nil), src[:30000]...), []byte("new section")...)
	patch, err := CreateDelta(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	other := append([]byte(nil), src...)
	other[100] ^= 1
	if _, err := ApplyDelta(other, patch); !errors.Is(err, ErrDeltaSourceMismatch) {
		t.Fatalf("expected source mismatch, got %v", err)
	}
}

func TestDeltaRejectsCorruption(t *testing.T) {
	src := pseudoBinary(31, 256<<10)
	dst := append(append([]byte(nil), src[1000:]...), src[:1000]...)
	patch, err := CreateDelta(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	mutations := map[string][]byte{
		"empty":     {},
		"bad magic": append([]byte("OAD9"), patch[4:]...),
		"truncated": patch[:len(patch)-5],
		"dst sha":   flip(patch, 40),
		"body byte": flip(patch, len(patch)-12),
		"no body":   patch[:deltaHeaderLen],
	}
	for name, p := range mutations {
		if _, err := ApplyDelta(src, p); err == nil {
			t.Fatalf("%s: corrupted patch was accepted", name)
		}
	}
}

func flip(b []byte, i int) []byte {
	c := append([]byte(nil), b...)
	c[i] ^= 0x5a
	return c
}

// craftPatch builds a patch with arbitrary ops for bounds testing.
func craftPatch(src []byte, dstLen uint64, dstSHA [32]byte, ops []byte) []byte {
	var buf bytes.Buffer
	srcSum := sha256.Sum256(src)
	buf.WriteString(deltaMagic)
	buf.Write(srcSum[:])
	buf.Write(dstSHA[:])
	var l [8]byte
	binary.BigEndian.PutUint64(l[:], dstLen)
	buf.Write(l[:])
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(ops)
	_ = zw.Close()
	return buf.Bytes()
}

func uv(v uint64) []byte {
	b := make([]byte, binary.MaxVarintLen64)
	return b[:binary.PutUvarint(b, v)]
}

func TestDeltaBoundsAndOverflow(t *testing.T) {
	src := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	want := sha256.Sum256(src[:10])
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	cases := map[string][]byte{
		"copy past end":      craftPatch(src, 10, want, cat([]byte{opCopy}, uv(30), uv(10), []byte{opEnd})),
		"copy offset wraps":  craftPatch(src, 10, want, cat([]byte{opCopy}, uv(^uint64(0)-2), uv(10), []byte{opEnd})),
		"copy exceeds dst":   craftPatch(src, 10, want, cat([]byte{opCopy}, uv(0), uv(20), []byte{opEnd})),
		"insert exceeds dst": craftPatch(src, 4, want, cat([]byte{opInsert}, uv(8), []byte("abcdefgh"), []byte{opEnd})),
		"insert huge":        craftPatch(src, 10, want, cat([]byte{opInsert}, uv(1<<62), []byte{opEnd})),
		"zero-length copy":   craftPatch(src, 10, want, cat([]byte{opCopy}, uv(0), uv(0), []byte{opEnd})),
		"short output":       craftPatch(src, 10, want, cat([]byte{opCopy}, uv(0), uv(5), []byte{opEnd})),
		"unknown op":         craftPatch(src, 10, want, []byte{9}),
		"missing end":        craftPatch(src, 10, want, cat([]byte{opCopy}, uv(0), uv(10))),
		"trailing garbage":   craftPatch(src, 10, want, cat([]byte{opCopy}, uv(0), uv(10), []byte{opEnd, opEnd})),
		"oversized target":   craftPatch(src, MaxDeltaTarget+1, want, []byte{opEnd}),
	}
	for name, p := range cases {
		if _, err := ApplyDelta(src, p); err == nil {
			t.Fatalf("%s: unsafe patch was accepted", name)
		}
	}
	ok := craftPatch(src, 10, want, cat([]byte{opCopy}, uv(0), uv(10), []byte{opEnd}))
	if got, err := ApplyDelta(src, ok); err != nil || string(got) != "0123456789" {
		t.Fatalf("well-formed crafted patch rejected: %v %q", err, got)
	}
}
