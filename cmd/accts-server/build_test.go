package main

import (
	"runtime/debug"
	"testing"
)

func TestBuildIdentitySources(t *testing.T) {
	info := &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3"}, Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "1234567890abcdef"}, {Key: "vcs.modified", Value: "true"}}}
	if got := formatBuild(info, "", "", ""); got != "accts-server v1.2.3 revision=1234567890ab modified=true" {
		t.Fatal(got)
	}
	if got := formatBuild(info, "custom", "short", "false"); got != "accts-server custom revision=short modified=false" {
		t.Fatal(got)
	}
}
