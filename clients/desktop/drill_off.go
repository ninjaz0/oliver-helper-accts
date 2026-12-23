//go:build !trial

package main

func drillCrash(string) bool  { return false }
func drillCall([]string) bool { return false }
