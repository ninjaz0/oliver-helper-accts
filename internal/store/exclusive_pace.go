package store

import (
	"math"
	"slices"
	"time"
)

// How often the quota of an exclusive card is read, in seconds.
//
// Automatic switching does not change the usual rhythm. The use between two
// readings tells how long the quota will last, and the next reading is due
// halfway to its end. That is sooner than usual once the quota would be gone
// within 20 minutes, so it cannot run out unseen between two usual readings
// unless its use more than doubles. Only a card in use that another one can
// take over from is read so soon, see wantedReading.
const (
	quotaUsual    = 10 * 60
	quotaSoonest  = 60
	quotaRetry    = 2 * 60  // after a check that failed
	quotaPatience = 30      // with a card that could take over, before another one is asked for
	quotaShown    = 45 * 60 // how long pages show a reading: computers read idle cards every 30 minutes
)

// nextReading returns when a card has to be read again if it is used on like
// this, or 0 for the usual time. The card is as the reading before left it.
func (a *ExclusiveCard) nextReading(windows []ExclusiveWindow, now int64) int64 {
	next := float64(quotaUsual)
	for _, w := range windows {
		if w.Remaining == 0 {
			return 0 // nothing left to watch
		}
		reset := w.resets()
		used, since := 100-w.Remaining, reset-w.Seconds // on average, since the window began
		if i := slices.IndexFunc(a.Quota, w.continues); i >= 0 && a.sampledAt > 0 {
			used, since = a.Quota[i].Remaining-w.Remaining, max(since, a.sampledAt)
		} else if reset == 0 {
			continue
		}
		if used <= 0 || now <= since {
			continue
		}
		left := w.Remaining / used * float64(now-since)
		if reset == 0 || left < float64(reset-now) {
			next = min(next, left/2)
		}
	}
	// Whole percents can hide slow use, so return to the usual rhythm in steps.
	if a.dueAt > a.sampledAt {
		next = min(next, float64(2*(a.dueAt-a.sampledAt)))
	}
	if next >= quotaUsual {
		return 0
	}
	return now + int64(math.Ceil(max(next, quotaSoonest)))
}

func (w ExclusiveWindow) resets() int64 {
	t, err := time.Parse(time.RFC3339, w.ResetAt)
	if err != nil {
		return 0
	}
	return t.Unix()
}

// continues reports whether an earlier reading is of the same window. OpenAI's
// times can differ a little, and move on for a window that has not begun.
func (w ExclusiveWindow) continues(before ExclusiveWindow) bool {
	d := w.resets() - before.resets()
	return w.Seconds == before.Seconds && d >= -5*60 && d <= 5*60
}

// spent reports that the last reading found a limit used up which has not been
// reset since. That stays true however old the reading is.
func (a *ExclusiveCard) spent() bool {
	return a.hasSample && slices.ContainsFunc(a.Quota, func(w ExclusiveWindow) bool {
		return w.Remaining == 0 && (w.Seconds == 604800 || w.Seconds == 18000 && a.PlanType == "plus")
	})
}

// readTime is when a check began, in milliseconds. A computer's clock that is
// ahead gets no credit.
func (s *Store) readTime(q QuotaSnapshot) int64 {
	now := s.Now().UnixMilli()
	if q.ReadAt <= 0 {
		return now
	}
	return min(q.ReadAt, now)
}

// failedChecks follows checks of a card that fail one after the other. It is
// kept in memory only: after a restart it takes a while to know again.
type failedChecks struct {
	since, last int64
	server      bool // the last one was made with the server's own login
}

const (
	failedLong   = 60 * 60 // when a computer's failures are worth a word
	failedPause  = 10 * 60 // a computer that is on tries again every 2 minutes
	failedServer = 60 * 60 // the server waits longer after each failure
)

// noteCheck must only be called after the check has been committed.
func (s *Store) noteCheck(card string, failed, server bool) {
	now := s.Now().Unix()
	s.failedMu.Lock()
	defer s.failedMu.Unlock()
	if !failed {
		delete(s.failed, card)
		return
	}
	f, known := s.failed[card]
	if !known || now-f.last > failedPause {
		f.since = now
	}
	f.last, f.server = now, server
	if s.failed == nil {
		s.failed = map[string]failedChecks{}
	}
	s.failed[card] = f
}

// unreadable tells a card that cannot be read from one whose computer is off.
// Nobody tries to read that one, and its last check may have failed just
// because the computer was about to go.
func (s *Store) unreadable(card string, now int64) bool {
	s.failedMu.Lock()
	defer s.failedMu.Unlock()
	f, known := s.failed[card]
	if !known {
		return false
	}
	if f.server {
		return now-f.last <= failedServer
	}
	return now-f.last <= failedPause && now-f.since >= failedLong
}

// outdated reports that a later check is known already.
func (a *ExclusiveCard) outdated(readAt int64) bool { return readAt < a.readMs }

// CheckedSince reports whether somebody has read the card's quota, or tried to,
// at that time or later.
func (a *ExclusiveCard) CheckedSince(t int64) bool { return a.checkedAt >= t }

// substitutes lists the cards that may have quota left for a computer that
// uses the given one, in the order in which switching tries them.
func substitutes(cards []*ExclusiveCard, current int) []*ExclusiveCard {
	var out []*ExclusiveCard
	for i := range len(cards) - 1 {
		if a := cards[(current+1+i)%len(cards)]; a.delivers() && !a.spent() {
			out = append(out, a)
		}
	}
	return out
}

// wantedReading picks the card that has to be read now, so that a computer can
// go on when its own one runs out. The cards are in the order of switching. A
// computer without a second card has nothing to gain from more readings.
func wantedReading(cards []*ExclusiveCard, id string, now int64) *ExclusiveCard {
	i := slices.IndexFunc(cards, func(a *ExclusiveCard) bool { return a.ID == id })
	if i < 0 {
		return nil
	}
	current, others := cards[i], substitutes(cards, i)
	if len(others) == 0 {
		return nil
	}
	if !current.spent() {
		if !current.failed && current.dueAt > 0 && current.dueAt <= now {
			return current
		}
		return nil
	}
	trusted := func(a *ExclusiveCard) bool {
		_, ok := a.quotaState(now, ExclusiveSampleTTL)
		return ok
	}
	if slices.ContainsFunc(others, trusted) {
		if trusted(current) {
			return nil
		}
		return current // switching needs a reading of the last minute from both
	}
	// One that had quota left when it was read last, after the current one, still
	// does as far as anybody knows. Its turn comes again with the current one's.
	if slices.ContainsFunc(others, func(a *ExclusiveCard) bool { return a.hasSample && !a.failed && a.sampledAt >= current.sampledAt }) {
		return current
	}
	failed := func(a *ExclusiveCard) bool { return a.failed }
	if untried := slices.DeleteFunc(slices.Clone(others), failed); len(untried) > 0 {
		// The first one, but nobody waits forever for a reading that does not come.
		return untried[max(0, now-current.checkedAt)/quotaPatience%int64(len(untried))]
	}
	if i = slices.IndexFunc(others, func(a *ExclusiveCard) bool { return a.checkedAt <= now-quotaRetry }); i >= 0 {
		return others[i]
	}
	return nil
}
