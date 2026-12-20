package main

import "testing"

func TestRevealOnLaunch(t *testing.T) {
	exe := `C:\Program Files\Oliver ACCTS\OliverACCTS.exe`
	cases := []struct {
		name      string
		args      []string
		loginItem bool
		want      bool
	}{
		{"double click / Finder", []string{"/Applications/Oliver ACCTS.app/Contents/MacOS/OliverACCTS"}, false, true},
		{"explorer", []string{exe}, false, true},
		{"no argv", nil, false, true},
		{"macOS login item", []string{"/Applications/Oliver ACCTS.app/Contents/MacOS/OliverACCTS"}, true, false},
		{"windows Run entry", []string{exe, silentLaunchArg}, false, false},
		{"update relaunch", []string{"/Applications/Oliver ACCTS.app/Contents/MacOS/OliverACCTS", silentLaunchArg}, false, false},
		{"unrelated flag", []string{exe, "--verbose"}, false, true},
		{"prefix is not the flag", []string{exe, silentLaunchArg + "=1"}, false, true},
	}
	for _, c := range cases {
		if got := revealOnLaunch(c.args, c.loginItem); got != c.want {
			t.Errorf("%s: revealOnLaunch(%q, %v) = %v, want %v", c.name, c.args, c.loginItem, got, c.want)
		}
	}
}

func TestHasSilentArgSecondInstance(t *testing.T) {
	// Wails forwards the second instance's full argv, including argv[0].
	if hasSilentArg([]string{"OliverACCTS.exe"}) {
		t.Error("plain relaunch must reveal the panel")
	}
	if !hasSilentArg([]string{"OliverACCTS.exe", silentLaunchArg}) {
		t.Error("login relaunch must stay silent")
	}
}
