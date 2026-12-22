package main

import (
	"errors"
	"sync"
	"time"
)

const secretClipMax = 15 * time.Second

var errCopy = errors.New("复制失败，请重试")

// secretClipboard holds a copied password or code for a short time. It clears
// the clipboard only while it still holds that copy.
type secretClipboard struct {
	set   func(text string) (token uint64, err error)
	clear func(token uint64)

	mu    sync.Mutex
	timer *time.Timer
	token uint64
	held  bool
}

func newSecretClipboard() *secretClipboard {
	return &secretClipboard{set: setSecretClipboard, clear: clearSecretClipboard}
}

func (c *secretClipboard) copy(text string, ttl time.Duration) error {
	if text == "" || ttl <= 0 {
		return errCopy
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	token, err := c.set(text)
	if err != nil {
		// Never pass the cause on: nothing about a secret belongs in a log.
		return errCopy
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	c.token, c.held = token, true
	c.timer = time.AfterFunc(min(ttl, secretClipMax), func() { c.drop(token) })
	return nil
}

func (c *secretClipboard) drop(token uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.held && c.token == token {
		c.held = false
		c.clear(token)
	}
}

// flush clears a copy that is still held when the app quits.
func (c *secretClipboard) flush() {
	c.mu.Lock()
	token := c.token
	c.mu.Unlock()
	c.drop(token)
}
