package agent

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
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
		reported uint64
		renews   bool
	}{"older list": {8, false}, "the same moment": {7, false}, "newer list": {6, true}} {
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
			c.cardsAsked, c.cardsSeq = c.Now(), 7
			c.cards.reported["exc_one"] = tc.reported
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

// How long a refused report waits. A server that only has trouble hears of it
// soon after it is back.
func TestRefusedReportWaits(t *testing.T) {
	c, _ := newTestCore(t)
	k, now := c.cards, time.Now()
	c.Now = func() time.Time { return now }
	for _, tc := range []struct {
		err  error
		most time.Duration
	}{
		{&refusal{status: http.StatusConflict}, cardTellRetry}, {&refusal{status: http.StatusTooManyRequests}, cardTellRetry},
		{errors.New("disk full"), cardTellRetry}, {&refusal{status: http.StatusBadGateway}, cardTellSoon},
	} {
		delete(k.refuse, "exc_one")
		for want := cardTellAgain; want < 4*tc.most; want *= 2 {
			k.tellLater("exc_one", tc.err)
			wait, start := min(want, tc.most), now
			if now = start.Add(wait - time.Millisecond); !k.refused("exc_one") || k.refused("exc_two") {
				t.Fatal(tc.err, "does not wait for", wait)
			}
			if now = start.Add(wait); k.refused("exc_one") {
				t.Fatal(tc.err, "waits for longer than", wait)
			}
		}
		k.tellLater("exc_one", tc.err)
		if now = now.Add(-time.Hour); k.refused("exc_one") {
			t.Fatal("waits for a clock that was set back")
		}
	}
}

// The list says that a login is over while its report still has to wait. The next
// login for that card is reported at once.
func TestNextLoginDoesNotWaitForTheLastRefusal(t *testing.T) {
	c, _ := newTestCore(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	configureLife(t, c, srv.URL)
	c.OpenAI.AuthBaseURL = srv.URL
	k := c.cards
	const id = "exc_one"
	if err := k.files.put(cardLogin{DeviceID: c.cfg.DeviceID, CardID: id, Version: 2, Owed: owedRenewal, Tokens: CodexAuthTokens{AccessToken: "fixture", RefreshToken: "fixture"}}); err != nil {
		t.Fatal(err)
	}
	for range 9 {
		k.tellLater(id, &refusal{status: http.StatusConflict})
	}
	c.exclusive, c.cardsAsked = &store.ExclusiveState{ExclusiveAccounts: []store.ExclusiveCard{{ID: id, Login: store.LoginRequired}}}, c.Now()
	k.pass(t.Context())
	if _, ok := k.files.get(id); ok || k.refused(id) {
		t.Fatal("kept the login", ok, "or its wait", k.refused(id))
	}
}

// The list of accounts was asked for while the last report was still under way. It
// may be from before the server took the login, and says nothing about that.
func TestListFromDuringAReportDoesNotCount(t *testing.T) {
	c, _ := newTestCore(t)
	var renewals atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			renewals.Add(1)
		case strings.HasSuffix(r.URL.Path, "/exclusive/login/result"):
			c.mu.Lock()
			c.stateRefreshSeq++ // as readCloudGrants does when it begins
			c.mu.Unlock()
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	configureLife(t, c, srv.URL)
	c.OpenAI.ChatGPTBaseURL, c.OpenAI.AuthBaseURL = srv.URL, srv.URL
	k := c.cards
	l := cardLogin{DeviceID: c.cfg.DeviceID, CardID: "exc_one", Version: 1, Owed: owedSignIn, Flow: "flow", Tokens: CodexAuthTokens{AccessToken: "fixture", RefreshToken: "fixture"}}
	if err := k.files.put(l); err != nil {
		t.Fatal(err)
	}
	if _, err := k.tell(t.Context(), l); err == nil {
		t.Fatal("reported")
	}
	heard := func(seq uint64) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.exclusive = &store.ExclusiveState{ExclusiveAccounts: []store.ExclusiveCard{{ID: "exc_one"}}}
		c.cardsAsked, c.cardsSeq = c.Now(), seq
	}
	during := c.stateRefreshSeq
	heard(during)
	if _, err := k.settle(t.Context(), l); err == nil || renewals.Load() != 0 {
		t.Fatal("goes by a list from during the report", err, renewals.Load())
	}
	heard(during + 1)
	if _, err := k.settle(t.Context(), l); err == nil || renewals.Load() != 1 {
		t.Fatal("does not go by a newer list", err, renewals.Load())
	}
}

// Somebody clicks while the disk is full, and the server does not answer either.
// Then the login may be gone. Nothing says that it completes itself later.
func TestSignInWithAFullDiskSaysSo(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("nothing keeps this user from writing")
	}
	was := unreportedWait
	t.Cleanup(func() { unreportedWait = was })
	unreportedWait = time.Second
	c, _ := newTestCore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			_, _ = w.Write([]byte(`{"access_token":"new","refresh_token":"new","id_token":"new","expires_in":3600}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	configureLife(t, c, srv.URL)
	c.OpenAI.ChatGPTBaseURL, c.OpenAI.AuthBaseURL = srv.URL, srv.URL
	c.exclusive = &store.ExclusiveState{ExclusiveAccounts: []store.ExclusiveCard{{ID: "exc_one"}}}
	c.cardsAsked, c.cardsSeq = c.Now(), 1
	k := c.cards
	l := cardLogin{DeviceID: c.cfg.DeviceID, CardID: "exc_one", Version: 1, Owed: owedSignIn, Flow: "flow", Tokens: CodexAuthTokens{AccessToken: "fixture", RefreshToken: "fixture"}}
	if err := k.files.put(l); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(k.files.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(k.files.dir, 0o700) })
	s := &cardSignin{CardSignin: CardSignin{CardID: l.CardID}}
	if err := k.report(t.Context(), s, l, 1); err != errNotSaved || s.Kept {
		t.Fatal(err, s.Kept)
	}
}
