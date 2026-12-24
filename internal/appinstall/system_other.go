//go:build !darwin || !cgo

package appinstall

func systemBundles() []string { return nil }

func readBundle(app string) bundle { return plainBundle(app) }
