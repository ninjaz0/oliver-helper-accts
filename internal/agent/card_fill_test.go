package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
)

// A delivery can still wait for a login when the pause begins, or when its
// connection has ended already. It does not renew the login then.
func TestDeliveryRenewsNothingWhilePaused(t *testing.T) {
	for _, when := range []string{"paused", "disconnected", "usual"} {
		t.Run(when, func(t *testing.T) {
			c, _ := newTestCore(t)
			var asked atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/oauth/token" {
					asked.Add(1)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer srv.Close()
			configureLife(t, c, srv.URL)
			c.OpenAI.AuthBaseURL = srv.URL
			const id = "exc_one"
			if err := c.cards.files.put(cardLogin{DeviceID: c.cfg.DeviceID, CardID: id, Version: 1, Tokens: CodexAuthTokens{AccessToken: "ended", RefreshToken: "good"}}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch when {
			case "paused":
				c.hearAddressLocked(nil, &AddressPause{Rule: "score"}, c.clock())
			case "disconnected":
				cancel()
			}
			if err := c.cards.fill(ctx, &hub.ServerMessage{AccountID: id, Generation: 1}); err == nil {
				t.Fatal("delivered a login that has ended")
			}
			if used := asked.Load() > 0; used != (when == "usual") {
				t.Fatal("asked OpenAI", asked.Load(), "times")
			}
			if l, ok := c.cards.files.get(id); !ok || l.Version != 1 || l.Tokens.RefreshToken != "good" {
				t.Fatal("the login is gone")
			}
		})
	}
}
