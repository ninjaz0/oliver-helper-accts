package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

var diskFull = agent.UpdateFailsHere(errors.New("写入更新文件失败: no space left on device"))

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
	onStage    func(context.Context) error
	onBusy     func()
	onHandOver func()
	asks       int
	isLocked   bool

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
	w.asks++
	return w.want, w.askErr
}
func (w *fakeWorld) release(_ context.Context, build int) (*update.Release, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return &update.Release{Version: "0.2.1", Build: build, Notes: "修复"}, w.releaseErr
}
func (w *fakeWorld) stage(ctx context.Context, r *update.Release, report func(agent.UpdateProgress)) (stagedUpdate, error) {
	report(agent.UpdateProgress{Stage: agent.StageDownloading, Done: 1 << 20, Total: 2 << 20})
	if w.during != nil {
		w.during(report)
	}
	if w.onStage != nil {
		if err := w.onStage(ctx); err != nil {
			return stagedUpdate{}, err
		}
	}
	report(agent.UpdateProgress{Stage: agent.StageVerifying})
	w.mu.Lock()
	defer w.mu.Unlock()
	p := agent.StagePath(testRuntime.AppPath, r.Build)
	return stagedUpdate{p, p, "old", "new"}, w.stageErr
}
func (w *fakeWorld) locked() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.isLocked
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
		if w.onBusy != nil {
			w.onBusy()
		}
		return agent.ErrUpdateBusy
	}
	w.records, w.forced = append(w.records, r), force
	if w.onHandOver != nil {
		w.onHandOver()
	}
	return w.handErr
}
func (w *fakeWorld) abandon()              { w.abandoned++ }
func (w *fakeWorld) startInstaller() error { w.installs++; return w.installErr }
func (w *fakeWorld) lock(_ context.Context, on bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.locks, w.isLocked = append(w.locks, on), on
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
	u.timing.poll, u.timing.confirm = time.Millisecond, 0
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
	world.want, world.stageErr = agent.UpdatePolicy{Build: 210, Required: true}, diskFull
	u.follows(t.Context(), false)
	*now = now.Add(3 * time.Hour)
	u.follows(t.Context(), false)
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
	world.stageErr = diskFull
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
	u.follows(t.Context(), false)
	if len(world.locks) != 0 {
		t.Fatal("locked too early")
	}
	*now = now.Add(2 * time.Minute)
	// The time goes on over a restart of the program.
	again := newUpdateController(world, u.in, testRuntime, nil)
	again.now, again.timing = u.now, u.timing
	again.follows(t.Context(), false)
	again.enforce(t.Context())
	if st := again.state(); !st.Locked || st.LockText == "" || !world.isLocked || st.DownloadURL == "" || !errors.Is(again.allowHosting(), errUpdateLocked) {
		t.Fatalf("%+v %v", st, world.locks)
	}
	before := len(world.locks)
	again.enforce(t.Context()) // renews it, also for a Core that was started again meanwhile
	if len(world.locks) != before+1 || !world.isLocked {
		t.Fatal(world.locks)
	}
	// The administrator holds the update back: everybody may go on.
	world.want = agent.UpdatePolicy{Build: 200, Required: true}
	again.follows(t.Context(), false)
	if st := again.state(); st.Locked || st.Required || world.isLocked || again.allowHosting() != nil {
		t.Fatalf("%+v %v", st, world.locks)
	}
}

// Every reason not to lock, one at a time, from a case that does.
func TestMustLock(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	yes := lockFacts{policy: agent.UpdatePolicy{Build: 210, Required: true}, asked: now, runs: 200, here: true, since: now.Add(-time.Hour), now: now}
	if !mustLock(yes, usualUpdateTiming) {
		t.Fatal("never locks")
	}
	for name, change := range map[string]func(*lockFacts){
		"nothing is pushed":              func(f *lockFacts) { f.policy.Build = 0 },
		"held back to this version":      func(f *lockFacts) { f.policy.Build = 200 },
		"an older one":                   func(f *lockFacts) { f.policy.Build = 190 },
		"not required":                   func(f *lockFacts) { f.policy.Required = false },
		"does not work here":             func(f *lockFacts) { f.refused = true },
		"not the fault of this computer": func(f *lockFacts) { f.here = false },
		"only for a short time":          func(f *lockFacts) { f.since = now.Add(-29 * time.Minute) },
		"unknown since when":             func(f *lockFacts) { f.since = time.Time{} },
		"the server never answered":      func(f *lockFacts) { f.asked = time.Time{} },
		"the answer is old":              func(f *lockFacts) { f.asked = now.Add(-time.Hour) },
		"the clock went back":            func(f *lockFacts) { f.asked = now.Add(time.Hour) },
		"a build without a number":       func(f *lockFacts) { f.runs = 0 },
	} {
		f := yes
		if change(&f); mustLock(f, usualUpdateTiming) {
			t.Error("locks although:", name)
		}
	}
}

func TestUpdateDoesNotLock(t *testing.T) {
	for name, err := range map[string]error{
		"server":     agent.ErrUpdateServer,
		"signature":  errors.New("发布签名无效"),
		"wrong hash": errors.New("下载文件校验失败"),
		"offline":    errors.New("下载更新失败: connection reset"),
	} {
		t.Run(name, func(t *testing.T) {
			u, world, _, now := newTestUpdater(t)
			world.want, world.stageErr = agent.UpdatePolicy{Build: 210, Required: true}, diskFull
			u.follows(t.Context(), false)
			*now = now.Add(31 * time.Minute)
			u.follows(t.Context(), false)
			if !world.isLocked || !u.state().Locked {
				t.Fatal("not locked")
			}
			// From now on it lies with somebody else.
			world.stageErr = err
			u.follows(t.Context(), false)
			if world.isLocked || u.state().Locked || u.allowHosting() != nil || u.state().DownloadURL == "" {
				t.Fatalf("%+v", u.state())
			}
			*now = now.Add(24 * time.Hour)
			u.follows(t.Context(), false)
			u.enforce(t.Context())
			if world.isLocked {
				t.Fatal("locked")
			}
			// Only the time in which this computer is the reason counts.
			world.stageErr = diskFull
			u.follows(t.Context(), false)
			if world.isLocked {
				t.Fatal("the time before counted")
			}
		})
	}
	// A window that is opened again knows nothing, but the service that it finds
	// may still be locked.
	t.Run("lock of the last window", func(t *testing.T) {
		u, world, _, _ := newTestUpdater(t)
		world.isLocked, world.want = true, agent.UpdatePolicy{Build: 200}
		u.follows(t.Context(), false)
		if world.isLocked {
			t.Fatal("still locked")
		}
	})
	t.Run("not offered here", func(t *testing.T) {
		u, world, _, _ := newTestUpdater(t)
		world.want, world.block = agent.UpdatePolicy{Build: 210, Required: true}, "没有权限更新应用所在的文件夹"
		u.follows(t.Context(), false)
		if st := u.state(); st.CanSelfUpdate || st.BlockReason != world.block || st.DownloadURL == "" || st.Error != world.block {
			t.Fatalf("%+v", st)
		}
		world.block, world.releaseErr = "", agent.UpdateFailsHere(agent.ErrUpdateByHand)
		for range 2 {
			u.follows(t.Context(), false)
			if st := u.state(); st.CanSelfUpdate || st.BlockReason != agent.ErrUpdateByHand.Error() || st.DownloadURL == "" {
				t.Fatalf("%+v", st)
			}
		}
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

// The administrator stops a push, or pushes something else, while a computer has
// already begun.
func TestPushIsHeldMeanwhile(t *testing.T) {
	t.Run("before it is installed", func(t *testing.T) {
		u, world, _, _ := newTestUpdater(t)
		world.want = agent.UpdatePolicy{Build: 210, Required: true}
		world.during = func(func(agent.UpdateProgress)) { world.mu.Lock(); world.want.Build = 200; world.mu.Unlock() }
		if wait := u.follows(t.Context(), false); wait > time.Second {
			t.Fatal("does not look again", wait)
		}
		u.follows(t.Context(), false)
		if st := u.state(); world.installs != 0 || len(world.records) != 0 || st.Phase != updLatest || st.Updating {
			t.Fatalf("%+v %+v", world, st)
		}
	})
	t.Run("while it waits", func(t *testing.T) {
		u, world, _, _ := newTestUpdater(t)
		world.want, world.busy = agent.UpdatePolicy{Build: 210, Required: true}, 5
		world.onBusy = func() { world.want.Build = 0 }
		u.follows(t.Context(), false)
		if world.installs != 0 || len(world.records) != 0 || u.busyUpdating() {
			t.Fatalf("%+v", world)
		}
	})
	t.Run("at the last moment", func(t *testing.T) {
		for _, silent := range []bool{false, true} {
			u, world, _, _ := newTestUpdater(t)
			u.timing.confirm = time.Hour // it has just asked
			world.want = agent.UpdatePolicy{Build: 210, Required: true}
			world.onHandOver = func() {
				if world.want.Build = 200; silent {
					world.want.Build, world.askErr = 210, errors.New("offline")
				}
			}
			u.follows(t.Context(), false)
			if world.installs != 0 || world.abandoned != 1 || world.quits != 0 || u.busyUpdating() {
				t.Fatalf("%v %+v", silent, world)
			}
		}
	})
	t.Run("nobody answers", func(t *testing.T) {
		u, world, _, _ := newTestUpdater(t)
		world.want = agent.UpdatePolicy{Build: 210, Required: true}
		world.during = func(func(agent.UpdateProgress)) {
			world.mu.Lock()
			world.askErr = errors.New("offline")
			world.mu.Unlock()
		}
		u.follows(t.Context(), false)
		if world.installs != 0 || u.state().Phase != updFailed || u.here {
			t.Fatalf("%+v %+v", world, u.state())
		}
	})
	t.Run("during a download", func(t *testing.T) {
		u, world, _, _ := newTestUpdater(t)
		world.want = agent.UpdatePolicy{Build: 210, Required: true}
		world.onStage = func(ctx context.Context) error {
			world.mu.Lock()
			world.want.Build = 220
			world.mu.Unlock()
			u.follow(&agent.UpdatePolicy{Build: 220, Required: true})
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
				t.Error("downloads on")
				return errors.New("x")
			}
		}
		u.follows(t.Context(), false)
		world.onStage = nil
		u.follows(t.Context(), false)
		if len(world.records) != 1 || world.records[0].Build != 220 {
			t.Fatalf("%+v", world.records)
		}
	})
}

// The installer gave up and opened the old program again. That may not go on
// every few seconds, and a click still tries at once.
func TestUpdateWaitsAfterAFailedInstallation(t *testing.T) {
	u, world, _, now := newTestUpdater(t)
	world.want = agent.UpdatePolicy{Build: 210, Required: true}
	u.follows(t.Context(), false)
	r := world.records[0]
	next := func() *updateController {
		_ = u.in.failed(r, "系统不允许替换程序")
		n := agent.ReadUpdateNotes(u.in.dir)
		n.Last.At = *now
		_ = n.Save(u.in.dir)
		again := newUpdateController(world, u.in, testRuntime, nil)
		again.now, again.timing = u.now, u.timing
		return again
	}
	u = next()
	if wait := u.follows(t.Context(), false); world.installs != 1 || wait != time.Minute || u.state().Error != "系统不允许替换程序" {
		t.Fatal(world.installs, wait)
	}
	*now = now.Add(61 * time.Second)
	if u.follows(t.Context(), false); world.installs != 2 {
		t.Fatal("does not try again")
	}
	u = next()
	if wait := u.follows(t.Context(), false); world.installs != 2 || wait != 5*time.Minute {
		t.Fatal(world.installs, wait)
	}
	if u.follows(t.Context(), true); world.installs != 3 {
		t.Fatal("a click does nothing")
	}
}

// The installer could not ask the server. That is not the fault of this computer,
// so it waits like after any failure but never locks.
func TestNoAnswerForTheInstallerLocksNobody(t *testing.T) {
	u, world, _, now := newTestUpdater(t)
	world.want = agent.UpdatePolicy{Build: 210, Required: true}
	u.follows(t.Context(), false)
	for _, here := range []bool{false, true} {
		_ = u.in.gaveUp(world.records[0], "安装前无法确认更新", here)
		again := newUpdateController(world, u.in, testRuntime, nil)
		began := *now
		again.now, again.timing = func() time.Time { return began }, u.timing
		n := agent.ReadUpdateNotes(u.in.dir)
		n.Last.At = began
		_ = n.Save(u.in.dir)
		if wait := again.follows(t.Context(), false); wait <= 0 || world.installs != 1 || again.here != here {
			t.Fatal(here, wait, world.installs, again.here)
		}
	}
}

// The next release comes while the last one is on trial. Settling removes what
// lies next to the program, so the new files come after that.
func TestNextReleaseDuringATrial(t *testing.T) {
	u, world, _, _ := newTestUpdater(t)
	u.timing.settle = time.Minute
	app := filepath.Join(t.TempDir(), "Program.exe")
	u.runtime.AppPath = app
	r := agent.UpdateRecord{HostPID: 1, HelperPID: 1, App: app, Stage: agent.StagePath(app, 200), Kept: agent.StagePath(app, 200),
		FromBuild: 190, Build: 200, Nonce: "last", Phase: agent.UpdateTrial, At: time.Now()}
	if err := r.Save(u.in.dir); err != nil {
		t.Fatal(err)
	}
	u.begin(updateStart{trial: &r})
	world.want = agent.UpdatePolicy{Build: 210, Required: true}
	world.onStage = func(context.Context) error {
		if r, _ := agent.ReadUpdateRecord(u.in.dir); r != nil {
			t.Error("the last update is not over")
		}
		return nil
	}
	if wait := u.follows(t.Context(), false); wait <= 0 || wait > u.timing.settle || world.installs != 0 {
		t.Fatal(wait)
	}
	u.settles = time.Now().Add(-time.Second)
	if u.follows(t.Context(), false); world.installs != 1 {
		t.Fatal("not installed")
	}
}

// The Core never comes up. The next release still gets here.
func TestUpdateWithoutACore(t *testing.T) {
	u, world, _, _ := newTestUpdater(t)
	u.timing.first, u.timing.patience = time.Millisecond, 10*time.Millisecond
	world.want = agent.UpdatePolicy{Build: 210}
	accepted, never := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); u.run(ctx, accepted, never) }()
	time.Sleep(50 * time.Millisecond)
	if u.state().Phase != updIdle {
		t.Fatal("begins before it is accepted")
	}
	close(accepted)
	for until := time.Now().Add(5 * time.Second); u.state().Phase != updRelaunching; time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("%+v", u.state())
		}
	}
	cancel()
	<-done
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
	go func() { defer close(done); u.run(ctx, ready, ready) }()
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

func TestUpdateWaitsForRefusals(t *testing.T) {
	u, world, _, _ := newTestUpdater(t)
	world.want = agent.UpdatePolicy{Build: 210, Required: true}
	path := filepath.Join(u.in.dir, "update-notes.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if wait := u.follows(t.Context(), true); world.installs != 0 || wait != u.timing.retry[0] {
		t.Fatalf("installed without the refusal list: installs %d, wait %v", world.installs, wait)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := (agent.UpdateNotes{Refused: []int{210}}).Save(u.in.dir); err != nil {
		t.Fatal(err)
	}
	u.follows(t.Context(), false)
	if world.installs != 0 || u.state().Phase != updUndone {
		t.Fatal(u.state())
	}
}

func TestUndoSurvivesFailedNote(t *testing.T) {
	u, world, _, _ := newTestUpdater(t)
	world.want = agent.UpdatePolicy{Build: 210, Required: true}
	app := filepath.Join(t.TempDir(), "Program.exe")
	u.runtime.AppPath = app
	stage := agent.StagePath(app, 210)
	r := agent.UpdateRecord{HostPID: 1, HelperPID: 1, App: app, Stage: stage, Kept: stage, FromBuild: 200, Build: 210, Nonce: "last", Phase: agent.UpdateUndo, At: time.Now()}
	if err := r.Save(u.in.dir); err != nil {
		t.Fatal(err)
	}
	u.in.step = func(what string, do func() error) error {
		if what == "note" {
			return diskFull
		}
		return do()
	}
	start, err := u.in.recoverUpdate(app, 200)
	if errors.Is(err, errUpdateRuns) {
		t.Fatal(err)
	}
	u.begin(start)
	u.follows(t.Context(), true)
	if world.installs != 0 {
		t.Fatal("tried the failed version again")
	}
	u.in = newInstaller(u.in.dir)
	u.follows(t.Context(), false)
	if r, err := agent.ReadUpdateRecord(u.in.dir); err != nil || r != nil || !agent.ReadUpdateNotes(u.in.dir).Refuses(210) || world.installs != 0 {
		t.Fatal("did not finish recording the undo", r, err)
	}
}
