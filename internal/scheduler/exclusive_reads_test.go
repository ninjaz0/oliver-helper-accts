package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

// quotaWorld plays OpenAI for the cards of one owner. Their quota goes down
// while a computer uses them, and every request for it is counted.
type quotaWorld struct {
	*healthFixture
	owner string
	cards []*worldCard // in the order of switching
	// speed is the share of the 5-hour limit that is used, in percent per minute.
	speed func(at time.Duration) float64
	fails func(card string) bool
	begin time.Time

	computer string
	current  *worldCard
	empty    time.Duration   // since when the computer could have had another card, -1 if it works
	waits    []time.Duration // from then to each switch
	wrong    []string        // switches away from a card with quota, or to one without
}

type worldCard struct {
	id, name         string
	five, week       float64 // left
	fiveEnd, weekEnd time.Time
	reads            []time.Duration
}

func (c *worldCard) empty() bool { return c.five <= 0 || c.week <= 0 }

// pass lets a window end. The next one begins with its first use.
func (c *worldCard) pass(now time.Time) {
	if !c.fiveEnd.IsZero() && !now.Before(c.fiveEnd) {
		c.five, c.fiveEnd = 100, time.Time{}
	}
	if !c.weekEnd.IsZero() && !now.Before(c.weekEnd) {
		c.week, c.weekEnd = 100, time.Time{}
	}
}

func newQuotaWorld(t *testing.T, cards ...string) *quotaWorld {
	w := &quotaWorld{healthFixture: newHealthFixture(t), empty: -1, speed: func(time.Duration) float64 { return 0 }}
	w.owner = w.tenant(nil)
	w.must(w.st.UpdateTenant(w.owner, store.TenantInput{Name: "owner", MaxDevices: 1, UserKind: store.UserKindExclusive}, "platform"))
	w.computer, _ = w.device(w.owner)
	w.set(w.answer, nil, nil)
	for i, name := range cards {
		email := name + "@example.test"
		id, err := w.st.CreateExclusive(store.ExclusiveInput{Email: email, Password: "fake-password", TOTPSecret: "JBSWY3DPEHPK3PXP", ValidDays: int64(20 + i)}, "platform")
		w.must(err)
		w.cards = append(w.cards, &worldCard{id: id, name: name, five: 100, week: 100})
		w.must(w.st.SaveExclusiveLogin(id, 0, store.AccountUpsertInput{
			Email: email, PlanType: "plus", ChatGPTAccountID: id, ChatGPTUserID: id, ATExpiresAt: w.clock().Add(9 * 24 * time.Hour).Unix(),
			Bundle: vault.TokenBundle{AccessToken: "at-" + id, RefreshToken: "rt-" + id, ChatGPTAccountID: id}, SourceKind: "login", Actor: "platform",
		}))
		_, err = w.coord.CheckExclusive(t.Context(), id)
		w.must(err)
		w.must(w.st.AssignExclusive(id, w.owner, "", "platform"))
	}
	w.must(w.st.SetExclusiveAutoSwitch(w.owner, true, "tenant"))
	for _, c := range w.cards {
		c.reads = nil
	}
	w.begin = w.clock()
	w.current = w.selected()
	return w
}

func (w *quotaWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *quotaWorld) card(id string) *worldCard {
	i := slices.IndexFunc(w.cards, func(c *worldCard) bool { return c.id == id })
	if i < 0 {
		return nil
	}
	return w.cards[i]
}

func (w *quotaWorld) selected() *worldCard {
	w.t.Helper()
	s, err := w.st.ExclusiveState(w.owner, w.computer)
	w.must(err)
	return w.card(s.ExclusiveCurrentID)
}

// answer is OpenAI's, a second after the question and in whole percents.
func (w *quotaWorld) answer(rw http.ResponseWriter, r *http.Request) {
	w.advance(time.Second)
	now := w.clock()
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.card(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer at-"))
	if c == nil {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	c.reads = append(c.reads, now.Sub(w.begin))
	if w.fails != nil && w.fails(c.name) {
		rw.WriteHeader(http.StatusBadGateway)
		return
	}
	c.pass(now)
	window := func(left float64, end time.Time, seconds int64) map[string]any {
		if end.IsZero() {
			end = now.Add(time.Duration(seconds) * time.Second)
		}
		used := 100.0
		if left > 0 {
			used = min(99, math.Floor(100-left))
		}
		return map[string]any{"used_percent": used, "limit_window_seconds": seconds, "reset_at": end.Unix()}
	}
	_ = json.NewEncoder(rw).Encode(map[string]any{"plan_type": "plus", "rate_limit": map[string]any{
		"allowed": true, "primary_window": window(c.five, c.fiveEnd, 18000), "secondary_window": window(c.week, c.weekEnd, 604800)}})
}

// run lets time pass until then. The scheduler looks at the cards when it does
// in earnest: every 15 and every 30 seconds.
func (w *quotaWorld) run(until time.Duration) {
	w.t.Helper()
	const step = 15 * time.Second
	last := w.clock()
	for {
		at := w.clock().Sub(w.begin)
		if at >= until {
			return
		}
		w.advance(step - at%step)
		now := w.clock()
		at = now.Sub(w.begin)
		w.mu.Lock()
		w.use(now, at, now.Sub(last))
		last = now
		w.mu.Unlock()

		w.coord.runExpiryPass(w.t.Context())
		if at%(2*step) == 0 {
			w.coord.runExclusivePass(w.t.Context())
		}
		if c, ok := any(w.coord).(interface{ readSoon(context.Context) }); ok {
			c.readSoon(w.t.Context())
		}
		if next := w.selected(); next != w.current {
			at = w.clock().Sub(w.begin)
			if !w.current.empty() || next.empty() {
				w.wrong = append(w.wrong, fmt.Sprintf("%v: %s to %s", at, w.current.name, next.name))
			}
			if w.empty >= 0 {
				w.waits = append(w.waits, at-w.empty)
			}
			w.current, w.empty = next, -1
		}
	}
}

func (w *quotaWorld) use(now time.Time, at, took time.Duration) {
	others := false
	for _, c := range w.cards {
		c.pass(now)
		others = others || c != w.current && !c.empty()
	}
	c := w.current
	if used := w.speed(at) * took.Minutes(); used > 0 && !c.empty() {
		if c.fiveEnd.IsZero() {
			c.fiveEnd = now.Add(5 * time.Hour)
		}
		if c.weekEnd.IsZero() {
			c.weekEnd = now.Add(7 * 24 * time.Hour)
		}
		c.five, c.week = c.five-used, c.week-used*0.3
	}
	if !c.empty() || !others {
		w.empty = -1
	} else if w.empty < 0 {
		w.empty = at
	}
}

// asked counts the requests for a card in some span of time.
func (c *worldCard) asked(from, to time.Duration) (n int) {
	for _, at := range c.reads {
		if at > from && at <= to {
			n++
		}
	}
	return n
}

func steadily(percent float64) func(time.Duration) float64 {
	return func(time.Duration) float64 { return percent }
}

// How often OpenAI is asked while cards switch by themselves. Up to 0.6.0 every
// card was read every 90 seconds, 40 times an hour.
func TestQuotaIsReadMoreOftenOnlyBeforeASwitch(t *testing.T) {
	const minute = time.Minute
	sound := func(t *testing.T, w *quotaWorld, switches int, late time.Duration) {
		t.Helper()
		if len(w.wrong) != 0 || len(w.waits) != switches || switches > 0 && slices.Max(w.waits) > late {
			t.Fatalf("want %d switches within %v, got %v, wrong ones %v", switches, late, w.waits, w.wrong)
		}
	}
	exact := func(t *testing.T, c *worldCard, from, to time.Duration, want int) {
		t.Helper()
		if n := c.asked(from, to); n != want {
			t.Fatalf("card %s was read %d times from %v to %v, want %d: %v", c.name, n, from, to, want, c.reads)
		}
	}

	t.Run("usual", func(t *testing.T) {
		w := newQuotaWorld(t, "one", "two")
		w.speed = steadily(0.2)
		w.run(4 * time.Hour)
		sound(t, w, 0, 0)
		exact(t, w.cards[0], 0, 4*time.Hour, 22) // 160 before
		exact(t, w.cards[1], 0, 4*time.Hour, 22)
	})
	t.Run("runs out", func(t *testing.T) {
		w := newQuotaWorld(t, "one", "two")
		w.speed = steadily(1) // for 100 minutes
		w.run(3 * time.Hour)
		sound(t, w, 1, 80*time.Second)
		one, two := w.cards[0], w.cards[1]
		exact(t, one, 0, 80*minute, 7)
		exact(t, one, 80*minute, 100*minute, 4) // the last 20 minutes, 13 before
		exact(t, one, 100*minute, 102*minute, 1)
		exact(t, two, 0, 100*minute, 9) // only at the switch it is read out of turn
		exact(t, two, 100*minute, 102*minute, 1)
		exact(t, one, 102*minute, 3*time.Hour, 7)
		exact(t, two, 102*minute, 3*time.Hour, 7)
	})
	t.Run("pause before the end", func(t *testing.T) {
		w := newQuotaWorld(t, "one", "two")
		w.speed = func(at time.Duration) float64 {
			if at < 97*minute {
				return 1
			}
			return 0
		}
		w.run(4 * time.Hour)
		sound(t, w, 0, 0)
		if n := w.cards[0].asked(97*minute, 127*minute); n > 6 {
			t.Fatal("read", n, "times although nobody goes on")
		}
		exact(t, w.cards[0], 127*minute, 4*time.Hour, 11)
	})
	t.Run("one card", func(t *testing.T) {
		w := newQuotaWorld(t, "one")
		w.speed = steadily(1)
		w.run(3 * time.Hour)
		exact(t, w.cards[0], 0, 3*time.Hour, 17) // 120 before
	})
	t.Run("sudden use", func(t *testing.T) {
		// The worst case: idle for hours, and used up right after a reading.
		w := newQuotaWorld(t, "one", "two")
		w.run(2 * time.Hour)
		begin := w.cards[0].reads[len(w.cards[0].reads)-1]
		w.speed = steadily(50)
		w.run(begin + 15*minute)
		sound(t, w, 1, 9*minute)
	})
	t.Run("next card does not answer", func(t *testing.T) {
		w := newQuotaWorld(t, "one", "two", "three")
		w.speed = steadily(2)
		w.fails = func(card string) bool { return card == "two" }
		w.run(55 * minute)
		sound(t, w, 1, 80*time.Second)
		if w.current != w.cards[2] {
			t.Fatal("uses", w.current.name)
		}
	})
}

// A card that was read while it waited for its turn in the usual pass is not
// read again.
func TestUsualPassSkipsWhatWasJustRead(t *testing.T) {
	w := newQuotaWorld(t, "one")
	w.advance(11 * time.Minute)
	free := w.coord.lockAccount(w.cards[0].id)
	done := make(chan struct{})
	go func() { defer close(done); w.coord.runExclusivePass(t.Context()) }()
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		w.coord.locksMu.Lock()
		waiting := w.coord.accLocks["account:"+w.cards[0].id].refs > 1
		w.coord.locksMu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(until) {
			t.Fatal("the pass did not come to the card")
		}
	}
	w.must(w.coord.checkExclusiveLocked(t.Context(), w.cards[0].id, true))
	free()
	<-done
	if n := len(w.cards[0].reads); n != 1 {
		t.Fatal("read", n, "times")
	}
}
