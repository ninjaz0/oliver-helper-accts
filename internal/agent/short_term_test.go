package agent

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

// The two clocks of a computer do not show the same to the millisecond, so
// either may be the first to see an end. An end that the server has set takes the
// login back at once. Without one, the computer has slept or lost its contact:
// it asks first and leaves ChatGPT alone.
func TestEitherClockSeesTheEndFirst(t *testing.T) {
	const month = 28 * 24 * time.Hour
	for _, tc := range []struct {
		name        string
		ends        time.Duration // as the server says, zero for never
		sleep       time.Duration // after three seconds
		look        time.Duration // while the clocks still disagree
		asks, stays bool
	}{
		{name: "paused by its address", ends: 10 * time.Second, look: 10150 * time.Millisecond},
		{name: "paused, asleep meanwhile", ends: 10 * time.Second, sleep: time.Hour, look: 3500 * time.Millisecond},
		{name: "no end at all, no contact", look: 121 * time.Second, asks: true, stays: true},
		{name: "good, no contact", ends: month, look: 121 * time.Second, asks: true, stays: true},
		{name: "good, asleep", ends: month, sleep: time.Hour, look: 3500 * time.Millisecond, asks: true, stays: true},
		{name: "good, just before the usual end", ends: month, look: 119 * time.Second, stays: true},
	} {
		for _, lags := range []string{"neither", "the clock for terms", "the other clock"} {
			t.Run(tc.name+"/"+lags+" lags", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c, home := managedShare(t, "")
					app := desktopForTest(c)
					start := time.Now()
					var slept atomic.Int64
					clock := func(name string, asleep bool) func() time.Time {
						return func() time.Time {
							d := time.Since(start)
							if lags == name {
								d = d * 98 / 100
							}
							if asleep {
								d += time.Duration(slept.Load())
							}
							return start.Add(d)
						}
					}
					c.Steady, c.NowMono = clock("the clock for terms", true), clock("the other clock", false)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					c.runCtx = ctx
					ends := ""
					if tc.ends > 0 {
						ends = start.Add(tc.ends).UTC().Format(time.RFC3339Nano)
					}
					var err error
					c.confirm, err = confirmed(hub.ServerMessage{Decision: "active", ReqID: "r", ConnID: 1, GrantID: "g", Mode: "share", AccountID: "account", Generation: 42,
						ServerTime: start.UTC().Format(time.RFC3339Nano), EndsAt: ends, VerifyBy: &ends}, c.clock())
					if err != nil {
						t.Fatal(err)
					}
					go c.deadlineLoop(ctx)
					time.Sleep(3 * time.Second)
					slept.Store(int64(tc.sleep))
					time.Sleep(tc.look - 3*time.Second)
					synctest.Wait()
					c.lifeMu.Lock()
					asks := c.asking != nil
					c.lifeMu.Unlock()
					raw, err := os.ReadFile(filepath.Join(home, "auth.json"))
					if err != nil {
						t.Fatal(err)
					}
					if stays := string(raw) != personalLogin; asks != tc.asks || stays != tc.stays || app.running.Load() != tc.stays {
						t.Fatalf("asks %t, want %t. The login stays %t, want %t. ChatGPT runs %t", asks, tc.asks, stays, tc.stays, app.running.Load())
					}
				})
			})
		}
	}
}
