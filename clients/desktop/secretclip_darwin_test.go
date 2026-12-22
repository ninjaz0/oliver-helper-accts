//go:build darwin && cgo

package main

import "testing"

// A private pasteboard keeps the developer's own clipboard untouched.
func TestSecretPasteboard(t *testing.T) {
	const board = "com.oliver.accts.test.secret"
	first, err := setSecretPasteboard(board, "假密码-p@ss 1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := setSecretPasteboard(board, "123456")
	if err != nil || second == first {
		t.Fatal("copies share a token", err)
	}
	clearSecretPasteboard(board, first)
	if got := pasteboardChanges(board); got != second {
		t.Fatal("cleared a later copy")
	}
	clearSecretPasteboard(board, second)
	if got := pasteboardChanges(board); got == second {
		t.Fatal("secret left on the pasteboard")
	}
}
