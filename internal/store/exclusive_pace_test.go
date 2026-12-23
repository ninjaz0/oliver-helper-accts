package store

import (
	"slices"
	"testing"
	"time"
)

func TestNextReadingFollowsTheUse(t *testing.T) {
	const now = int64(1_800_000_000)
	five := func(left float64, resets time.Duration) ExclusiveWindow {
		return ExclusiveWindow{18000, left, FormatTime(now + int64(resets.Seconds()))}
	}
	week := func(left float64) ExclusiveWindow {
		return ExclusiveWindow{604800, left, FormatTime(now + 3*86400)}
	}
	type windows = []ExclusiveWindow
	for _, tc := range []struct {
		name    string
		before  windows // ten minutes ago
		planned time.Duration
		after   windows
		want    time.Duration // 0 is the usual time
	}{
		{"nobody uses it", windows{five(80, time.Hour), week(90)}, 0, windows{five(80, time.Hour), week(90)}, 0},
		{"it lasts for hours", windows{five(80, 4*time.Hour), week(90)}, 0, windows{five(78, 4*time.Hour), week(90)}, 0},
		{"it lasts for 20 minutes", windows{five(75, time.Hour), week(90)}, 0, windows{five(50, time.Hour), week(90)}, 0},
		{"it lasts for 14 minutes", windows{five(60, time.Hour), week(90)}, 0, windows{five(35, time.Hour), week(90)}, 7 * time.Minute},
		{"its last minute", windows{five(50, time.Hour), week(90)}, 0, windows{five(5, time.Hour), week(90)}, time.Minute},
		{"it is used up", windows{five(50, time.Hour), week(90)}, 0, windows{five(0, time.Hour), week(80)}, 0},
		{"the week runs out", windows{five(80, 4*time.Hour), week(4)}, 0, windows{five(78, 4*time.Hour), week(2)}, 5 * time.Minute},
		{"it starts again before it runs out", windows{five(20, 8*time.Minute), week(90)}, 0, windows{five(10, 8*time.Minute), week(90)}, 0},
		{"OpenAI's clock is not exact", windows{five(60, time.Hour+2*time.Second), week(90)}, 0, windows{five(35, time.Hour), week(90)}, 7 * time.Minute},
		{"since the window began", windows{five(3, -time.Second), week(90)}, 0, windows{five(60, 5*time.Hour-8*time.Minute), week(90)}, 6 * time.Minute},
		{"the window has not begun", windows{five(100, 5*time.Hour-10*time.Minute), week(90)}, 0, windows{five(100, 5*time.Hour), week(90)}, 0},
		{"first reading", nil, 0, windows{five(60, 5*time.Hour-8*time.Minute), week(90)}, 6 * time.Minute},
		{"no word on the end", windows{{18000, 60, ""}, week(90)}, 0, windows{{18000, 35, ""}, week(90)}, 7 * time.Minute},
		{"back to usual in steps", windows{five(10, time.Hour), week(90)}, 2 * time.Minute, windows{five(10, time.Hour), week(90)}, 4 * time.Minute},
		{"Pro has the week only", windows{week(4)}, 0, windows{week(2)}, 5 * time.Minute},
	} {
		a := ExclusiveCard{Quota: tc.before}
		if tc.before != nil {
			a.sampledAt = now - 600
		}
		if tc.planned > 0 {
			a.dueAt = a.sampledAt + int64(tc.planned.Seconds())
		}
		want := int64(0)
		if tc.want > 0 {
			want = now + int64(tc.want.Seconds())
		}
		if got := a.nextReading(tc.after, now); got != want {
			t.Errorf("%s: in %d s, want %v", tc.name, got-now, tc.want)
		}
	}
}

// paced is an owner with one computer and automatic switching.
type paced struct {
	*poolFixture
	owner, computer string
	wanted          []string // what was asked for with the last evaluation
}

func newPaced(t *testing.T) *paced {
	f := &paced{poolFixture: newPoolFixture(t)}
	f.owner = exclusiveUser(t, f.st, "alice")
	f.computer = f.device(f.owner)
	f.st.OnExclusiveWanted = func(device, card string, itself bool) {
		if device != f.computer || itself {
			t.Errorf("%s asked for %s, itself=%t", device, card, itself)
		}
		f.wanted = append(f.wanted, card)
	}
	exclusiveOK(t, f.st.SetExclusiveAutoSwitch(f.owner, true, "tenant"))
	return f
}

func (f *paced) after(d time.Duration) { f.now = f.now.Add(d) }

// want evaluates the switching and checks the card in use and the one to read.
func (f *paced) want(current, reading string) {
	f.t.Helper()
	f.wanted = nil
	exclusiveOK(f.t, f.st.EvaluateExclusive(f.owner))
	s, err := f.st.ExclusiveState(f.owner, f.computer)
	exclusiveOK(f.t, err)
	if s.ExclusiveCurrentID != current {
		f.t.Fatalf("uses %s, want %s", s.ExclusiveCurrentID, current)
	}
	seen := ""
	if s.Wanted != nil {
		seen = s.Wanted.ID
	}
	if seen != reading || !slices.Equal(f.wanted, slices.DeleteFunc([]string{reading}, func(id string) bool { return id == "" })) {
		f.t.Fatalf("to read: %q and %v, want %q", seen, f.wanted, reading)
	}
}

func (f *paced) fail(id string) {
	f.t.Helper()
	_, err := f.st.SaveExclusiveQuota(loadExclusiveTest(f.t, f.st, id), "plus", QuotaSnapshot{}, "读取失败", false)
	exclusiveOK(f.t, err)
}

func (f *paced) exhausted() bool {
	f.t.Helper()
	s, err := f.st.ExclusiveState(f.owner, f.computer)
	exclusiveOK(f.t, err)
	return s.ExclusiveAllExhausted
}

func TestOnlyACardInUseIsReadSooner(t *testing.T) {
	f := newPaced(t)
	a := f.assign(f.owner, "a", "plus")
	f.want(a, "")
	f.after(10 * time.Minute)
	f.sample(a, 50, 0) // gone in 10 minutes
	f.after(5 * time.Minute)
	f.want(a, "") // there is nothing to switch to

	b := f.assign(f.owner, "b", "plus")
	f.want(a, a)
	exclusiveOK(t, f.st.SetExclusiveAutoSwitch(f.owner, false, "tenant"))
	f.want(a, "")
	exclusiveOK(t, f.st.SetExclusiveAutoSwitch(f.owner, true, "tenant"))
	_, err := f.st.db.Exec(`UPDATE devices SET dispatch_enabled=0 WHERE id=?`, f.computer)
	exclusiveOK(t, err)
	f.want(a, "") // its user has stopped hosting
	_, err = f.st.db.Exec(`UPDATE devices SET dispatch_enabled=1 WHERE id=?`, f.computer)
	exclusiveOK(t, err)
	f.want(a, a)

	f.fail(a)
	f.want(a, "") // checks that fail keep their own rhythm
	f.sample(a, 60, 0)
	f.want(a, "")

	// Somebody else uses up the other card.
	f.sample(b, 20, 0)
	f.after(5 * time.Minute)
	f.sample(b, 80, 0)
	f.sample(a, 60, 0)
	f.after(2 * time.Minute)
	f.want(a, "")
	f.sample(b, 100, 0)
	f.after(5 * time.Minute)
	f.sample(a, 90, 0) // gone within a minute, but there is no card left to go on with
	f.after(time.Minute)
	f.want(a, "")
}

func TestUsedUpCardAsksForTheNextOne(t *testing.T) {
	f := newPaced(t)
	ids := []string{f.assign(f.owner, "a", "plus"), f.assign(f.owner, "b", "plus"), f.assign(f.owner, "c", "plus"), f.assign(f.owner, "d", "plus")}
	slices.Sort(ids) // all end at the same time
	a, b, c, d := ids[0], ids[1], ids[2], ids[3]
	exclusiveOK(t, f.setCurrent(f.owner, a))
	f.sample(b, 100, 0)
	f.after(5 * time.Minute)
	f.want(a, "")

	// b is known to be used up, so c is the next.
	f.sample(a, 100, 0)
	f.want(a, c)
	if f.exhausted() {
		t.Fatal("c and d are left")
	}
	f.fail(c)
	f.want(a, d)
	f.fail(d)
	f.want(a, "")
	if !f.exhausted() {
		t.Fatal("nothing is left")
	}
	f.after(2 * time.Minute)
	f.want(a, c) // like every check that failed
	f.sample(c, 0, 0)
	f.want(a, a) // a reading of two minutes ago does not count for a switch
	f.sample(a, 100, 0)
	f.want(c, "")

	// Everything is used up. That stays known, and nobody asks again.
	for _, id := range []string{a, c, d} {
		f.sample(id, 100, 0)
	}
	for range 3 {
		f.want(c, "")
		if !f.exhausted() {
			t.Fatal("something is left")
		}
		f.after(10 * time.Minute)
	}

	// The current one is not read any more, its computer is away. Nobody goes on
	// asking about the others.
	f.sample(a, 0, 0)
	f.want(c, c)
	for range 5 {
		f.after(10 * time.Minute)
		f.want(c, c)
	}
	f.sample(a, 100, 0)

	// A card that never answers does not keep the others waiting.
	f.sample(a, 0, 0)
	f.sample(b, 0, 0)
	f.after(2 * time.Minute)
	f.sample(c, 100, 0)
	f.want(c, a)
	f.after(30 * time.Second)
	f.want(c, b)
	f.after(30 * time.Second)
	f.want(c, a)
}

// Readings are rarely fresh when a card is gone. The one that takes its place
// must not be known to be used up.
func TestLostCardIsReplacedByOneWithQuota(t *testing.T) {
	for _, how := range []string{"relogin", "end"} {
		f := newPaced(t)
		ids := []string{f.assign(f.owner, "a", "plus"), f.assign(f.owner, "b", "plus"), f.assign(f.owner, "c", "plus")}
		slices.Sort(ids)
		a, b, c := ids[0], ids[1], ids[2]
		exclusiveOK(t, f.setCurrent(f.owner, a))
		f.sample(b, 100, 0)
		f.after(5 * time.Minute)
		if how == "end" {
			_, err := f.st.db.Exec(`UPDATE exclusive_accounts SET ends_at=? WHERE id=?`, f.unix(0), a)
			exclusiveOK(t, err)
		} else {
			_, err := f.st.SaveExclusiveQuota(loadExclusiveTest(t, f.st, a), "plus", QuotaSnapshot{}, "授权已失效", true)
			exclusiveOK(t, err)
		}
		f.want(c, "")
	}
}
