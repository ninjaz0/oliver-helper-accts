//go:build !windows

package main

// signinProcessMain: only Windows needs a process of its own for the window.
func signinProcessMain([]string) (code int, ran bool) { return 0, false }
