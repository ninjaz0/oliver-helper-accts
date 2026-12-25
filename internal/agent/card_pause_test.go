package agent

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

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

// A queued removal from the old state waits behind a new sign-in. The new
// login starts at version one too, even if it belongs to a different device.
func TestOwnLoginLateRemovalLeavesNewSignInAlone(t *testing.T) {
	c, _ := newTestCore(t)
	k := c.cards
	old := cardLogin{CardID: "exc_one", DeviceID: "previous", Version: 1}
	next := cardLogin{CardID: old.CardID, DeviceID: "current", Version: 1}
	if err := k.files.put(next); err != nil {
		t.Fatal(err)
	}
	err := k.change(old, func(l cardLogin) error { k.files.drop(l.CardID); return nil })
	if _, ok := k.files.get(next.CardID); !ok || err != errCardChanged {
		t.Fatal("a stale removal retired the new sign-in")
	}
}

// The list of accounts may be from before somebody signed in for a new one. It
// says nothing about that login, which only this computer has.
func TestSignInOutlivesAnOlderList(t *testing.T) {
	for name, tc := range map[string]struct {
		heard time.Duration // after OpenAI gave the login
		kept  bool
	}{"older list": {-time.Second, true}, "newer list": {time.Second, false}} {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCore(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer srv.Close()
			configureLife(t, c, srv.URL)
			c.OpenAI.ChatGPTBaseURL, c.OpenAI.AuthBaseURL = srv.URL, srv.URL
			given := c.Now().Add(-10 * time.Second)
			c.exclusive, c.cardsAsked = &store.ExclusiveState{}, given.Add(tc.heard)
			if err := c.cards.files.put(cardLogin{DeviceID: c.cfg.DeviceID, CardID: "exc_one", Version: 1, Owed: owedSignIn, Flow: "flow", AgreedAt: given,
				Tokens: CodexAuthTokens{AccessToken: "fixture", RefreshToken: "fixture"}}); err != nil {
				t.Fatal(err)
			}
			c.cards.pass(t.Context())
			if _, kept := c.cards.files.get("exc_one"); kept != tc.kept {
				t.Fatal("kept:", kept)
			}
		})
	}
}

// A login whose access token is about to end was reported, and no answer came.
// The server may have it. A list from before says nothing about that, and
// renewing on a guess would use up what the server has.
func TestSignInIsNotRenewedOnAGuess(t *testing.T) {
	for name, tc := range map[string]struct {
		reported time.Duration // before now
		renews   bool
	}{"older list": {time.Second, false}, "newer list": {time.Minute, true}, "the clock was set back": {-time.Hour, true}} {
		t.Run(name, func(t *testing.T) {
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
			c.OpenAI.ChatGPTBaseURL, c.OpenAI.AuthBaseURL = srv.URL, srv.URL
			c.exclusive = &store.ExclusiveState{ExclusiveAccounts: []store.ExclusiveCard{{ID: "exc_one"}}}
			c.cardsAsked = c.Now().Add(-10 * time.Second)
			c.cards.reported["exc_one"] = c.Now().Add(-tc.reported)
			if err := c.cards.files.put(cardLogin{DeviceID: c.cfg.DeviceID, CardID: "exc_one", Version: 1, Owed: owedSignIn, Flow: "flow", AgreedAt: c.Now().Add(-time.Hour),
				Tokens: CodexAuthTokens{AccessToken: "fixture", RefreshToken: "fixture"}}); err != nil {
				t.Fatal(err)
			}
			c.cards.pass(t.Context())
			if _, kept := c.cards.files.get("exc_one"); !kept || asked.Load() > 0 != tc.renews {
				t.Fatal("kept:", kept, "renewals:", asked.Load())
			}
		})
	}
}
