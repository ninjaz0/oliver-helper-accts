//go:build !unix

package agent

func signalTerm(int) error  { return nil }
func signalKill(int) error  { return nil }
func processAlive(int) bool { return false }
