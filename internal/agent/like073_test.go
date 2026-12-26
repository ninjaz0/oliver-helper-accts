package agent_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// What 0.7.3 did is in testdata/like073.json: which login was in place after each
// step, separated by bars. Whoever has neither quit nor cancelled anything must not notice that later
// versions remember that. LIKE073=record writes the file, LIKE073=all plays all of
// it. Only record with a program that behaves like 0.7.3.
const like073 = "testdata/like073.json"

// likeBefore is a computer that its user, the server and the network do something
// to, one step after the other. Each has its time to arrive.
type likeBefore struct {
	*restingGateway
	u    *updating
	ids  map[string]string // of the cards, by name
	runs bool              // the program, on a Mac without the service it need not

	streams, lists, choices atomic.Value
	asked                   atomic.Int64 // how often the program has asked for the list
	paused                  bool
	failed                  string // what the last step should have done
}

func newLikeBefore(t *testing.T, mode string, fresh bool) *likeBefore {
	keepsBuild(t)
	first := mode
	if mode == "session" {
		first = "embedded"
	}
	l := &likeBefore{runs: true}
	if fresh {
		l.u = newUnused(t, first)
	} else {
		l.u = newUpdating(t, first)
		l.u.app.running.Store(false)
	}
	l.u.app.cannotAsk.Store(false)
	// After a crash a program keeps the login for that long without an answer. If it
	// were only a second, it would be a matter of chance what each step finds.
	l.u.asks = time.Minute
	two := l.u.sell("two", 28)
	l.u.until("no second card", func() bool { return l.u.signinGateway.card(two).ID != "" })
	l.u.signIn(two, "two")
	l.ids = map[string]string{"one": l.u.card, "two": two}
	l.restingGateway = &restingGateway{signinGateway: l.u.signinGateway, id: l.u.card}
	rules, err := l.db.IPRules()
	l.must(err)
	rules.Score = store.IPPause
	rules, _, err = l.db.SetIPRules(rules, nil, "platform")
	l.must(err)
	l.version = rules.Version
	for _, v := range []*atomic.Value{&l.streams, &l.lists, &l.choices} {
		v.Store("good")
	}
	inner := l.server.Config.Handler
	between := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("X-Asked-Before") != "" {
			return false
		}
		if r.URL.Path == "/agent/v1/state" {
			l.asked.Add(1)
		}
		switch path := r.URL.Path; {
		case path == "/agent/v1/state" && l.lists.Load() != "good":
			code, _ := strconv.Atoi(l.lists.Load().(string))
			w.WriteHeader(code)
			return true
		case path == "/agent/v2/stream" && l.streams.Load() != "good":
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		case path == "/agent/v1/exclusive/current" && l.choices.Load() == "refused":
			w.WriteHeader(http.StatusConflict)
			return true
		case path == "/agent/v1/exclusive/current" && l.choices.Load() == "lost":
			r.Header.Set("X-Asked-Before", "1")
			inner.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		return false
	}
	l.instead.Store(&between)
	if mode == "session" {
		l.u.crash()
		l.u.mode = mode
		l.start("700")
	}
	return l
}

// aside goes on with this computer in a test of its own, next to others. It is
// deferred until all of them are ready. None of them may be updated: they all run
// the same program.
func (l *likeBefore) aside(t *testing.T, name string, run func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		l.t, l.ctx = t, t.Context()
		run(t)
	})
}

// start is what the shell does when it starts. On a Mac without the service it
// only starts the program if there is something to go on with.
func (l *likeBefore) start(build string) {
	if l.u.mode == "session" && !agent.SessionInterrupted(l.u.core) && !agent.PendingSession(l.dir) {
		l.runs = false
		runsAs(build)
		return
	}
	l.opens(build)
}

func (l *likeBefore) opens(build string) {
	l.u.boot(build)
	l.u.connect()
	l.runs = true
}

// ends is what the shell does before it ends, for whatever reason.
func (l *likeBefore) ends() {
	if !l.runs {
		return
	}
	agent.LeaveInOrder(l.u.core)
	if l.u.mode == "session" {
		agent.LoseSessionParent(l.u.core)
	}
	l.u.end()
}

// choose does what the shell does for a click, or at the end of a sign-in.
func (l *likeBefore) choose(name, flow string) {
	if !l.runs {
		l.opens(agent.Build)
	}
	params := map[string]string{"id": l.ids[name]}
	if flow != "" {
		params["flow"] = flow
	}
	if l.u.core.Snapshot().Lifecycle.Intent == "stopped" {
		params["intent"] = map[bool]string{true: "auto", false: "session"}[l.u.mode == "background"]
		raw, _ := json.Marshal(params)
		_, _ = l.u.core.Call(l.t.Context(), "set_hosting_intent", raw)
		delete(params, "intent")
	}
	raw, _ := json.Marshal(params)
	_, _ = l.u.core.Call(l.t.Context(), "set_exclusive_current", raw)
}

func (l *likeBefore) signs(name string, spare bool) (flow string) {
	if !l.runs {
		l.opens(agent.Build)
	}
	s, err := l.ask("exclusive_login_start", map[string]any{"id": l.ids[name], "spare": spare})
	if err != nil {
		return ""
	}
	for until := time.Now().Add(20 * time.Second); s.Phase != agent.SigninDone && s.Phase != agent.SigninFailed && time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		if s.Phase == agent.SigninOpen && len(l.person) == 0 {
			l.person <- l.openai.signIn(name + "@example.test")
		}
		s, _ = l.ask("exclusive_login_status", map[string]string{"flow": s.Flow})
	}
	select {
	case <-l.person:
	default:
	}
	if s.Phase != agent.SigninDone {
		return ""
	}
	return s.Flow
}

func (l *likeBefore) do(step string) {
	what, name, _ := strings.Cut(step, " ")
	switch what {
	case "click":
		l.choose(name, "")
	case "sign-in":
		if flow := l.signs(name, false); flow != "" {
			l.choose(name, flow)
		}
	case "spare":
		l.signs(name, true)
	case "server":
		l.must(l.db.SetExclusiveCurrent(l.tenant, l.device(), l.ids[name], "platform"))
	case "stream":
		l.streams.Store(name)
	case "lists":
		l.lists.Store(name)
	case "choices":
		l.choices.Store(name)
	case "break":
		l.hub.DisconnectWithCode(l.device(), 1013, "trial", nil)
	case "pause":
		if !l.paused {
			_, err := l.db.PauseIP(store.IPPauseRequest{DeviceID: l.device(), TenantID: l.tenant, Rule: store.IPScore, Score: 41, Mark: "m", Version: l.version, Limit: -1})
			l.must(err)
			l.paused = true
		}
	case "over":
		if l.paused { // or the server has ended it, for the address was judged anew
			if ok, err := l.db.ResumeIP(l.device(), store.IPScore, "score"); err == nil && ok {
				l.sched.SyncGrantTerms([]string{l.device()})
			}
			l.paused = false
		}
	case "stop":
		if l.runs {
			_, _ = l.u.core.Call(l.t.Context(), "stop_hosting", nil)
		}
	case "crash": // of all there is, name is the program that comes after it
		if l.runs {
			l.u.crash()
		}
		l.start(agent.Build)
	case "shell-crash":
		if l.u.mode != "session" {
			l.do("crash")
			return
		}
		if l.runs {
			agent.LoseSessionParent(l.u.core)
			l.u.end()
		}
		l.start(agent.Build)
	case "update": // name: orderly, forced, or undone, when the old program comes back
		if !l.runs {
			return
		}
		var err error
		for until := time.Now().Add(15 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
			if _, err = l.u.prepare(name == "forced"); err == nil {
				break
			}
		}
		if err != nil {
			l.failed = "no update" // It waits for a better moment.
			return
		}
		l.ends()
		l.must(agent.ClearUpdateRecord(l.dir))
		build := map[bool]string{true: "700", false: "701"}[name == "undone"]
		l.start(build)
	case "withdrawn": // the update has been prepared, and does not take place
		if l.runs {
			if _, err := l.u.prepare(false); err != nil {
				l.failed = "no update"
			} else {
				l.must(agent.ClearUpdateRecord(l.dir))
				_, _ = l.u.core.Call(l.t.Context(), "export_diagnostics", nil)
			}
		}
	case "clock": // the system corrects it, name is by how many minutes
		n, _ := strconv.Atoi(name)
		l.u.wall.Add(int64(n) * int64(time.Minute))
	case "lock", "unlock":
		if l.runs {
			_, _ = l.u.core.Call(l.t.Context(), "set_update_lock", json.RawMessage(fmt.Sprintf(`{"locked":%v}`, what == "lock")))
		}
	default:
		l.t.Fatal("no such step", step)
	}
}

// place is whose login Codex would use.
func (l *likeBefore) place() string {
	raw, err := readLive(l.path)
	var doc struct{ Tokens agent.CodexAuthTokens }
	switch {
	case string(raw) == l.personal:
		return "own"
	case err != nil:
		return "missing"
	case json.Unmarshal(raw, &doc) != nil:
		return "broken"
	}
	for name := range l.ids {
		if doc.Tokens.AccountID == "ws-"+name {
			return name
		}
	}
	return "unknown"
}

// now is what counts for its user: whose login is in place, and whether that goes
// on. It is empty if that has changed while it was read: the state waits for a
// login that is just being written.
func (l *likeBefore) now() string {
	place, state := l.place(), "not running"
	if l.runs {
		state = l.u.core.Snapshot().ConnectionState
	}
	if place != l.place() {
		return ""
	}
	if l.failed != "" {
		place = l.failed + ", " + place
	}
	return place + ", " + state
}

// settles waits until nothing changes any more. On a slow computer everything takes
// longer, this too: only what has been looked at counts, and the program has to
// have asked the server meanwhile. While the server can be reached, a connection
// that is under way still has to come to an end.
func (l *likeBefore) settles() string {
	was, quiet, asked := "", time.Duration(0), l.asked.Load()
	last := time.Now()
	for until := last.Add(50 * time.Second); ; time.Sleep(30 * time.Millisecond) {
		if l.runs {
			l.u.core.TriggerGrantsRefresh()
		}
		now := l.now()
		quiet += min(time.Since(last), 60*time.Millisecond)
		last = time.Now()
		if now != was || now == "" {
			was, quiet, asked = now, 0, l.asked.Load()
		}
		busy := strings.HasSuffix(now, "ing") && l.runs && l.streams.Load() == "good" || l.runs && l.asked.Load() < asked+3
		if l.paused && !strings.Contains(now, "own") {
			busy = true // It hears of that with the next heartbeat.
		}
		if !busy && now != "" && quiet > 900*time.Millisecond || time.Now().After(until) {
			if strings.HasSuffix(was, "connecting") { // which of the two is a matter of the moment
				was = strings.Replace(was, "reconnecting", "connecting", 1)
			}
			return was
		}
	}
}

func (l *likeBefore) play(steps []string) []string {
	out := []string{l.settles()}
	for _, step := range steps {
		l.failed = ""
		l.do(step)
		out = append(out, l.settles())
	}
	return out
}

// likeScripts are the steps, by the name of a trial: "<mode> <what>".
func likeScripts() map[string][]string {
	all := map[string][]string{}
	for _, mode := range []string{"embedded", "background", "session"} {
		// Each kind of an end, for each state that it can meet.
		for state, before := range map[string][]string{
			"hosting":         {"click one"},
			"paused":          {"pause"},
			"never connected": {"stream off", "click one"},
			"stopped":         {"stop"},
			"moved":           {"stream off", "break", "server two"},
			"locked":          {"lock"},
		} {
			for _, end := range []string{"crash", "shell-crash", "update orderly", "update forced", "update undone", "withdrawn"} {
				all[fmt.Sprintf("%s fresh=%v %s, %s", mode, state == "never connected", state, end)] =
					slices.Concat(before, []string{end, "stream good", "unlock", "over", "click two"})
				for _, by := range []string{"clock 2", "clock -2"} {
					if state == "hosting" || state == "never connected" {
						all[fmt.Sprintf("%s fresh=%v %s, %s, %s", mode, state == "never connected", state, by, end)] =
							slices.Concat(before, []string{by, end, "stream good", "click two"})
					}
				}
			}
		}
		for seed := range 40 {
			r := rand.New(rand.NewPCG(uint64(seed), 73))
			pick := func(s ...string) string { return s[r.IntN(len(s))] }
			var steps []string
			for range 9 {
				steps = append(steps, pick(
					"click one", "click two", "click two", "sign-in one", "sign-in two", "spare one", "spare two",
					"server one", "server two", "server two", "break", "stream off", "stream good", "stream good",
					"lists 503", "lists 401", "lists good", "lists good", "choices refused", "choices lost", "choices good", "choices good",
					"pause", "over", "over", "stop", "crash", "crash", "shell-crash", "update orderly", "update forced", "update undone", "withdrawn", "lock", "unlock", "unlock"))
			}
			steps = append(steps, "stream good", "lists good", "choices good", "over", "unlock", "click one", "server two")
			all[fmt.Sprintf("%s fresh=%v seed %d", mode, seed%4 == 0, seed)] = steps
		}
	}
	return all
}

func TestWithoutQuittingLikeBefore(t *testing.T) {
	if testing.Short() {
		t.Skip("takes some minutes")
	}
	scripts, how := likeScripts(), os.Getenv("LIKE073")
	raw, err := os.ReadFile(like073)
	was := map[string]string{}
	part, parts := 0, 1
	_, _ = fmt.Sscanf(os.Getenv("LIKE073_PART"), "%d/%d", &part, &parts)
	if err == nil {
		err = json.Unmarshal(raw, &was)
	}
	if err != nil && how != "record" {
		t.Fatal(err)
	}
	names := slices.Sorted(maps.Keys(scripts))
	for n, name := range names {
		// Always the same five of them, unless somebody wants all: each takes up to
		// twenty seconds, and an update changes the program, so only one runs at a time.
		if how == "" && (was[name] == "" || n%60 != 0) || n%parts != part || !strings.Contains(name, os.Getenv("LIKE073_ONLY")) {
			continue
		}
		t.Run(name, func(t *testing.T) {
			if how != "record" && was[name] == "" {
				t.Fatal("nobody has recorded that")
			}
			mode, _, _ := strings.Cut(name, " ")
			got := newLikeBefore(t, mode, strings.Contains(name, "fresh=true")).play(scripts[name])
			if how == "record" {
				was[name] = strings.Join(got, " | ")
				return
			}
			if want := strings.Split(was[name], " | "); !slices.Equal(got, want) {
				steps := append([]string{"begins"}, scripts[name]...)
				if len(want) != len(got) {
					t.Fatal("recorded with other steps")
				}
				for i := range got {
					steps[i] += ": " + got[i]
					if got[i] != want[i] {
						steps[i] += "   <-- 0.7.3: " + want[i]
					}
				}
				t.Fatal("\n" + strings.Join(steps, "\n"))
			}
		})
	}
	if how == "record" {
		if out := os.Getenv("LIKE073_OUT"); out != "" {
			raw, _ = json.MarshalIndent(was, "", " ")
			if err := os.WriteFile(out, append(raw, '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}
