package main

import (
	"slices"
	"strings"
	"testing"
)

func TestOptionsBeforeAndAfterAction(t *testing.T) {
	for _, cmd := range commands {
		if cmd.name == "version" {
			continue
		}
		args := []string{"-state-dir", "folder with spaces"}
		if slices.Contains([]string{"enroll", "renew", "run"}, cmd.name) {
			args = append(args, "--server=https://example.invalid")
		}
		for _, argv := range [][]string{append(slices.Clone(args), cmd.name), append([]string{cmd.name}, args...)} {
			o, e := parseArgs(argv)
			if e != nil || o.action != cmd.name || o.dir != "folder with spaces" {
				t.Errorf("%v %v", argv, e)
			}
		}
	}
}
func TestBadArguments(t *testing.T) {
	for _, line := range []string{"", "typo", "-", "restore stray", "status -- --help", "restore -unknown", "renew -server bad://", "-server https://example.invalid renew -server https://other.invalid", "enroll -server -code CODE", "run -server https://example.invalid -insecure-local false", "check-compat -schema x", "status -state-dir=", "restore -codex-home x,,y", "status -codex-home a -codex-home-path b", "serve-local -mode xyz", "version -code SECRET", "inspect-cloud -server https://a.invalid", "help bogus", "restore -- --"} {
		if _, err := parseArgs(strings.Fields(line)); err == nil {
			t.Errorf("accepted %q", line)
		}
	}
}
func TestOrderedHomeOptions(t *testing.T) {
	o, e := parseArgs([]string{"-codex-home-path", "a,b", "restore", "-codex-home-path=c d"})
	if e != nil || !slices.Equal(o.homes, []string{"a,b", "c d"}) {
		t.Fatal(o, e)
	}
	o, e = parseArgs([]string{"-codex-home", " a, b", "--", "status"})
	if e != nil || !slices.Equal(o.homes, []string{"a", "b"}) {
		t.Fatal(o, e)
	}
}
