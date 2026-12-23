//go:build !unix

package main

// Keys are only made on a Mac. Elsewhere this runs in tests.
func lockFile(string) (unlock func(), err error) { return func() {}, nil }
