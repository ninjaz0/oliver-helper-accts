package agent

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A long retry delay must not consume the entire verification window.
func TestExpiryInterruptsRetryDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := managedShare(t, "")
		c.Steady = time.Now
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c.runCtx = ctx
		d := c.daemon
		d.ServerURL = "http://127.0.0.1:1"
		var attempts atomic.Int32
		d.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, errors.New("offline")
		})}
		now := c.clock()
		c.confirm = &confirmation{grantID: "g", mode: "share", sent: now, last: now, deadlineWall: now.wall.Add(32 * time.Second), deadlineMono: now.mono.Add(32 * time.Second)}
		go c.runV2(ctx, d, "", c.life.Epoch)
		go c.deadlineLoop(ctx)
		// Attempts at 0, 1, 3, 7, 15 and 31 seconds. Next ordinary attempt at 61.
		time.Sleep(31500 * time.Millisecond)
		synctest.Wait()
		before := attempts.Load()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if after := attempts.Load(); before == 0 || c.asking == nil || after == before {
			t.Fatalf("no fresh check at expiry: attempts %d -> %d, asking=%t", before, after, c.asking != nil)
		}
	})
}
