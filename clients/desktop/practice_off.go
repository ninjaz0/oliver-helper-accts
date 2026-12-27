//go:build !practice

package main

// practiceMain: see practice.go. Only builds with the tag "practice" have it.
func practiceMain([]string) (code int, ran bool) { return 0, false }

func refusedRequest() {}
