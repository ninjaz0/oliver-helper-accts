//go:build !darwin && !windows

package agent

func osRelease() string { return "" }
