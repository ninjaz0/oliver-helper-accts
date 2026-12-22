package testutil

import (
	"encoding/binary"
	"net/netip"
	"time"
)

// MMDBPlace is one record of a synthetic region database. Every level maps a
// language to a name; nil levels are left out.
type MMDBPlace struct {
	Country, Region, City map[string]string
	ISO                   string // of the country, optional
}

// MMDBFile describes a synthetic region database for tests.
type MMDBFile struct {
	Type       string // default "Test-City"
	Built      time.Time
	RecordSize int // 24, 28 or 32; default 28
	IPVersion  int // default 6
	Records    map[string]MMDBPlace
}

// NamesZH is a level that has a Chinese and an English name.
func NamesZH(zh, en string) map[string]string { return map[string]string{"zh-CN": zh, "en": en} }

// BuildMMDB encodes f in the MaxMind DB format. Repeated strings are written
// as pointers, like real files do.
func BuildMMDB(f MMDBFile) []byte {
	if f.Type == "" {
		f.Type = "Test-City"
	}
	if f.RecordSize == 0 {
		f.RecordSize = 28
	}
	if f.IPVersion == 0 {
		f.IPVersion = 6
	}
	if f.Built.IsZero() {
		f.Built = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	}
	// A child is 0 (no data), n>0 (node n) or n<0 (record -n-1).
	nodes := [][2]int{{}}
	var data mmdbData
	var offsets []int
	for cidr, place := range f.Records {
		p := netip.MustParsePrefix(cidr)
		bits := p.Bits()
		raw := p.Addr().As16()
		if p.Addr().Is4() {
			bits += 96
			four := p.Addr().As4()
			raw = [16]byte{}
			copy(raw[12:], four[:])
		}
		offsets = append(offsets, len(data.buf))
		data.place(place)
		at := 0
		for i := range bits {
			b := int(raw[i/8] >> (7 - i%8) & 1)
			if i == bits-1 {
				nodes[at][b] = -len(offsets)
				break
			}
			next := nodes[at][b]
			if next <= 0 {
				nodes = append(nodes, [2]int{next, next})
				next = len(nodes) - 1
				nodes[at][b] = next
			}
			at = next
		}
	}
	count := uint32(len(nodes))
	child := func(n int) uint32 {
		switch {
		case n > 0:
			return uint32(n)
		case n < 0:
			return count + 16 + uint32(offsets[-n-1])
		}
		return count
	}
	var out []byte
	for _, n := range nodes {
		l, r := child(n[0]), child(n[1])
		switch f.RecordSize {
		case 24:
			out = append(out, byte(l>>16), byte(l>>8), byte(l), byte(r>>16), byte(r>>8), byte(r))
		case 28:
			out = append(out, byte(l>>16), byte(l>>8), byte(l), byte(l>>24)<<4|byte(r>>24), byte(r>>16), byte(r>>8), byte(r))
		default:
			out = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(out, l), r)
		}
	}
	out = append(append(out, make([]byte, 16)...), data.buf...)
	out = append(out, "\xab\xcd\xefMaxMind.com"...)
	var meta mmdbData
	meta.header(7, 7)
	meta.str("binary_format_major_version")
	meta.uint(5, 2)
	meta.str("build_epoch")
	meta.uint(9, uint64(f.Built.Unix()))
	meta.str("database_type")
	meta.str(f.Type)
	meta.str("ip_version")
	meta.uint(5, uint64(f.IPVersion))
	meta.str("languages")
	meta.header(11, 2)
	meta.str("en")
	meta.str("zh-CN")
	meta.str("node_count")
	meta.uint(6, uint64(count))
	meta.str("record_size")
	meta.uint(5, uint64(f.RecordSize))
	return append(out, meta.buf...)
}

type mmdbData struct {
	buf  []byte
	seen map[string]int
}

func (d *mmdbData) header(kind, size int) {
	ctrl, ext := byte(kind)<<5, []byte(nil)
	if kind > 7 {
		ctrl, ext = 0, []byte{byte(kind - 7)}
	}
	switch {
	case size < 29:
		d.buf = append(append(d.buf, ctrl|byte(size)), ext...)
	case size < 285:
		d.buf = append(append(append(d.buf, ctrl|29), ext...), byte(size-29))
	default:
		n := size - 285
		d.buf = append(append(append(d.buf, ctrl|30), ext...), byte(n>>8), byte(n))
	}
}

func (d *mmdbData) str(s string) {
	if at, ok := d.seen[s]; ok && len(s) > 3 {
		switch {
		case at < 2048:
			d.buf = append(d.buf, 1<<5|byte(at>>8), byte(at))
		case at < 526336:
			at -= 2048
			d.buf = append(d.buf, 1<<5|1<<3|byte(at>>16), byte(at>>8), byte(at))
		default:
			d.buf = binary.BigEndian.AppendUint32(append(d.buf, 1<<5|3<<3), uint32(at))
		}
		return
	}
	if d.seen == nil {
		d.seen = map[string]int{}
	}
	d.seen[s] = len(d.buf)
	d.header(2, len(s))
	d.buf = append(d.buf, s...)
}

func (d *mmdbData) uint(kind int, v uint64) {
	var b []byte
	for ; v > 0; v >>= 8 {
		b = append([]byte{byte(v)}, b...)
	}
	d.header(kind, len(b))
	d.buf = append(d.buf, b...)
}

func (d *mmdbData) names(m map[string]string, iso string) {
	if iso == "" {
		d.header(7, 1)
	} else {
		d.header(7, 2)
		d.str("iso_code")
		d.str(iso)
	}
	d.str("names")
	d.header(7, len(m))
	for lang, name := range m {
		d.str(lang)
		d.str(name)
	}
}

func (d *mmdbData) place(p MMDBPlace) {
	n := 2 // a boolean and a double that readers have to skip
	for _, level := range []map[string]string{p.Country, p.Region, p.City} {
		if level != nil {
			n++
		}
	}
	d.header(7, n)
	d.str("is_test")
	d.header(14, 1)
	d.str("latitude")
	d.header(3, 8)
	d.buf = append(d.buf, make([]byte, 8)...)
	if p.Country != nil {
		d.str("country")
		d.names(p.Country, p.ISO)
	}
	if p.Region != nil {
		d.str("subdivisions")
		d.header(11, 1)
		d.names(p.Region, "")
	}
	if p.City != nil {
		d.str("city")
		d.names(p.City, "")
	}
}
