package agent_test

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// anyOrder plays what a person, the server and the network do in any order, and
// checks every login at the moment when it is written. What is right follows from
// what the person did and from the files, never from what the program has noted.
type anyOrder struct {
	*likeBefore
	r     *rand.Rand
	late  chan struct{} // holds lists back that were asked for before
	holds bool
	flips string // the card that the server selects right before the next connection
	calls sync.WaitGroup
	flows []cardFlow // all sign-ins, the newest is last

	mu     sync.Mutex
	last   string          // the name of the login in place
	never  map[string]bool // cancelled, and nobody has asked for it since
	idle   bool            // stopped or quit, and nobody has asked for anything since
	ended  int64           // the number of the click that did that
	log    []string
	faults []string
}

type cardFlow struct {
	name, flow, at string
	n              int64
	done           bool
	cancelled      bool
	gone           bool // the program has started again since, and with it the shell of Windows
}

func (o *anyOrder) say(format string, a ...any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.log = append(o.log, fmt.Sprintf(format, a...))
}

// look is called for every write, and nothing else changes on this computer
// meanwhile.
func (o *anyOrder) look() {
	name := o.place()
	o.mu.Lock()
	defer o.mu.Unlock()
	if name == o.last {
		return
	}
	o.last = name
	o.log = append(o.log, "    in place: "+name)
	switch name {
	case "own":
		return
	case "one", "two":
	default:
		return // It is just being written.
	}
	if o.never[name] {
		o.faults = append(o.faults, name+" was cancelled")
	}
	if o.idle {
		o.faults = append(o.faults, name+" comes by itself")
	}
	for other := range o.never {
		if other != name {
			delete(o.never, other) // The server may go back to it now.
		}
	}
}

func newAnyOrder(t *testing.T, seed uint64) *anyOrder {
	r := rand.New(rand.NewPCG(seed, 2))
	// Windows, a Mac with the background service, and one without.
	mode := []string{"embedded", "background", "session"}[r.IntN(3)]
	o := &anyOrder{r: r, never: map[string]bool{}, late: make(chan struct{})}
	o.likeBefore = newLikeBefore(t, mode, r.IntN(4) == 0)
	o.last = o.place()
	o.say("%s, %s in place", mode, o.last)
	inner, answers := o.server.Config.Handler, o.instead.Load()
	between := func(w http.ResponseWriter, r *http.Request) bool {
		o.mu.Lock()
		late, holds := o.late, o.holds
		flips := ""
		if r.URL.Path == "/agent/v2/stream" && o.streams.Load() == "good" {
			flips, o.flips = o.flips, ""
		}
		o.mu.Unlock()
		if flips != "" {
			o.say("right before a connection the server selects %s", flips)
			_ = o.db.SetExclusiveCurrent(o.tenant, o.device(), o.ids[flips], "platform")
		}
		if r.URL.Path != "/agent/v1/state" || !holds || r.Header.Get("X-Asked-Before") != "" {
			return (*answers)(w, r)
		}
		o.asked.Add(1)
		r.Header.Set("X-Asked-Before", "1")
		rec := httptest.NewRecorder()
		inner.ServeHTTP(rec, r)
		select {
		case <-late:
		case <-time.After(3 * time.Second):
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return true
	}
	o.instead.Store(&between)
	o.u.writes = func(string) error { o.look(); return nil }
	if o.runs {
		agent.RefusesWrites(o.u.core, o.u.writes)
	}
	return o
}

// chooses does what the shell does for a click, and for the end of a sign-in. at
// is the number of the click. It takes as long as it likes.
func (o *anyOrder) chooses(name, at string) {
	if !o.runs {
		o.opens(agent.Build)
	}
	c := o.u.core
	mode := map[bool]string{true: "auto", false: "session"}[o.u.mode == "background"]
	wait := time.Duration(o.r.IntN(3)) * 40 * time.Millisecond
	o.calls.Go(func() {
		time.Sleep(wait) // on its way through the shell
		if c.Snapshot().Lifecycle.Intent == "stopped" {
			if _, err := c.Call(o.t.Context(), "set_hosting_intent", json.RawMessage(`{"intent":"`+mode+`","id":"`+o.ids[name]+`",`+at+`}`)); err != nil {
				o.say("    %s %s: %v", name, at, err)
				return
			}
			time.Sleep(wait)
		}
		_, err := c.Call(o.t.Context(), "set_exclusive_current", json.RawMessage(`{"id":"`+o.ids[name]+`",`+at+`}`))
		o.say("    %s %s: %v", name, at, err)
	})
}

func (o *anyOrder) click(name string) {
	at := nextClick()
	o.say("click %s, %s", name, at)
	o.mu.Lock()
	delete(o.never, name)
	o.idle = false
	o.mu.Unlock()
	o.chooses(name, at)
}

func (o *anyOrder) signs(name string, finish, spare bool) {
	if !o.runs {
		o.opens(agent.Build)
	}
	if n := len(o.flows); n > 0 && !o.flows[n-1].cancelled {
		o.calls.Wait() // The shell runs one at a time.
	}
	at := nextClick()
	f := cardFlow{name: name, at: at, n: clicksMade.Load()}
	o.say("signs in to %s, %s, to the end: %v, only to take over: %v", name, at, finish, spare)
	if !spare {
		o.mu.Lock()
		delete(o.never, name)
		o.mu.Unlock()
	}
	raw := json.RawMessage(fmt.Sprintf(`{"id":%q,"spare":%v,%s}`, o.ids[name], spare, at))
	out, err := o.u.core.Call(o.t.Context(), "exclusive_login_start", raw)
	if err != nil {
		o.say("    %v", err)
		return
	}
	s := out.(agent.CardSignin)
	f.flow = s.Flow
	for until := time.Now().Add(20 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		if s.Phase == agent.SigninOpen {
			if !finish {
				break
			}
			if len(o.person) == 0 {
				o.person <- o.openai.signIn(name + "@example.test")
			}
		}
		if s.Phase == agent.SigninDone || s.Phase == agent.SigninFailed {
			break
		}
		s, _ = o.ask("exclusive_login_status", map[string]string{"flow": f.flow})
	}
	if s.Phase != agent.SigninOpen {
		select {
		case <-o.person:
		default:
		}
	}
	f.done = s.Phase == agent.SigninDone && !spare
	o.say("    %.4s is %s %s", f.flow, s.Phase, s.Error)
	if !spare {
		o.flows = append(o.flows, f)
	}
}

// puts is what the shell does after a sign-in, or once more after a while. It may
// have been under way since before somebody cancelled, stopped or quit.
func (o *anyOrder) puts() {
	if len(o.flows) == 0 {
		return
	}
	f := o.flows[len(o.flows)-1]
	if !f.done || f.gone || !o.runs {
		return
	}
	o.mu.Lock()
	counts := !f.cancelled && f.n > o.ended
	if counts {
		o.idle = false
	}
	o.mu.Unlock()
	o.say("puts %s on, %s, counts: %v", f.name, f.at, counts)
	o.chooses(f.name, f.at)
}

func (o *anyOrder) cancels() {
	if len(o.flows) == 0 || !o.runs {
		return
	}
	n := len(o.flows) - 1
	if n > 0 && o.r.IntN(5) == 0 {
		n--
	}
	f := &o.flows[n]
	latest := true // sign-in to that card
	for _, g := range o.flows[n+1:] {
		latest = latest && g.name != f.name
	}
	f.cancelled = true
	at := nextClick()
	before := ""
	agent.Frozen(o.u.core, func() { before = o.place() })
	var err error
	if o.r.IntN(4) == 0 && f.done { // the button that gives up an installation
		at := nextClick()
		o.say("gives up %s, %s", f.name, at)
		_, err = o.u.core.Call(o.t.Context(), "exclusive_login_cancel", json.RawMessage(`{"id":"`+o.ids[f.name]+`","person":true,`+at+`}`))
		if err == nil {
			_, err = o.u.core.Call(o.t.Context(), "stop_hosting", json.RawMessage(`{`+at+`}`))
		}
		if err == nil {
			o.mu.Lock()
			o.idle, o.ended = true, clicksMade.Load()
			o.mu.Unlock()
		}
	} else {
		o.say("cancels %s %.4s, %s", f.name, f.flow, at)
		_, err = o.u.core.Call(o.t.Context(), "exclusive_login_cancel", json.RawMessage(`{"flow":"`+f.flow+`","id":"`+o.ids[f.name]+`","person":true,`+at+`}`))
	}
	agent.Frozen(o.u.core, func() {
		o.look()
		o.mu.Lock()
		defer o.mu.Unlock()
		// While an account is in use, the server decides which one is next.
		if err == nil && latest && before == "own" && o.last == "own" {
			o.never[f.name] = true
			o.log = append(o.log, "    counts")
		} else if err != nil {
			o.log = append(o.log, "    "+err.Error())
		}
	})
}

func (o *anyOrder) begins() {
	for n := range o.flows {
		o.flows[n].gone = true // It was in the shell, or in the process that is gone.
	}
	o.start("700")
	o.look()
}

func (o *anyOrder) quits() {
	if !o.runs {
		return
	}
	o.say("quits")
	at := nextClick()
	o.must(o.u.core.QuitSession("asked", json.RawMessage(`{`+at+`}`)))
	agent.Frozen(o.u.core, func() {
		o.look()
		o.mu.Lock()
		if o.u.mode != "background" { // which goes on
			o.idle, o.ended = true, clicksMade.Load()
		}
		o.mu.Unlock()
	})
	if o.r.IntN(2) == 0 {
		o.calls.Wait() // They may still arrive.
	}
	o.ends()
	o.calls.Wait()
	o.look()
	o.begins()
}

func (o *anyOrder) dies() {
	if !o.runs {
		return
	}
	o.say("crashes")
	keep := o.t.TempDir()
	agent.Frozen(o.u.core, func() {
		copyState(o.t, o.dir, filepath.Join(keep, "dir"))
		copyState(o.t, o.u.home, filepath.Join(keep, "home"))
		agent.HearsWrites(o.u.core, func(string) error { return nil }) // What it does now has never happened.
	})
	o.u.end()
	o.calls.Wait()
	copyState(o.t, filepath.Join(keep, "dir"), o.dir)
	copyState(o.t, filepath.Join(keep, "home"), o.u.home)
	o.mu.Lock()
	o.last = o.place()
	o.mu.Unlock()
	o.begins()
}

func (o *anyOrder) stops() {
	if !o.runs {
		return
	}
	at := nextClick()
	o.say("stops hosting, %s", at)
	_, err := o.u.core.Call(o.t.Context(), "stop_hosting", json.RawMessage(`{`+at+`}`))
	o.say("    %v", err)
	if err == nil {
		agent.Frozen(o.u.core, func() {
			o.look()
			o.mu.Lock()
			o.idle, o.ended = true, clicksMade.Load()
			o.mu.Unlock()
		})
	}
}

func (o *anyOrder) release() {
	o.mu.Lock()
	defer o.mu.Unlock()
	close(o.late)
	o.late, o.holds = make(chan struct{}), false
}

func (o *anyOrder) check(ok bool, what string) {
	o.t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.faults) > 0 || !ok {
		o.t.Fatalf("%s %v\n%s\n%+v", what, o.faults, strings.Join(o.log, "\n"), o.u.core.Snapshot().Lifecycle)
	}
}

func (o *anyOrder) gets(what, name string) {
	o.t.Helper()
	for until := time.Now().Add(25 * time.Second); o.place() != name; time.Sleep(30 * time.Millisecond) {
		o.u.core.TriggerGrantsRefresh()
		o.check(time.Now().Before(until), what+": "+name+" does not come")
	}
	o.check(true, what)
}

// Whatever happens in whichever order: once somebody has cancelled, that card is
// not installed until they ask for it again, or another one has been in use here.
// And nothing at all is installed by itself after they have quit or stopped.
// Whoever has done neither is the matter of TestWithoutQuittingLikeBefore.
//
// ORDER_SEEDS=from-to plays others.
func TestCancellingInAnyOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("takes some minutes")
	}
	from, to := 1, 3 // one for each kind of computer
	if s := os.Getenv("ORDER_SEEDS"); s != "" {
		if _, err := fmt.Sscanf(s, "%d-%d", &from, &to); err != nil {
			t.Fatal(err)
		}
	}
	for seed := from; seed <= to; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			o := newAnyOrder(t, uint64(seed))
			pick := func(s ...string) string { return s[o.r.IntN(len(s))] }
			for range 22 {
				name := pick("one", "two")
				switch n := o.r.IntN(100); {
				case n < 8:
					o.click(name)
				case n < 21:
					o.signs(name, o.r.IntN(5) > 0, false)
				case n < 24:
					o.signs(name, true, true)
				case n < 38:
					o.puts()
				case n < 54:
					o.cancels()
				case n < 63:
					how := pick("good", "late", "late", "503", "401", "403")
					o.say("lists: %s", how)
					if how == "late" {
						o.mu.Lock()
						o.holds = true
						o.mu.Unlock()
					} else {
						o.lists.Store(how)
					}
				case n < 67:
					o.say("late lists arrive")
					o.release()
				case n < 73:
					how := pick("good", "none")
					o.say("connections: %s", how)
					o.streams.Store(how)
				case n < 78:
					how := pick("good", "lost", "refused")
					o.say("choices: %s", how)
					o.choices.Store(how)
				case n < 85:
					if o.r.IntN(2) == 0 {
						other := map[string]string{"one": "two", "two": "one"}[name]
						o.mu.Lock()
						o.flips = other
						o.mu.Unlock()
					}
					o.say("the server selects %s", name)
					o.do("server " + name)
				case n < 88:
					o.say("the connection breaks")
					o.do("break")
				case n < 92:
					o.quits()
				case n < 96:
					o.dies()
				default:
					o.stops()
				}
				if o.runs {
					o.u.core.TriggerGrantsRefresh()
				}
				if o.r.IntN(2) == 0 {
					time.Sleep(time.Duration(o.r.IntN(500)) * time.Millisecond)
				}
				o.check(true, "")
			}
			o.say("everything is good again")
			o.mu.Lock()
			o.flips = ""
			o.mu.Unlock()
			o.lists.Store("good")
			o.streams.Store("good")
			o.choices.Store("good")
			o.release()
			o.calls.Wait()
			for until := time.Now().Add(3 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
				if o.runs {
					o.u.core.TriggerGrantsRefresh()
				}
				o.check(true, "")
			}
			// All of it is over with the next click, also for the server.
			a, b := "one", "two"
			if seed%2 == 0 {
				a, b = b, a
			}
			o.click(a)
			o.calls.Wait()
			o.gets("a click", a)
			o.do("server " + b)
			o.gets("the server goes over", b)
			o.do("server " + a)
			o.gets("the server comes back", a)
		})
	}
}
