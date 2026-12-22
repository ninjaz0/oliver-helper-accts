//go:build !windows && !(darwin && cgo)

package main

import "context"

func setSecretClipboard(context.Context, string) (clipToken, error) { return clipToken{}, errCopy }
func clearSecretClipboard(context.Context, clipToken) clearResult   { return clearRetryableError }
