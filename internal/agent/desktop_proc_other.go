//go:build !unix && !windows

package agent

func signalTerm(int) error  { return nil }
func signalKill(int) error  { return nil }
func processAlive(int) bool { return false }

func isPlatformDesktopAppRunning() bool { return false }
