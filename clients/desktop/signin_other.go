//go:build !windows && !(darwin && cgo)

package main

func openSigninWindow(string) (signinWindow, error) { return nil, errNoSigninWindow }
