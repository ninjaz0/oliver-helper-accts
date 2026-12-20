//go:build !darwin && !windows

package main

import "unsafe"

func detectBackdrop(string) string { return backdropSolid }

func applyNativeTheme(string, []unsafe.Pointer) {}

func watchAccessibility(stop <-chan struct{}, _ func()) { <-stop }
