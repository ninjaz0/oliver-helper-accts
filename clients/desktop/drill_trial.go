//go:build trial

package main

import (
	"strings"
	"time"
)

// A drill does not take all day.
func init() {
	usualUpdateTiming.every = 15 * time.Second
	usualUpdateTiming.settle = 40 * time.Second
	usualUpdateTiming.retry = []time.Duration{10 * time.Second}
}

// drillCrash makes the last release of a drill fail right after the start.
func drillCrash(build string) bool { return strings.HasSuffix(build, "9") }
