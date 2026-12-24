//go:build !darwin || !cgo

package appinstall

func systemProxy(string) (kind, host, port string) { return "", "", "" }
