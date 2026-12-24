package agent

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// A quota pass may be working on a different card when a pause or an
// administrator's decision arrives. The next request needs a current verdict.
func TestOwnLoginRechecksBeforeReadingQuota(t *testing.T) {
	for _, change := range []string{"pause", "refused", "ended"} {
		t.Run(change, func(t *testing.T) {
			c, _ := newTestCore(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/agent/v1/exclusive/quota" {
					t.Error("used a login after", change)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer srv.Close()
			configureLife(t, c, srv.URL)
			c.OpenAI.ChatGPTBaseURL = srv.URL
			const id = "exc_one"
			c.exclusive = &store.ExclusiveState{ExclusiveAccounts: []store.ExclusiveCard{{ID: id, Login: store.LoginDevice, LoginVersion: 1}}}
			c.cardsAsked = c.Now()
			if err := c.cards.files.put(cardLogin{DeviceID: c.cfg.DeviceID, CardID: id, Version: 1, Tokens: CodexAuthTokens{AccessToken: "fixture"}}); err != nil {
				t.Fatal(err)
			}
			v, ok := c.cardView()
			if !ok {
				t.Fatal("no current state")
			}
			switch change {
			case "pause":
				c.hearAddressLocked(nil, &AddressPause{Rule: "score"}, c.clock())
			case "refused":
				c.forgetCardsLocked()
			case "ended":
				c.exclusive = &store.ExclusiveState{}
			}
			c.cards.readQuotas(t.Context(), v)
		})
	}
}
