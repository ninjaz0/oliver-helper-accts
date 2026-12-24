// Package geoip estimates where a public address is registered, using an
// offline MMDB file on this server. No address ever leaves the process.
package geoip

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Place is an estimate of the network's registration, not of a person.
// Missing levels stay empty.
type Place struct {
	Country, Region, City string
	// Version names the file the estimate came from.
	Version string
}

const (
	// refreshEvery limits how often a lookup may check for a new file.
	refreshEvery = time.Minute
	// staleAfter: DB-IP publishes monthly, so two missed months need a look.
	staleAfter = 70 * 24 * time.Hour
	maxName    = 64
)

// Status describes the loaded file for administrators.
type Status struct {
	Loaded bool
	// Version and Built belong to the file in use.
	Version string
	Built   time.Time
	Stale   bool
	// Problem says why the newest file is not in use.
	Problem string
}

// DB follows one MMDB file. A missing or damaged file never fails a caller:
// the previous valid file stays in use, or places stay unknown.
type DB struct {
	path string
	now  func() time.Time

	mu      sync.RWMutex
	file    *os.File
	cur     *reader
	tried   os.FileInfo // the file that was tried last, nil while it is missing
	problem string
	checked time.Time
}

// Open starts following path. An empty path disables lookups.
func Open(path string, now func() time.Time) *DB {
	if now == nil {
		now = time.Now
	}
	d := &DB{path: path, now: now}
	d.Refresh()
	return d
}

func (d *DB) Close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.file != nil {
		d.file.Close()
	}
	d.file, d.cur = nil, nil
}

// Refresh loads the file if it changed and reports a newly found problem.
func (d *DB) Refresh() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.checked = d.now()
	if d.path == "" {
		return nil
	}
	info, err := os.Stat(d.path)
	if err == nil && d.tried != nil && os.SameFile(info, d.tried) && info.Size() == d.tried.Size() && info.ModTime().Equal(d.tried.ModTime()) {
		return nil
	}
	d.tried = info
	if errors.Is(err, os.ErrNotExist) {
		// The open file stays usable until the server restarts.
		d.problem = "尚未安装地区库"
		return nil
	}
	if err != nil {
		// Report it once, not on every check.
		known := d.problem
		if d.problem = errUnreadable.Error(); known == d.problem {
			return nil
		}
		return errUnreadable
	}
	f, r, err := open(d.path)
	if err != nil {
		known := d.problem
		d.problem = err.Error()
		if errors.Is(err, errUnreadable) {
			// Permissions can change without a trace in the file. Try again
			// next time, but report it once.
			if d.tried = nil; known == d.problem {
				return nil
			}
		}
		return err
	}
	if d.file != nil {
		d.file.Close()
	}
	d.file, d.cur, d.problem = f, r, ""
	return nil
}

func (d *DB) refreshIfDue() {
	d.mu.RLock()
	due := d.now().Sub(d.checked).Abs() >= refreshEvery
	d.mu.RUnlock()
	if due {
		_ = d.Refresh()
	}
}

// Lookup returns the estimate for addr, or an empty Place.
func (d *DB) Lookup(addr netip.Addr) Place {
	if d == nil {
		return Place{}
	}
	d.refreshIfDue()
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.cur == nil {
		return Place{}
	}
	p, _ := place(d.cur, addr)
	return p
}

// Country returns the ISO code of the country that addr is registered in, or "".
// Hong Kong, Macau and Taiwan have codes of their own, unlike in a Place.
func (d *DB) Country(addr netip.Addr) string {
	if d == nil {
		return ""
	}
	d.refreshIfDue()
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.cur == nil {
		return ""
	}
	rec, err := d.cur.lookup(addr)
	if err != nil {
		return ""
	}
	country, _ := rec["country"].(map[string]any)
	iso, _ := country["iso_code"].(string)
	if len(iso) != 2 {
		return ""
	}
	return strings.ToUpper(iso)
}

func (d *DB) Status() Status {
	if d == nil {
		return Status{Problem: "尚未安装地区库"}
	}
	d.refreshIfDue()
	d.mu.RLock()
	defer d.mu.RUnlock()
	s := Status{Problem: d.problem}
	if d.cur != nil {
		s.Loaded, s.Version, s.Built = true, version(d.cur), d.cur.built
		s.Stale = d.now().Sub(d.cur.built) > staleAfter
	}
	return s
}

func version(r *reader) string { return r.kind + " " + r.built.Format("2006-01-02") }

func place(r *reader, addr netip.Addr) (Place, error) {
	rec, err := r.lookup(addr)
	if err != nil {
		return Place{}, err
	}
	p := Place{Country: name(rec["country"]), City: name(rec["city"])}
	if subs, _ := rec["subdivisions"].([]any); len(subs) > 0 {
		p.Region = name(subs[0])
	}
	// The files list these next to countries. The console shows them as the
	// design does, for example 中国 · 台湾 · Taipei.
	country, _ := rec["country"].(map[string]any)
	iso, _ := country["iso_code"].(string)
	if region := map[string]string{"HK": "香港", "MO": "澳门", "TW": "台湾"}[iso]; region != "" {
		if p.City == "" {
			p.City = p.Region
		}
		p.Country, p.Region = "中国", region
	}
	if p != (Place{}) {
		p.Version = version(r)
	}
	return p, nil
}

// name prefers Simplified Chinese, then English.
func name(v any) string {
	m, _ := v.(map[string]any)
	names, _ := m["names"].(map[string]any)
	for _, lang := range []string{"zh-CN", "en"} {
		s, _ := names[lang].(string)
		s = strings.TrimSpace(strings.Map(func(r rune) rune {
			if r == unicode.ReplacementChar || !unicode.IsPrint(r) {
				return -1
			}
			return r
		}, s))
		if s == "" {
			continue
		}
		if runes := []rune(s); len(runes) > maxName {
			s = string(runes[:maxName])
		}
		return s
	}
	return ""
}

var errUnreadable = errors.New("无法读取地区库文件")

func open(path string) (*os.File, *reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, errUnreadable
	}
	r, err := check(f)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, r, nil
}

// Well-known resolvers of several operators. A City file that knows none of
// them for one of the families is incomplete.
var samples = map[string][]netip.Addr{
	"IPv4": {netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("223.5.5.5")},
	"IPv6": {netip.MustParseAddr("2001:4860:4860::8888"), netip.MustParseAddr("2606:4700:4700::1111"), netip.MustParseAddr("2400:3200::1")},
}

func check(f *os.File) (*reader, error) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("地区库不是普通文件")
	}
	r, err := newReader(f, info.Size())
	if err != nil {
		return nil, err
	}
	if !strings.Contains(strings.ToLower(r.kind), "city") {
		return nil, fmt.Errorf("需要城市级地区库，当前文件类型为 %q", r.kind)
	}
	for _, fam := range []string{"IPv4", "IPv6"} {
		var last error
		found := false
		for _, a := range samples[fam] {
			p, err := place(r, a)
			if err != nil && !errors.Is(err, errNoRecord) {
				last = err
			}
			found = found || p.Country != ""
		}
		if !found {
			return nil, errors.Join(fmt.Errorf("地区库缺少 %s 数据", fam), last)
		}
	}
	return r, nil
}

// Install validates src and replaces dst with it in one step. The replaced
// file is kept as dst+".previous". dst is untouched when src is not valid.
func Install(src, dst string) (Status, error) {
	f, r, err := open(src)
	if err != nil {
		return Status{}, err
	}
	defer f.Close()
	if old, prev, err := open(dst); err == nil {
		old.Close()
		if r.built.Before(prev.built) {
			return Status{}, fmt.Errorf("新文件（%s）早于正在使用的版本（%s）", version(r), version(prev))
		}
	}
	// Public data. The server may run as another user than whoever installs it.
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return Status{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".geo-*")
	if err != nil {
		return Status{}, err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, io.NewSectionReader(f, 0, r.size))
	if err == nil {
		_, err = check(tmp)
	}
	if err == nil {
		err = errors.Join(tmp.Chmod(0o644), tmp.Sync())
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return Status{}, err
	}
	// Keep the replaced file through a second name, so dst never goes missing.
	previous := dst + ".previous"
	if _, err := os.Lstat(dst); err == nil {
		_ = os.Remove(previous)
		if err := os.Link(dst, previous); err != nil {
			return Status{}, fmt.Errorf("无法保留上一版地区库: %w", err)
		}
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return Status{}, err
	}
	return Status{Loaded: true, Version: version(r), Built: r.built}, nil
}
