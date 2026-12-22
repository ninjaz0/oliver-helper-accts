package main

import (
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
			set:   func(string) (uint64, error) { next++; return next, nil },
			clear: func(token uint64) { cleared = append(cleared, token) },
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
		c.set = func(string) (uint64, error) { return 0, errors.New("password in a cause") }
		if err := c.copy("password", time.Second); err != errCopy {
			t.Fatal(err)
		}
	})
}
