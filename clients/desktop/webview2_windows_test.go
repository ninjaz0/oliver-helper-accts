package main

import (
	"strings"
	"testing"
)

func TestWebViewRuntimeRecovery(t *testing.T) {
	attempts, questions := 0, 0
	if ensureWebView2(func() bool { return false }, func(text string) bool {
		questions++
		if questions > 1 && !strings.Contains(text, webView2DownloadURL) {
			t.Fatal(text)
		}
		return questions <= 2
	}, func() error { attempts++; return errCopy }) || questions != 3 || attempts != 2 {
		t.Fatal("retry/cancel")
	}
	if !ensureWebView2(func() bool { return true }, nil, nil) {
		t.Fatal("already installed")
	}
}
