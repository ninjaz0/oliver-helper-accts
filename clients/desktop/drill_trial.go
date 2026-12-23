//go:build trial

package main

import (
	"os"
	"path/filepath"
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

// drillStep ends this process like a power cut, once: the file drill-cut names
// the step, as in "before install" or "after install".
func drillStep(dir string, step func(string, func() error) error) func(string, func() error) error {
	cut := func(at string) {
		p := filepath.Join(dir, "drill-cut")
		if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) == at && os.Remove(p) == nil {
			os.Exit(137)
		}
	}
	return func(what string, do func() error) error {
		cut("before " + what)
		err := do()
		cut("after " + what)
		return err
	}
}

// drillFault says that this build has a fault: the file drill-crash or
// drill-core names it.
func drillFault(dir, what string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "drill-"+what))
	return err == nil && strings.TrimSpace(string(b)) == AppBuild
}
