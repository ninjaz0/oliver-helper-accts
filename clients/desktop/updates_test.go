package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

type stateLog struct {
	mu sync.Mutex
	st []updateState
}

func (l *stateLog) add(s updateState) { l.mu.Lock(); l.st = append(l.st, s); l.mu.Unlock() }

func (l *stateLog) phases() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []string{}
	for _, s := range l.st {
		if len(out) == 0 || out[len(out)-1] != s.Phase {
			out = append(out, s.Phase)
		}
	}
	return out
}

// fakeWorld is a computer and a server in the state that a test wants.
type fakeWorld struct {
	mu         sync.Mutex
	want       agent.UpdatePolicy
	askErr     error
	releaseErr error
	stageErr   error
	block      string
	busy       int // answers with ErrUpdateBusy so many times, -1 until forced
	handErr    error
	installErr error
	signin     bool
	during     func(func(agent.UpdateProgress))

	records   []agent.UpdateRecord
	forced    bool
	locks     []bool
	abandoned int
	installs  int
	quits     int
}

func (w *fakeWorld) policy(context.Context) (agent.UpdatePolicy, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.want, w.askErr
}
func (w *fakeWorld) release(_ context.Context, build int) (*update.Release, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return &update.Release{Version: "0.2.1", Build: build, Notes: "修复"}, w.releaseErr
}
func (w *fakeWorld) stage(_ context.Context, r *update.Release, report func(agent.UpdateProgress)) (string, error) {
	report(agent.UpdateProgress{Stage: agent.StageDownloading, Done: 1 << 20, Total: 2 << 20})
	if w.during != nil {
		w.during(report)
	}
	report(agent.UpdateProgress{Stage: agent.StageVerifying})
	w.mu.Lock()
	defer w.mu.Unlock()
	return agent.StagePath(testRuntime.AppPath, r.Build), w.stageErr
}
func (w *fakeWorld) installBlock() string { return w.block }
func (w *fakeWorld) downloadURL(context.Context) string {
	return "https://example.test/downloads/OliverACCTS-0.7.1.dmg"
}
func (w *fakeWorld) handOver(_ context.Context, r agent.UpdateRecord, force bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !force && w.busy != 0 {
		w.busy--
		return agent.ErrUpdateBusy
	}
	w.records, w.forced = append(w.records, r), force
	return w.handErr
}
func (w *fakeWorld) abandon()              { w.abandoned++ }
func (w *fakeWorld) startInstaller() error { w.installs++; return w.installErr }
func (w *fakeWorld) lock(_ context.Context, on bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.locks = append(w.locks, on)
	return nil
}
func (w *fakeWorld) signingIn() bool  { return w.signin }
func (w *fakeWorld) windowOpen() bool { return true }
func (w *fakeWorld) quit()            { w.quits++ }

func newTestUpdater(t *testing.T) (*updateController, *fakeWorld, *stateLog, *time.Time) {
	world, log := &fakeWorld{}, &stateLog{}
	in := newInstaller(t.TempDir())
	u := newUpdateController(world, in, testRuntime, log.add)
	now := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)
	u.now = func() time.Time { return now }
	u.timing.poll = time.Millisecond
	u.timing.busy, u.timing.signin = 30*time.Millisecond, 60*time.Millisecond
	return u, world, log, &now
}

func TestUpdateNothingToDo(t *testing.T) {
	u, world, log, _ := newTestUpdater(t)
	if st := u.state(); st.Phase != updIdle || st.CurrentLabel != "v0.2.0（构建 200）" || st.CurrentBuild != 200 || st.Available {
		t.Errorf("initial state %+v", st)
	}
	for _, build := range []int{0, 199, 200} {
		world.want = agent.UpdatePolicy{Build: build, Required: true}
		if wait := u.follows(t.Context(), false); wait != u.timing.every || world.installs != 0 {
			t.Fatal(build, wait)
		}
		if st := u.state(); st.Phase != updLatest || st.Available || st.Required || st.CheckedAt != "2026-12-20T09:30:00Z" || u.allowHosting() != nil {
			t.Fatalf("%d: %+v", build, st)
		}
	}
	if st, err := u.check(t.Context()); err != nil || !st.Manual || st.Phase != updLatest {
		t.Fatalf("%+v %v", st, err)
	}
	world.askErr = errors.New("dial tcp: no route")
	if wait := u.follows(t.Context(), false); wait != u.timing.retry[0] || u.state().CheckError == "" || u.state().Phase != updLatest {
		t.Fatalf("%v %+v", wait, u.state())
	}
	if got := log.phases(); !slices.Equal(got, []string{updIdle, updLatest}) {
		t.Fatal(got)
	}
}

// Somebody who is no insider any more keeps what they have, and nothing stays
// locked because of a release that is not meant for them.
func TestUpdateAfterLeavingTheInsiders(t *testing.T) {
	u, world, _, now := newTestUpdater(t)
	world.want, world.stageErr = agent.UpdatePolicy{Build: 210, Required: true}, errors.New("offline")
	u.follows(t.Context(), false)
	*now = now.Add(3 * time.Hour)
	u.enforce(t.Context())
	if st := u.state(); !st.Locked {
		t.Fatalf("%+v", st)
	}
	world.want = agent.UpdatePolicy{}
	u.follows(t.Context(), false)
	if st := u.state(); st.Locked || st.Required || st.Beta || u.allowHosting() != nil {
		t.Fatalf("%+v", st)
	}
	// On a test release already: the older one for everybody is not installed.
	installs := world.installs
	world.want = agent.UpdatePolicy{Build: 190, Required: true, Beta: true}
	u.follows(t.Context(), false)
	if st := u.state(); !st.Beta || st.Available || world.installs != installs || u.allowHosting() != nil {
		t.Fatalf("%+v", st)
	}
	world.want.Beta, world.want.Build = false, 200
	u.follows(t.Context(), false)
	if u.state().Beta {
		t.Fatal("still marked after the release is for everybody")
	}
}

func TestUpdateGoesThroughWithoutAsking(t *testing.T) {
	u, world, log, _ := newTestUpdater(t)
	world.want = agent.UpdatePolicy{Build: 210, Required: true}
	world.busy = 3
	world.during = func(func(agent.UpdateProgress)) {
		if err := u.allowHosting(); !errors.Is(err, errUpdateFirst) {
			t.Error("hosting begins with an old program", err)
		}
		if st := u.state(); st.StageText != "下载中 50%" || !st.Determinate || st.SizeText != "2.0 MB" || st.Title != "新版本 v0.2.1" {
			t.Errorf("%+v", st)
		}
	}
	u.follows(t.Context(), false)
	if world.installs != 1 || world.quits != 1 || len(world.records) != 1 || world.forced || !u.busyUpdating() {
		t.Fatalf("%+v", world)
	}
	r := world.records[0]
	if r.FromBuild != 200 || r.Build != 210 || r.Version != "0.2.1" || r.Nonce == "" || r.Phase != agent.UpdatePrepared || !r.Reopen || r.App != testRuntime.AppPath || r.At.IsZero() {
		t.Fatalf("%+v", r)
	}
	want := []string{updIdle, updAvailable, updPreparing, updDownloading, updVerifying, updInstalling, updRelaunching}
	if got := log.phases(); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	// Nothing starts a second one while this program leaves.
	u.follows(t.Context(), false)
	if world.installs != 1 {
		t.Fatal("twice")
	}
}

func TestUpdateWaitsForThePersonButNotForever(t *testing.T) {
	for _, signin := range []bool{false, true} {
		u, world, _, _ := newTestUpdater(t)
		world.want, world.busy, world.signin = agent.UpdatePolicy{Build: 210}, -1, signin
		began := time.Now()
		u.follows(t.Context(), false)
		limit := u.timing.busy
		if signin {
			limit = u.timing.signin
		}
		if !world.forced || world.installs != 1 || time.Since(began) < limit {
			t.Fatalf("signin %v: %+v", signin, world)
		}
	}
}

func TestUpdateFailureRetriesAndLocks(t *testing.T) {
	u, world, _, now := newTestUpdater(t)
	world.want = agent.UpdatePolicy{Build: 210, Required: true}
	world.stageErr = errors.New("下载更新失败: connection reset")
	for i, want := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		if wait := u.follows(t.Context(), false); wait != want {
			t.Fatal(i, wait)
		}
	}
	st := u.state()
	if st.Phase != updFailed || st.Error == "" || st.DownloadURL == "" || st.Updating || !st.CanSelfUpdate {
		t.Fatalf("%+v", st)
	}
	if l := agent.ReadUpdateNotes(u.in.dir).Last; l == nil || l.Result != "failed" || l.Build != 210 || !l.Told {
		t.Fatalf("the administrator does not hear about it: %+v", l)
	}
	u.enforce(t.Context())
	*now = now.Add(29 * time.Minute)
	u.enforce(t.Context())
	if len(world.locks) != 0 {
		t.Fatal("locked too early")
	}
	*now = now.Add(2 * time.Minute)
	// The time goes on over a restart of the program.
	again := newUpdateController(world, u.in, testRuntime, nil)
	again.now, again.timing = u.now, u.timing
	again.follows(t.Context(), false)
	again.enforce(t.Context())
	if st := again.state(); !st.Locked || st.LockText == "" || !slices.Equal(world.locks, []bool{true}) || !errors.Is(again.allowHosting(), errUpdateLocked) {
		t.Fatalf("%+v %v", st, world.locks)
	}
	again.enforce(t.Context()) // a Core that was started again meanwhile
	if !slices.Equal(world.locks, []bool{true, true}) {
		t.Fatal(world.locks)
	}
	// The administrator holds the update back: everybody may go on.
	world.want = agent.UpdatePolicy{Build: 200, Required: true}
	again.follows(t.Context(), false)
	if st := again.state(); st.Locked || st.Required || !slices.Equal(world.locks, []bool{true, true, false}) || again.allowHosting() != nil {
		t.Fatalf("%+v %v", st, world.locks)
	}
}

func TestUpdateDoesNotLock(t *testing.T) {
	t.Run("not required", func(t *testing.T) {
		u, world, _, now := newTestUpdater(t)
		world.want, world.stageErr = agent.UpdatePolicy{Build: 210}, errors.New("x")
		u.follows(t.Context(), false)
		*now = now.Add(24 * time.Hour)
		u.enforce(t.Context())
		if len(world.locks) != 0 || u.allowHosting() != nil {
			t.Fatal("locked")
		}
	})
	t.Run("server at fault", func(t *testing.T) {
		u, world, _, now := newTestUpdater(t)
		world.want, world.releaseErr = agent.UpdatePolicy{Build: 210, Required: true}, agent.ErrUpdateServer
		u.follows(t.Context(), false)
		*now = now.Add(24 * time.Hour)
		u.enforce(t.Context())
		if len(world.locks) != 0 || u.allowHosting() != nil {
			t.Fatal("locked")
		}
		// From when the server works, there is the full time again.
		u.follows(t.Context(), false)
		world.releaseErr, world.stageErr = nil, errors.New("x")
		u.follows(t.Context(), false)
		u.enforce(t.Context())
		if len(world.locks) != 0 {
			t.Fatal("the time without a server counted")
		}
		*now = now.Add(31 * time.Minute)
		u.enforce(t.Context())
		if len(world.locks) != 1 {
			t.Fatal("not locked")
		}
	})
	t.Run("slow download", func(t *testing.T) {
		u, world, _, now := newTestUpdater(t)
		world.want = agent.UpdatePolicy{Build: 210, Required: true}
		world.during = func(report func(agent.UpdateProgress)) {
			*now = now.Add(90 * time.Minute)
			report(agent.UpdateProgress{Stage: agent.StageDownloading, Done: 1, Total: 2})
			u.enforce(t.Context())
			if len(world.locks) != 0 {
				t.Error("locked although it moves")
			}
			*now = now.Add(31 * time.Minute)
			report(agent.UpdateProgress{Stage: agent.StageDownloading, Done: 1, Total: 2})
			u.enforce(t.Context())
			if len(world.locks) != 1 {
				t.Error("no end at all")
			}
		}
		u.follows(t.Context(), false)
	})
	t.Run("undone here", func(t *testing.T) {
		u, world, _, now := newTestUpdater(t)
		if err := (agent.UpdateNotes{Refused: []int{210}, Last: &agent.UpdateOutcome{Result: "undone", Version: "0.2.1", Old: "0.2.0"}}).Save(u.in.dir); err != nil {
			t.Fatal(err)
		}
		u.begin(updateStart{})
		if st := u.state(); !strings.Contains(st.Outcome, "已换回 v0.2.0") || st.OutcomeTone != "warning" {
			t.Fatalf("%+v", st)
		}
		world.want = agent.UpdatePolicy{Build: 210, Required: true}
		u.follows(t.Context(), false)
		*now = now.Add(24 * time.Hour)
		u.enforce(t.Context())
		if st := u.state(); st.Phase != updUndone || st.Required || world.installs != 0 || len(world.locks) != 0 || u.allowHosting() != nil {
			t.Fatalf("%+v", st)
		}
		// The next release is tried.
		world.want.Build = 220
		u.follows(t.Context(), false)
		if world.installs != 1 {
			t.Fatal("waits for ever")
		}
		// And the person hears about the last one only once.
		later := newUpdateController(world, u.in, testRuntime, nil)
		later.begin(updateStart{})
		if later.state().Outcome != "" {
			t.Fatal("told twice")
		}
	})
}

func TestUpdateInstallerDoesNotStart(t *testing.T) {
	u, world, _, _ := newTestUpdater(t)
	world.want, world.installErr = agent.UpdatePolicy{Build: 210}, errors.New("blocked")
	u.follows(t.Context(), false)
	if world.abandoned != 1 || world.quits != 0 || u.busyUpdating() || u.state().Phase != updFailed {
		t.Fatalf("%+v %+v", world, u.state())
	}
	world.installErr, world.handErr = nil, errHandoff
	u.follows(t.Context(), false)
	if world.installs != 1 || u.busyUpdating() || u.state().Phase != updFailed {
		t.Fatalf("%+v %+v", world, u.state())
	}
	world.block = "没有权限更新应用所在的文件夹"
	u.follows(t.Context(), false)
	if st := u.state(); st.BlockReason != world.block || st.Error != world.block || st.DownloadURL == "" {
		t.Fatalf("%+v", st)
	}
}

func TestUpdateSpreadsAndFollowsPushes(t *testing.T) {
	u, world, _, _ := newTestUpdater(t)
	u.opened = time.Now().Add(-time.Hour)
	world.want = agent.UpdatePolicy{Build: 210, Spread: 600}
	if wait := u.follows(t.Context(), false); wait <= 0 || wait > 10*time.Minute || world.installs != 0 {
		t.Fatal(wait)
	}
	u.follows(t.Context(), false)
	if world.installs != 1 {
		t.Fatal("waits again")
	}

	u, world, _, _ = newTestUpdater(t)
	u.timing.first = time.Millisecond
	ready := make(chan struct{})
	close(ready)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); u.run(ctx, ready) }()
	for u.state().Phase != updLatest {
		time.Sleep(time.Millisecond)
	}
	world.mu.Lock()
	world.want = agent.UpdatePolicy{Build: 210}
	world.mu.Unlock()
	u.follow(nil)
	u.follow(&agent.UpdatePolicy{Build: 210})
	for until := time.Now().Add(5 * time.Second); u.state().Phase != updRelaunching; time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("%+v", u.state())
		}
	}
	cancel()
	<-done
}
