//go:build !unix && !windows

package agent

func processAlive(int) bool { return false }

func isPlatformDesktopAppRunning() bool { return false }
