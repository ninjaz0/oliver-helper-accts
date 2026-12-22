package egress

import (
	"net/netip"
	"testing"
)

func TestPublicNormalisesAndFiltersAddresses(t *testing.T) {
	for in, want := range map[string]string{
		"8.8.8.8":                              "8.8.8.8",
		"::ffff:8.8.8.8":                       "8.8.8.8",
		"2606:4700:4700:0000:0000:0000:0:1111": "2606:4700:4700::1111",
		"2606:4700:4700::1111":                 "2606:4700:4700::1111",
		"100.63.255.255":                       "100.63.255.255",
		"100.128.0.0":                          "100.128.0.0",
		"172.32.0.1":                           "172.32.0.1",
		"192.0.1.1":                            "192.0.1.1",
		"198.20.0.1":                           "198.20.0.1",
		"223.255.255.254":                      "223.255.255.254",
		"2001:200::1":                          "2001:200::1",
		"2003::1":                              "2003::1",
	} {
		got, fam, ok := Public(netip.MustParseAddr(in))
		if !ok || got.String() != want || (fam == V4) != got.Is4() {
			t.Errorf("Public(%s) = %v %v %v, want %s", in, got, fam, ok, want)
		}
	}
	for _, in := range []string{
		"0.0.0.0", "0.1.2.3", "10.1.2.3", "100.64.0.1", "100.127.255.255", "127.0.0.1", "169.254.169.254",
		"172.16.0.1", "172.31.255.255", "192.0.0.9", "192.0.2.1", "192.31.196.1", "192.52.193.1", "192.88.99.2",
		"192.168.1.1", "192.175.48.6", "198.18.0.1", "198.19.255.255", "198.51.100.7", "203.0.113.42",
		"224.0.0.1", "239.1.1.1", "240.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:10.0.0.1", "::ffff:203.0.113.1", "::8.8.8.8", "64:ff9b::808:808", "64:ff9b:1::1", "100::1",
		"2001::1", "2001:0:1:2::3", "2001:1::1", "2001:2::1", "2001:10::1", "2001:20::1", "2001:db8::1", "2002:808:808::1",
		"2620:4f:8000::1", "3fff::1", "5f00::1", "fc00::1", "fd12:3456::1", "fe80::1", "fe80::1%en0", "ff02::1",
		"2606:4700:4700::1111%en0",
	} {
		if got, fam, ok := Public(netip.MustParseAddr(in)); ok || got.IsValid() || fam != 0 {
			t.Errorf("Public(%s) accepted %v %v", in, got, fam)
		}
	}
	if _, _, ok := Public(netip.Addr{}); ok {
		t.Error("zero address accepted")
	}
}

func TestTrustedEntryOnlyAllowsNamesDerivedFromTheServer(t *testing.T) {
	const main = "https://accts.example.com"
	for _, c := range []struct {
		server, origin string
		fam            Family
		want           bool
	}{
		{main, "https://v4.accts.example.com", V4, true},
		{main, "https://v6.accts.example.com", V6, true},
		{main, "https://V6.ACCTS.example.com.", V6, true},
		{main, "https://accts.example.com", V4, true},
		{main, "https://accts.example.com:443", V6, true},
		{main + ":8443/", "https://v4.accts.example.com:8443", V4, true},
		{main, "https://v6.accts.example.com", V4, false},
		{main, "https://v4.accts.example.com", V6, false},
		{main, "https://v4.accts.example.com:8443", V4, false},
		{main, "http://v4.accts.example.com", V4, false},
		{main, "https://v4.accts.example.com.evil.test", V4, false},
		{main, "https://evil.test", V4, false},
		{main, "https://x.v4.accts.example.com", V4, false},
		{main, "https://v4.accts.example.com@evil.test", V4, false},
		{main, "https://user@v4.accts.example.com", V4, false},
		{main, "https://v4.accts.example.com/path", V4, false},
		{main, "https://v4.accts.example.com?x=1", V4, false},
		{main, "https://v4.accts.example.com#", V4, false},
		{main, "https://127.0.0.1", V4, false},
		{main, "", V4, false},
		{main, "https://v4.accts.example.com", 5, false},
		{"https://198.51.100.1", "https://v4.198.51.100.1", V4, false},
		{"https://198.51.100.1", "https://198.51.100.1", V4, true},
		{"https://127.0.0.1:8787", "https://127.0.0.1:9001", V4, true},
		{"https://127.0.0.1:8787", "https://[::1]:9002", V6, true},
		{"https://127.0.0.1:8787", "http://[::1]:9002", V6, false},
		{"http://localhost:8787", "http://[::1]:9002", V6, true},
		{"http://localhost:8787", "http://192.168.1.2:9002", V6, false},
		{"::bad", "https://v4.accts.example.com", V4, false},
	} {
		if got := TrustedEntry(c.server, c.origin, c.fam); got != c.want {
			t.Errorf("TrustedEntry(%q, %q, %v) = %v", c.server, c.origin, c.fam, got)
		}
	}
}
