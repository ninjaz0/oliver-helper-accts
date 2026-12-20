package update

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// OAD1 binary delta format:
//
//	"OAD1" | sha256(src) [32] | sha256(dst) [32] | uint64 BE len(dst) | gzip(ops)
//
// The gzip stream is a sequence of opcodes terminated by opEnd:
//
//	opCopy   uvarint srcOffset, uvarint length   -> out = append(out, src[off:off+len]...)
//	opInsert uvarint length, raw bytes           -> out = append(out, bytes...)
//	opEnd                                        -> stream must end here
const (
	deltaMagic     = "OAD1"
	deltaHeaderLen = 4 + 32 + 32 + 8

	opEnd    byte = 0
	opCopy   byte = 1
	opInsert byte = 2

	// MaxDeltaTarget caps the reconstructed file size accepted by ApplyDelta.
	MaxDeltaTarget = 256 << 20

	// deltaWindow is the rolling-hash window; matches shorter than this are
	// emitted as literals. deltaStride is the source indexing stride: any
	// common run of at least deltaWindow+deltaStride-1 bytes is always found,
	// whatever its alignment, and then extended in both directions.
	deltaWindow   = 32
	deltaStride   = 16
	deltaMaxChain = 16
	hashMul       = 0x01000193 // FNV prime, odd => invertible mod 2^32
)

var (
	// ErrDeltaCorrupt marks a malformed, truncated or tampered patch.
	ErrDeltaCorrupt = errors.New("增量补丁已损坏")
	// ErrDeltaSourceMismatch means the patch was built for a different source file.
	ErrDeltaSourceMismatch = errors.New("增量补丁与本地文件版本不匹配")
)

// hashPow is hashMul^deltaWindow mod 2^32, used to roll the oldest byte out.
var hashPow = func() uint32 {
	p := uint32(1)
	for i := 0; i < deltaWindow; i++ {
		p *= hashMul
	}
	return p
}()

func windowHash(b []byte) uint32 {
	var h uint32
	for _, c := range b[:deltaWindow] {
		h = h*hashMul + uint32(c)
	}
	return h
}

type srcIndex struct {
	mask uint32
	head []int32 // bucket -> 1 + entry index (0 = empty)
	next []int32 // entry -> 1 + previous entry in bucket (0 = end)
	off  []int32 // entry -> src offset
}

func buildIndex(src []byte) *srcIndex {
	if len(src) < deltaWindow {
		return nil
	}
	n := (len(src)-deltaWindow)/deltaStride + 1
	size := uint32(1)
	for size < uint32(n)*2 {
		size <<= 1
	}
	idx := &srcIndex{mask: size - 1, head: make([]int32, size), next: make([]int32, n), off: make([]int32, n)}
	for i := 0; i < n; i++ {
		o := i * deltaStride
		b := windowHash(src[o:]) & idx.mask
		idx.off[i] = int32(o)
		idx.next[i] = idx.head[b]
		idx.head[b] = int32(i + 1)
	}
	return idx
}

func matchLen(a, b []byte) int {
	n := min(len(a), len(b))
	i := 0
	for i+8 <= n && binary.LittleEndian.Uint64(a[i:]) == binary.LittleEndian.Uint64(b[i:]) {
		i += 8
	}
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

type opWriter struct {
	w   *bufio.Writer
	tmp [binary.MaxVarintLen64]byte
}

func (o *opWriter) uvarint(v uint64) {
	n := binary.PutUvarint(o.tmp[:], v)
	_, _ = o.w.Write(o.tmp[:n])
}

func (o *opWriter) copyOp(off, n int) {
	_ = o.w.WriteByte(opCopy)
	o.uvarint(uint64(off))
	o.uvarint(uint64(n))
}

func (o *opWriter) insertOp(lit []byte) {
	if len(lit) == 0 {
		return
	}
	_ = o.w.WriteByte(opInsert)
	o.uvarint(uint64(len(lit)))
	_, _ = o.w.Write(lit)
}

// CreateDelta builds an OAD1 patch that turns src into dst.
func CreateDelta(src, dst []byte) ([]byte, error) {
	if len(dst) > MaxDeltaTarget {
		return nil, fmt.Errorf("目标文件过大 (%d 字节)", len(dst))
	}
	if len(src) > 1<<31-1 {
		return nil, fmt.Errorf("源文件过大 (%d 字节)", len(src))
	}
	srcSum := sha256.Sum256(src)
	dstSum := sha256.Sum256(dst)

	var out bytes.Buffer
	out.WriteString(deltaMagic)
	out.Write(srcSum[:])
	out.Write(dstSum[:])
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(dst)))
	out.Write(lenBuf[:])

	gz, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	ow := &opWriter{w: bufio.NewWriterSize(gz, 64<<10)}

	idx := buildIndex(src)
	litStart := 0
	pos := 0
	var h uint32
	hashValid := false
	for idx != nil && pos+deltaWindow <= len(dst) {
		if !hashValid {
			h = windowHash(dst[pos:])
			hashValid = true
		}
		bestOff, bestLen := -1, 0
		for e, chain := idx.head[h&idx.mask], 0; e != 0 && chain < deltaMaxChain; e, chain = idx.next[e-1], chain+1 {
			so := int(idx.off[e-1])
			if l := matchLen(src[so:], dst[pos:]); l > bestLen {
				bestOff, bestLen = so, l
			}
		}
		if bestLen >= deltaWindow {
			// Extend backwards into the pending literal run.
			start, so := pos, bestOff
			for start > litStart && so > 0 && dst[start-1] == src[so-1] {
				start--
				so--
			}
			ow.insertOp(dst[litStart:start])
			n := bestLen + (pos - start)
			ow.copyOp(so, n)
			pos = start + n
			litStart = pos
			hashValid = false
			continue
		}
		// Roll the window one byte forward.
		if pos+deltaWindow < len(dst) {
			h = h*hashMul + uint32(dst[pos+deltaWindow]) - hashPow*uint32(dst[pos])
		}
		pos++
	}
	ow.insertOp(dst[litStart:])
	_ = ow.w.WriteByte(opEnd)
	if err := ow.w.Flush(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// DeltaHeader exposes the digests recorded in a patch header.
func DeltaHeader(patch []byte) (srcSHA, dstSHA [32]byte, dstLen uint64, err error) {
	if len(patch) < deltaHeaderLen || string(patch[:4]) != deltaMagic {
		return srcSHA, dstSHA, 0, ErrDeltaCorrupt
	}
	copy(srcSHA[:], patch[4:36])
	copy(dstSHA[:], patch[36:68])
	dstLen = binary.BigEndian.Uint64(patch[68:76])
	return srcSHA, dstSHA, dstLen, nil
}

// ApplyDelta reconstructs dst from src and an OAD1 patch, verifying the
// source digest, every copy bound, the declared length and the final digest.
func ApplyDelta(src, patch []byte) ([]byte, error) {
	srcSHA, dstSHA, dstLen, err := DeltaHeader(patch)
	if err != nil {
		return nil, err
	}
	if sha256.Sum256(src) != srcSHA {
		return nil, ErrDeltaSourceMismatch
	}
	if dstLen > MaxDeltaTarget {
		return nil, fmt.Errorf("%w: 目标长度超出上限", ErrDeltaCorrupt)
	}
	gz, err := gzip.NewReader(bytes.NewReader(patch[deltaHeaderLen:]))
	if err != nil {
		return nil, ErrDeltaCorrupt
	}
	defer gz.Close()
	r := bufio.NewReaderSize(gz, 64<<10)

	out := make([]byte, 0, dstLen)
	srcLen := uint64(len(src))
	for {
		op, err := r.ReadByte()
		if err != nil {
			return nil, ErrDeltaCorrupt
		}
		switch op {
		case opEnd:
			// The stream must end exactly here (no trailing ops or garbage).
			if _, err := r.ReadByte(); err != io.EOF {
				return nil, ErrDeltaCorrupt
			}
			if uint64(len(out)) != dstLen {
				return nil, ErrDeltaCorrupt
			}
			if sha256.Sum256(out) != dstSHA {
				return nil, ErrDeltaCorrupt
			}
			return out, nil
		case opCopy:
			off, err1 := binary.ReadUvarint(r)
			n, err2 := binary.ReadUvarint(r)
			if err1 != nil || err2 != nil || n == 0 {
				return nil, ErrDeltaCorrupt
			}
			if n > srcLen || off > srcLen-n || n > dstLen-uint64(len(out)) {
				return nil, ErrDeltaCorrupt
			}
			out = append(out, src[off:off+n]...)
		case opInsert:
			n, err := binary.ReadUvarint(r)
			if err != nil || n == 0 || n > dstLen-uint64(len(out)) {
				return nil, ErrDeltaCorrupt
			}
			start := len(out)
			out = out[:start+int(n)]
			if _, err := io.ReadFull(r, out[start:]); err != nil {
				return nil, ErrDeltaCorrupt
			}
		default:
			return nil, ErrDeltaCorrupt
		}
	}
}
