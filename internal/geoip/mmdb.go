package geoip

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"time"
)

// A minimal reader for the MaxMind DB format 2.x, which DB-IP also publishes.
// https://maxmind.github.io/MaxMind-DB/
//
// It reads through an io.ReaderAt instead of a memory map: a file that is
// truncated or overwritten in place yields an error, never a fault, and the
// file does not have to fit in memory. Lookups are rare (one per new segment).

var (
	errCorrupt  = errors.New("地区库文件已损坏")
	metaMarker  = []byte("\xab\xcd\xefMaxMind.com")
	errNoRecord = errors.New("地区库没有该地址的记录")
)

const (
	metaMaxSize = 128 << 10
	// Real records hold a few dozen values. The limits only stop a damaged
	// file from sending the decoder in circles.
	maxDepth  = 12
	maxValues = 2048
	maxString = 4096
)

type reader struct {
	src   io.ReaderAt
	size  int64
	nodes uint32
	bits  uint16 // record size
	tree  int64  // bytes of the search tree
	data  int64  // start of the data section
	end   int64  // end of the data section
	v4    uint32 // node below which the IPv4 space starts
	kind  string
	built time.Time
}

func newReader(src io.ReaderAt, size int64) (*reader, error) {
	tail := min(size, metaMaxSize)
	buf := make([]byte, tail)
	if _, err := src.ReadAt(buf, size-tail); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: %w", errCorrupt, err)
	}
	at := bytes.LastIndex(buf, metaMarker)
	if at < 0 {
		return nil, fmt.Errorf("%w：找不到元数据", errCorrupt)
	}
	start := size - tail + int64(at)
	metaAt := start + int64(len(metaMarker))
	d := &decoder{src: src, base: metaAt, end: size}
	v, _, err := d.value(metaAt, 0)
	if err != nil {
		return nil, err
	}
	meta, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w：元数据格式不符", errCorrupt)
	}
	num := func(k string) uint64 { n, _ := meta[k].(uint64); return n }
	r := &reader{src: src, size: size, end: start}
	r.kind, _ = meta["database_type"].(string)
	nodes, bits, version := num("node_count"), num("record_size"), num("ip_version")
	if num("binary_format_major_version") != 2 {
		return nil, errors.New("不支持的地区库格式版本")
	}
	if version != 6 {
		return nil, errors.New("地区库必须同时包含 IPv4 和 IPv6")
	}
	if bits != 24 && bits != 28 && bits != 32 || nodes == 0 || nodes > math.MaxUint32-1 {
		return nil, fmt.Errorf("%w：检索树参数无效", errCorrupt)
	}
	built := num("build_epoch")
	if built == 0 || built > 1<<40 {
		return nil, fmt.Errorf("%w：缺少制作时间", errCorrupt)
	}
	r.nodes, r.bits, r.built = uint32(nodes), uint16(bits), time.Unix(int64(built), 0).UTC()
	r.tree = int64(nodes) * int64(bits) / 4
	r.data = r.tree + 16
	if r.data > r.end {
		return nil, fmt.Errorf("%w：文件不完整", errCorrupt)
	}
	// IPv4 lives under ::/96.
	node := uint32(0)
	for range 96 {
		if node >= r.nodes {
			break
		}
		left, _, err := r.node(node)
		if err != nil {
			return nil, err
		}
		node = left
	}
	r.v4 = node
	return r, nil
}

func (r *reader) node(n uint32) (left, right uint32, err error) {
	var b [8]byte
	width := int64(r.bits) / 4
	if _, err := r.src.ReadAt(b[:width], int64(n)*width); err != nil {
		return 0, 0, fmt.Errorf("%w: %w", errCorrupt, err)
	}
	switch r.bits {
	case 24:
		return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2]), uint32(b[3])<<16 | uint32(b[4])<<8 | uint32(b[5]), nil
	case 28:
		return uint32(b[3]&0xf0)<<20 | uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2]),
			uint32(b[3]&0x0f)<<24 | uint32(b[4])<<16 | uint32(b[5])<<8 | uint32(b[6]), nil
	default:
		return binary.BigEndian.Uint32(b[:4]), binary.BigEndian.Uint32(b[4:]), nil
	}
}

func (r *reader) lookup(addr netip.Addr) (map[string]any, error) {
	addr = addr.Unmap()
	raw, node := addr.AsSlice(), uint32(0)
	if addr.Is4() {
		node = r.v4
	}
	for i := 0; i < len(raw)*8 && node < r.nodes; i++ {
		left, right, err := r.node(node)
		if err != nil {
			return nil, err
		}
		node = left
		if raw[i/8]>>(7-i%8)&1 == 1 {
			node = right
		}
	}
	if node == r.nodes {
		return nil, errNoRecord
	}
	if node < r.nodes {
		return nil, fmt.Errorf("%w：检索树过深", errCorrupt)
	}
	at := r.tree + int64(node) - int64(r.nodes)
	if at < r.data || at >= r.end {
		return nil, fmt.Errorf("%w：记录越界", errCorrupt)
	}
	d := &decoder{src: r.src, base: r.data, end: r.end}
	v, _, err := d.value(at, 0)
	if err != nil {
		return nil, err
	}
	rec, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w：记录格式不符", errCorrupt)
	}
	return rec, nil
}

// decoder reads values between base and end. Pointers are relative to base.
type decoder struct {
	src       io.ReaderAt
	base, end int64
	seen      int
}

func (d *decoder) read(at int64, n int) ([]byte, error) {
	if n < 0 || at < d.base || at+int64(n) > d.end {
		return nil, fmt.Errorf("%w：数据越界", errCorrupt)
	}
	b := make([]byte, n)
	if _, err := d.src.ReadAt(b, at); err != nil && !(errors.Is(err, io.EOF) && at+int64(n) == d.end) {
		return nil, fmt.Errorf("%w: %w", errCorrupt, err)
	}
	return b, nil
}

func (d *decoder) uint(at int64, n int) (uint64, error) {
	b, err := d.read(at, n)
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v, err
}

// value decodes the value at the given offset and returns the offset after it.
func (d *decoder) value(at int64, depth int) (any, int64, error) {
	if d.seen++; d.seen > maxValues || depth > maxDepth {
		return nil, 0, fmt.Errorf("%w：记录过于复杂", errCorrupt)
	}
	ctrl, err := d.uint(at, 1)
	if err != nil {
		return nil, 0, err
	}
	at++
	kind := int(ctrl >> 5)
	if kind == 1 {
		return d.pointer(at, ctrl, depth)
	}
	if kind == 0 {
		ext, err := d.uint(at, 1)
		if err != nil {
			return nil, 0, err
		}
		if kind = int(ext) + 7; kind < 8 || kind > 15 {
			return nil, 0, fmt.Errorf("%w：未知的数据类型", errCorrupt)
		}
		at++
	}
	size := int(ctrl & 0x1f)
	if size >= 29 {
		extra := size - 28
		n, err := d.uint(at, extra)
		if err != nil {
			return nil, 0, err
		}
		at += int64(extra)
		size = [...]int{29, 285, 65821}[extra-1] + int(n)
	}
	switch kind {
	case 7:
		out := make(map[string]any)
		for range size {
			k, next, err := d.value(at, depth+1)
			if err != nil {
				return nil, 0, err
			}
			key, ok := k.(string)
			if !ok {
				return nil, 0, fmt.Errorf("%w：字段名无效", errCorrupt)
			}
			v, next, err := d.value(next, depth+1)
			if err != nil {
				return nil, 0, err
			}
			out[key], at = v, next
		}
		return out, at, nil
	case 11:
		var out []any
		for range size {
			v, next, err := d.value(at, depth+1)
			if err != nil {
				return nil, 0, err
			}
			out, at = append(out, v), next
		}
		return out, at, nil
	case 14:
		return size != 0, at, nil
	}
	if size > maxString {
		return nil, 0, fmt.Errorf("%w：字段过长", errCorrupt)
	}
	b, err := d.read(at, size)
	if err != nil {
		return nil, 0, err
	}
	at += int64(size)
	switch kind {
	case 2:
		return string(b), at, nil
	case 5, 6, 8, 9:
		if size > 8 {
			return nil, 0, fmt.Errorf("%w：数字过长", errCorrupt)
		}
		var v uint64
		for _, c := range b {
			v = v<<8 | uint64(c)
		}
		return v, at, nil
	default:
		// Doubles, floats, bytes and 128-bit numbers are never used here.
		return nil, at, nil
	}
}

func (d *decoder) pointer(at int64, ctrl uint64, depth int) (any, int64, error) {
	n := int(ctrl>>3&3) + 1
	v, err := d.uint(at, n)
	if err != nil {
		return nil, 0, err
	}
	if n < 4 {
		v |= (ctrl & 7) << (8 * n)
		v += [...]uint64{0, 2048, 526336}[n-1]
	}
	target := d.base + int64(v)
	if c, err := d.uint(target, 1); err != nil || c>>5 == 1 {
		return nil, 0, fmt.Errorf("%w：指针无效", errCorrupt)
	}
	out, _, err := d.value(target, depth+1)
	return out, at + int64(n), err
}
