package server

import (
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// waiting is a computer without a login whose address reports, in the state in
// which the score is asked before anything is handed out.
func (e *ipEnv) waiting(name string) *ipDev {
	e.Helper()
	d := e.computer(name)
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	return d
}

// A pause that comes before the login has taken over. The computer does not wait
// for a lookup any more, and its address is asked about as rarely as that of any
// other paused one.
func TestPauseBeforeTheLoginEndsTheWait(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.src.score[ipUS] = 41
	e.rules(store.IPOff, store.IPPause)
	e.sample(d)
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if !e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("did not wait")
	}
	e.look()
	e.s.releaseIP()
	e.want(d, "score")
	e.run(time.Hour)
	e.want(d, "score")
	if n := len(e.src.calls); n != 1 {
		t.Fatal("asked", n, "times about the address of a paused computer within an hour")
	}
	e.s.ip.mu.Lock()
	defer e.s.ip.mu.Unlock()
	if len(e.s.ip.back) != 0 {
		t.Fatal("still waits")
	}
}

// A round that starts while a lookup is under way still lists that address. Its
// answer must not be asked for once more.
func TestOneLookupForOneSignin(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t)
	d := e.waiting("one")
	e.src.score[ipUS] = 90
	e.rules(store.IPOff, store.IPPause)
	e.sample(d)
	e.must(e.st.RecordClientPresence(d.id, "clean"))
	if !e.s.holdBackIP(d.id, d.conn) {
		t.Fatal("did not wait")
	}
	e.src.during = func() { e.must(e.s.watchIP(t.Context())) }
	e.must(e.s.watchIP(t.Context()))
	e.s.nextIPLookup(t.Context())
	e.src.during = nil
	e.s.nextIPLookup(t.Context()) // it was told to, during the first one
	if n := len(e.src.calls); n != 1 {
		t.Fatal("asked", n, "times")
	}
}
