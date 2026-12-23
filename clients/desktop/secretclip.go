package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync/atomic"
	"time"
)

const secretClipMax = 15 * time.Second
const clipExitBudget = 500 * time.Millisecond
const clipboardWarning = "剪贴板被占用，请稍后手动清空"

var errCopy = errors.New("复制失败，请重试")

type clearResult uint8

const (
	clearRetryableError clearResult = iota
	clearCleared
	clearReplaced
)

type clipToken struct {
	marker  uint64
	changes uint64            // macOS change count, unused on Windows
	digest  [sha256.Size]byte // of the text, Windows only
}

// secretOnClipboard decides whether what lies on the clipboard of Windows is this
// copy. Our marker alone does not say so: a program may put other text beside it,
// and one that manages the clipboard may put back our text without it. marker is
// nil without one, and text is nil if there is no text.
func (t clipToken) secretOnClipboard(marker *uint64, text []byte) clearResult {
	if marker != nil && *marker != t.marker || text == nil || sha256.Sum256(text) != t.digest {
		return clearReplaced
	}
	return clearCleared
}

type secretClipboard struct {
	set        func(context.Context, string) (clipToken, error)
	clear      func(context.Context, clipToken) clearResult
	warn       func()
	closing    atomic.Bool
	mu         operationGate
	timer      *time.Timer
	token      clipToken
	generation uint64
	held       bool
}

func newSecretClipboard() *secretClipboard {
	return &secretClipboard{set: setSecretClipboard, clear: clearSecretClipboard}
}

func (c *secretClipboard) copy(text string, ttl time.Duration) error {
	if text == "" || ttl <= 0 || c.closing.Load() {
		return errCopy
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing.Load() {
		return errCopy
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	token, err := c.set(ctx, text)
	if err != nil {
		return errCopy
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	c.generation++
	gen := c.generation
	c.token, c.held = token, true
	c.timer = time.AfterFunc(min(ttl, secretClipMax), func() { c.drop(gen, 0) })
	return nil
}

// Each attempt rechecks both the timer generation and native ownership.
// A failed read retains the token so shutdown still gets a chance to clear.
func (c *secretClipboard) attempt(ctx context.Context) bool {
	switch c.clear(ctx, c.token) {
	case clearCleared, clearReplaced:
		c.held = false
	}
	return !c.held
}

func (c *secretClipboard) drop(gen uint64, retry int) {
	c.mu.Lock()
	if c.closing.Load() || !c.held || gen != c.generation {
		c.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	done := c.attempt(ctx)
	cancel()
	if !done && retry < 6 {
		c.timer = time.AfterFunc((50*time.Millisecond)<<retry, func() { c.drop(gen, retry+1) })
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if !done && !c.closing.Load() && c.warn != nil {
		c.warn()
	}
}

func (c *secretClipboard) flush() {
	if c.closing.Swap(true) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), clipExitBudget)
	defer cancel()
	// Native calls (especially NSPasteboard) cannot be preempted by Go.
	finished := make(chan struct{})
	go func() {
		for {
			if c.mu.lock(ctx) != nil {
				return
			}
			if c.timer != nil {
				c.timer.Stop()
			}
			done := !c.held || c.attempt(ctx)
			c.mu.Unlock()
			if done {
				close(finished)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	select {
	case <-finished:
	case <-ctx.Done():
		if c.warn != nil {
			c.warn()
		}
	}
}
