package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestSecretClipboardExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var next uint64
		var cleared []uint64
		c := &secretClipboard{
			set: func(context.Context, string) (clipToken, error) { next++; return clipToken{marker: next}, nil },
			clear: func(_ context.Context, token clipToken) clearResult {
				cleared = append(cleared, token.marker)
				return clearCleared
			},
		}
		check := func(want int) {
			t.Helper()
			synctest.Wait()
			c.mu.Lock()
			defer c.mu.Unlock()
			if len(cleared) != want {
				t.Fatalf("cleared %v, want %d", cleared, want)
			}
		}
		if c.copy("", time.Second) == nil || c.copy("123456", 0) == nil || next != 0 {
			t.Fatal("copied nothing or an ended code")
		}
		// Never longer than the maximum, whatever the window asks for.
		if err := c.copy("password", time.Hour); err != nil {
			t.Fatal(err)
		}
		time.Sleep(secretClipMax - time.Second)
		check(0)
		time.Sleep(time.Second)
		check(1)
		// A second copy restarts the time instead of being cut by the first.
		_ = c.copy("password", 10*time.Second)
		time.Sleep(8 * time.Second)
		_ = c.copy("123456", 5*time.Second)
		time.Sleep(4 * time.Second)
		check(1)
		time.Sleep(time.Second)
		check(2)
		if cleared[1] != 3 {
			t.Fatal("cleared another copy", cleared)
		}
		_ = c.copy("password", time.Second)
		c.flush()
		check(3)
		c.flush()
		time.Sleep(time.Minute)
		check(3)
		c.set = func(context.Context, string) (clipToken, error) {
			return clipToken{}, errors.New("password in a cause")
		}
		if err := c.copy("password", time.Second); err != errCopy {
			t.Fatal(err)
		}
	})
}

func TestClipboardRetryAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls, warnings := 0, 0
		result := clearRetryableError
		c := &secretClipboard{
			set:   func(context.Context, string) (clipToken, error) { return clipToken{marker: 1}, nil },
			clear: func(context.Context, clipToken) clearResult { calls++; return result },
			warn:  func() { warnings++ },
		}
		advance := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		_ = c.copy("a", time.Millisecond)
		advance(time.Millisecond)
		c.mu.Lock()
		if !c.held || calls != 1 {
			t.Fatal("read failure lost ownership")
		}
		result = clearCleared
		c.mu.Unlock()
		advance(50 * time.Millisecond)
		if c.held || calls != 2 {
			t.Fatal("no retry")
		}
		result = clearRetryableError
		_ = c.copy("b", time.Millisecond)
		advance(time.Millisecond)
		_ = c.copy("c", time.Second)
		advance(500 * time.Millisecond)
		c.mu.Lock()
		if !c.held || calls != 3 {
			t.Fatal("old generation cleared new copy")
		}
		result = clearReplaced
		c.mu.Unlock()
		advance(time.Second)
		if c.held || calls != 4 {
			t.Fatal("external replacement")
		}
		result = clearRetryableError
		_ = c.copy("d", time.Millisecond)
		advance(5 * time.Second)
		if !c.held || warnings != 1 {
			t.Fatal("retry limit", warnings)
		}
		start := time.Now()
		c.flush()
		synctest.Wait()
		if time.Since(start) != clipExitBudget || warnings != 2 || !c.held || c.copy("late", time.Second) == nil {
			t.Fatal("shutdown budget or late copy")
		}
	})
}

func TestSecretOnClipboard(t *testing.T) {
	ours, other := uint64(7), uint64(8)
	secret := []byte("s\x00e\x00\x00\x00")
	token := clipToken{marker: ours, digest: sha256.Sum256(secret)}
	for name, c := range map[string]struct {
		marker *uint64
		text   []byte
		want   clearResult
	}{
		"as copied":                      {&ours, secret, clearCleared},
		"put back without the marker":    {nil, secret, clearCleared},
		"other text beside our marker":   {&ours, []byte("l\x00\x00\x00"), clearReplaced},
		"a later copy of the same thing": {&other, secret, clearReplaced},
		"something else":                 {nil, []byte("l\x00\x00\x00"), clearReplaced},
		"no text":                        {&ours, nil, clearReplaced},
	} {
		if got := token.secretOnClipboard(c.marker, c.text); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
