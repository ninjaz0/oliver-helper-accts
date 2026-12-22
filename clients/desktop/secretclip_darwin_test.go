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
	if clearSecretPasteboard(board, first) != clearReplaced {
		t.Fatal("expected replacement")
	}
	if got := pasteboardChanges(board); got != second.changes {
		t.Fatal("cleared a later copy")
	}
	if clearSecretPasteboard(board, second) != clearCleared {
		t.Fatal("clear failed")
	}
	if got := pasteboardChanges(board); got == second.changes {
		t.Fatal("secret left on the pasteboard")
	}
}

func TestPasteboardMarkerAndFailedRead(t *testing.T) {
	const board = "com.oliver.accts.test.secret.marker"
	token, err := setSecretPasteboard(board, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	wrong := token
	wrong.marker++
	if clearSecretPasteboard(board, wrong) != clearReplaced || pasteboardChanges(board) != token.changes {
		t.Fatal("wrong marker cleared")
	}
	if clearSecretPasteboard(board, token) != clearCleared {
		t.Fatal("clear failed")
	}
	token.changes = pasteboardChanges(board)
	if clearSecretPasteboard(board, token) != clearRetryableError {
		t.Fatal("missing marker is not proof of replacement")
	}
}
