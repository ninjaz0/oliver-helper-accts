//go:build practice

package main

import (
	"testing"
	"time"
)

// Run with -tags practice. The numbers are from GitHub's machines with Windows.
func TestPracticeSight(t *testing.T) {
	type at struct {
		ms                       int
		shown, answered, visible bool
	}
	for name, c := range map[string]struct {
		looks []at
		want  string
	}{
		"usual":                     {[]at{{300, false, false, false}, {1316, false, true, false}, {1467, true, true, true}, {7105, true, true, true}}, ""},
		"first start":               {[]at{{300, false, false, false}, {5300, false, true, false}, {10860, false, true, false}, {11307, true, true, true}}, ""},
		"appears between the looks": {[]at{{1300, true, true, false}, {1600, true, true, true}}, ""},
		"no answer":                 {[]at{{300, true, false, false}, {9000, true, false, false}, {9300, true, true, true}}, ""},
		"hidden in its window":      {[]at{{1300, true, true, false}, {2300, true, true, false}, {3400, true, true, false}}, "窗口已经出现，网页还以为自己看不见"},
		"notices the cover":         {[]at{{1300, true, true, true}, {1600, true, true, false}, {1900, true, true, false}, {2200, true, true, false}}, "窗口还在，网页却以为自己看不见了"},
		"blinks":                    {[]at{{1300, true, true, true}, {1600, true, true, false}, {1900, true, true, true}, {9000, true, true, false}, {9300, true, true, true}}, ""},
		"never appears":             {[]at{{1300, false, true, false}, {60100, false, true, false}}, "窗口一直没有出现"},
		"goes away":                 {[]at{{1300, true, true, true}, {1600, false, true, false}}, "窗口又不见了"},
	} {
		begun := time.Unix(1000, 0)
		s, got := practiceSight{begun: begun}, ""
		for _, l := range c.looks {
			if err := s.look(begun.Add(time.Duration(l.ms)*time.Millisecond), l.shown, l.answered, l.visible); err != nil {
				got = err.Error()
				break
			}
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
