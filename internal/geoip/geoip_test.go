package geoip

import (
	"bytes"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/testutil"
)

var testRecords = map[string]testutil.MMDBPlace{
	"8.8.8.0/24":           {Country: testutil.NamesZH("美国", "United States"), Region: map[string]string{"en": "California"}, City: map[string]string{"en": "Mountain View"}},
	"223.5.5.0/24":         {Country: testutil.NamesZH("中国", "China"), Region: testutil.NamesZH("浙江", "Zhejiang"), City: testutil.NamesZH("杭州", "Hangzhou")},
	"1.0.0.0/8":            {Country: map[string]string{"en": "Australia"}},
	"9.9.9.9/32":           {},
	"168.95.0.0/16":        {ISO: "TW", Country: testutil.NamesZH("台湾", "Taiwan"), Region: map[string]string{"en": "Taiwan"}, City: map[string]string{"en": "Taipei"}},
	"103.6.84.0/22":        {ISO: "HK", Country: testutil.NamesZH("香港", "Hong Kong"), Region: map[string]string{"en": "Kowloon"}},
	"116.228.0.0/16":       {ISO: "CN", Country: testutil.NamesZH("中国", "China"), Region: map[string]string{"en": "Shanghai"}, City: map[string]string{"en": "Shanghai"}},
	"2001:4860:4860::/48":  {Country: testutil.NamesZH("美国", "United States")},
	"2400:3200::/32":       {Country: testutil.NamesZH("中国", "China"), City: map[string]string{"en": strings.Repeat("长", 90) + "\x00\x1b"}},
	"2606:4700:4700::/128": {Country: map[string]string{"fr": "États-Unis"}},
}

func write(t *testing.T, path string, f testutil.MMDBFile) {
	t.Helper()
	if f.Records == nil {
		f.Records = testRecords
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, testutil.BuildMMDB(f), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestLookupPrefersChineseAndKeepsMissingLevelsEmpty(t *testing.T) {
	for _, bits := range []int{24, 28, 32} {
		path := filepath.Join(t.TempDir(), "city.mmdb")
		write(t, path, testutil.MMDBFile{RecordSize: bits})
		db := Open(path, nil)
		defer db.Close()
		if s := db.Status(); !s.Loaded || s.Problem != "" || s.Version != "Test-City 2026-12-01" {
			t.Fatalf("record size %d: status %+v", bits, s)
		}
		for in, want := range map[string]Place{
			"223.5.5.5":            {Country: "中国", Region: "浙江", City: "杭州"},
			"::ffff:223.5.5.5":     {Country: "中国", Region: "浙江", City: "杭州"},
			"8.8.8.8":              {Country: "美国", Region: "California", City: "Mountain View"},
			"1.1.1.1":              {Country: "Australia"},
			"2400:3200:1::1":       {Country: "中国", City: strings.Repeat("长", 64)},
			"2001:4860:4860::8888": {Country: "美国"},
			"9.9.9.9":              {},
			"168.95.1.1":           {Country: "中国", Region: "台湾", City: "Taipei"},
			"103.6.84.1":           {Country: "中国", Region: "香港", City: "Kowloon"},
			"116.228.1.1":          {Country: "中国", Region: "Shanghai", City: "Shanghai"},
			"2606:4700:4700::":     {},
			"77.77.77.77":          {},
			"2a00::1":              {},
		} {
			got := db.Lookup(netip.MustParseAddr(in))
			if want != (Place{}) {
				want.Version = "Test-City 2026-12-01"
			}
			if got != want {
				t.Errorf("record size %d: %s = %+v, want %+v", bits, in, got, want)
			}
		}
	}
}

func TestDamagedOrMissingFileKeepsTheLastValidOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot replace an open file, and the server does not run there")
	}
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "city.mmdb")
	db := Open(path, func() time.Time { return now })
	defer db.Close()
	addr := netip.MustParseAddr("223.5.5.5")
	if s := db.Status(); s.Loaded || s.Problem == "" || db.Lookup(addr) != (Place{}) {
		t.Fatalf("no file: %+v", s)
	}
	write(t, path, testutil.MMDBFile{})
	if db.Lookup(addr) != (Place{}) {
		t.Fatal("file was checked again too early")
	}
	now = now.Add(2 * time.Minute)
	if p := db.Lookup(addr); p.City != "杭州" {
		t.Fatalf("installed file not picked up: %+v", p)
	}
	for name, damage := range map[string]func(){
		"text":      func() { os.WriteFile(path, []byte("not a database"), 0o600) },
		"empty":     func() { os.WriteFile(path, nil, 0o600) },
		"country":   func() { write(t, path, testutil.MMDBFile{Type: "Test-Country"}) },
		"ipv4 only": func() { write(t, path, testutil.MMDBFile{IPVersion: 4}) },
		"no ipv6": func() {
			write(t, path, testutil.MMDBFile{Records: map[string]testutil.MMDBPlace{"8.8.8.8/32": testRecords["8.8.8.0/24"]}})
		},
		"missing": func() { os.Remove(path) },
	} {
		// Replace the file like an installer does. The open one stays readable.
		os.Rename(path, path+".old")
		damage()
		now = now.Add(2 * time.Minute)
		if p := db.Lookup(addr); p.City != "杭州" || p.Version != "Test-City 2026-12-01" {
			t.Errorf("%s: lost the valid file: %+v", name, p)
		}
		if s := db.Status(); !s.Loaded || s.Problem == "" {
			t.Errorf("%s: problem not reported: %+v", name, s)
		}
	}
	write(t, path, testutil.MMDBFile{Built: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)})
	now = now.Add(2 * time.Minute)
	if s := db.Status(); s.Version != "Test-City 2027-01-01" || s.Problem != "" || s.Stale {
		t.Fatalf("new version not used: %+v", s)
	}
	now = now.Add(90 * 24 * time.Hour)
	if s := db.Status(); !s.Loaded || !s.Stale {
		t.Fatalf("old file not flagged: %+v", s)
	}
}

func TestPermissionsAreTriedAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "city.mmdb")
	write(t, path, testutil.MMDBFile{})
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(path); err == nil {
		f.Close()
		t.Skip("this user may read everything")
	}
	now := time.Now()
	db := Open(path, func() time.Time { return now })
	defer db.Close()
	if s := db.Status(); s.Loaded || s.Problem != "无法读取地区库文件" {
		t.Fatalf("%+v", s)
	}
	now = now.Add(refreshEvery)
	if err := db.Refresh(); err != nil {
		t.Fatal("reported again", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	now = now.Add(refreshEvery)
	if s := db.Status(); !s.Loaded || s.Problem != "" {
		t.Fatalf("not loaded although it may be read now: %+v", s)
	}
}

func TestCorruptBytesNeverPanicOrHang(t *testing.T) {
	good := testutil.BuildMMDB(testutil.MMDBFile{Records: testRecords})
	rnd := rand.New(rand.NewPCG(1, 2))
	addrs := []netip.Addr{netip.MustParseAddr("223.5.5.5"), netip.MustParseAddr("2400:3200::1"), netip.MustParseAddr("0.0.0.0"), netip.MustParseAddr("ffff::")}
	try := func(raw []byte) {
		r, err := newReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			return
		}
		for _, a := range addrs {
			_, _ = place(r, a)
		}
	}
	for range 4000 {
		raw := bytes.Clone(good)
		for range 1 + rnd.IntN(4) {
			raw[rnd.IntN(len(raw))] = byte(rnd.Uint32())
		}
		try(raw)
	}
	// The last bytes hold the metadata, which steers everything else.
	for i := len(good) - 220; i < len(good); i++ {
		for _, b := range []byte{0, 1, 0x20, 0x3f, 0x7f, 0xe1, 0xff} {
			raw := bytes.Clone(good)
			raw[i] = b
			try(raw)
		}
	}
	for n := 0; n < len(good); n += 7 {
		try(good[:n])
		try(good[n:])
	}
}

func TestInstallValidatesAndKeepsThePreviousFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "new.mmdb"), filepath.Join(dir, "geo", "city.mmdb")
	write(t, src, testutil.MMDBFile{})
	s, err := Install(src, dst)
	if err != nil || s.Version != "Test-City 2026-12-01" {
		t.Fatalf("first install: %+v %v", s, err)
	}
	if _, err := os.Stat(dst + ".previous"); !os.IsNotExist(err) {
		t.Fatalf("unexpected previous file: %v", err)
	}
	os.WriteFile(src, []byte("broken"), 0o600)
	if _, err := Install(src, dst); err == nil {
		t.Fatal("broken file installed")
	}
	write(t, src, testutil.MMDBFile{Built: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)})
	if _, err := Install(src, dst); err == nil {
		t.Fatal("older file installed")
	}
	write(t, src, testutil.MMDBFile{Built: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)})
	if s, err = Install(src, dst); err != nil || s.Version != "Test-City 2027-01-01" {
		t.Fatalf("update: %+v %v", s, err)
	}
	for path, want := range map[string]string{dst: "Test-City 2027-01-01", dst + ".previous": "Test-City 2026-12-01"} {
		db := Open(path, nil)
		if got := db.Status().Version; got != want {
			t.Errorf("%s holds %q, want %q", path, got, want)
		}
		db.Close()
	}
	left, _ := filepath.Glob(filepath.Join(dir, "geo", ".geo-*"))
	if len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}
