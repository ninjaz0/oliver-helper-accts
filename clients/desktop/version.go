package main

import "strconv"

// AppVersion and AppBuild identify this desktop build. Release scripts override them:
//
//	-ldflags "-X main.AppVersion=0.2.0 -X main.AppBuild=200"
var (
	AppVersion = "0.5.1"
	AppBuild   = "510"
)

// appBuildNumber parses AppBuild; malformed values (a bad -X override) count as 0 so
// any published build is considered newer.
func appBuildNumber() int {
	n, err := strconv.Atoi(AppBuild)
	if err != nil || n < 0 {
		return 0
	}
	return n
}
