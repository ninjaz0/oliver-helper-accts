package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	mrand "math/rand/v2"
	"os"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// The server decides which build a computer has to run. This program follows
// without asking: it downloads the new one in the background and restarts. While
// it cannot, hosting goes on for a while and then stops until it can.

// Update phases broadcast as "update_state".
const (
	updIdle        = "idle"        // never asked successfully
	updLatest      = "latest"      // nothing to do
	updAvailable   = "available"   // known, starts in a moment
	updPreparing   = "preparing"   // reading the description of the release
	updDownloading = "downloading" // fetching files
	updVerifying   = "verifying"
	updInstalling  = "installing"  // waits for its turn, then hands over
	updRelaunching = "relaunching" // the installer has started, this program leaves
	updFailed      = "failed"      // tries again by itself
	updUndone      = "undone"      // did not work here, waits for the next release
)

type updateTiming struct {
	first, every  time.Duration   // questions to the server without a push
	retry         []time.Duration // after a failure, the last one repeats
	lockAfter     time.Duration   // of an update that fails for a reason on this computer
	busy, signin  time.Duration   // how long an update waits for the person
	poll, guard   time.Duration
	confirm       time.Duration // how old an answer of the server may be before it hands over
	last          time.Duration // for the answer right before it installs, the hosted login waits
	patience      time.Duration // for the Core. A program whose Core does not start still updates
	settle        time.Duration
	freshlyOpened time.Duration // no random delay so soon after the start
}

var usualUpdateTiming = updateTiming{
	first: 3 * time.Second, every: 10 * time.Minute,
	retry:     []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute},
	lockAfter: 30 * time.Minute,
	busy:      2 * time.Minute, signin: 16 * time.Minute, poll: 2 * time.Second, guard: 15 * time.Second,
	confirm: 10 * time.Second, last: 5 * time.Second, patience: 2 * time.Minute,
	settle: updateSettleTime, freshlyOpened: 2 * time.Minute,
}

// updateState is the shell-level update model. All user-visible strings are built
// here in Go so the frontend only maps fields to components (docs §0.1).
type updateState struct {
	Phase    string `json:"phase"`
	Checking bool   `json:"checking"`
	// Manual is true when the last finished check was user-initiated (settings shows
	// "已是最新版本" only then).
	Manual    bool   `json:"manual"`
	CheckedAt string `json:"checkedAt,omitempty"`

	CurrentVersion string `json:"currentVersion"`
	CurrentBuild   int    `json:"currentBuild"`
	CurrentLabel   string `json:"currentLabel"` // "v0.2.0（构建 200）"
	// Beta: only insiders have this version so far, as the server says.
	Beta bool `json:"beta,omitempty"`

	Available     bool   `json:"available"`
	CanSelfUpdate bool   `json:"canSelfUpdate"`
	LatestVersion string `json:"latestVersion,omitempty"`
	Title         string `json:"title,omitempty"`    // "新版本 v0.2.1"
	SizeText      string `json:"sizeText,omitempty"` // "1.2 MB"
	BlockReason   string `json:"blockReason,omitempty"`
	DownloadURL   string `json:"downloadUrl,omitempty"`
	Notes         string `json:"notes,omitempty"`

	Updating    bool    `json:"updating"`
	Percent     float64 `json:"percent"`     // 0..100 of the download
	Determinate bool    `json:"determinate"` // false: show the indeterminate sweep
	StageText   string  `json:"stageText,omitempty"`

	Error      string `json:"error,omitempty"`      // why the last attempt failed
	CheckError string `json:"checkError,omitempty"` // last check failure

	// Required: the server wants no older program to host. Locked: hosting has
	// ended, see mustLock.
	Required bool   `json:"required,omitempty"`
	Locked   bool   `json:"locked,omitempty"`
	LockText string `json:"lockText,omitempty"`
	// Outcome tells once how the last update ended.
	Outcome     string `json:"outcome,omitempty"`
	OutcomeTone string `json:"outcomeTone,omitempty"` // success | warning
}

// updateWorld is what the controller needs from the platform.
type updateWorld interface {
	// policy asks the server, every time.
	policy(context.Context) (agent.UpdatePolicy, error)
	release(context.Context, int) (*update.Release, error)
	stage(context.Context, *update.Release, func(agent.UpdateProgress)) (stagedUpdate, error)
	// installBlock returns why the program cannot be replaced where it is, if so.
	installBlock() string
	downloadURL(context.Context) string
	// handOver stops everything that uses the state on disk. It returns
	// agent.ErrUpdateBusy while the person is in the middle of something.
	handOver(ctx context.Context, r agent.UpdateRecord, force bool) error
	// abandon goes back to normal after a handOver without an installer.
	abandon()
	startInstaller() error
	// lock ends hosting for a minute, or lets it go on. locked is what the Core
	// says, whoever has locked it.
	lock(ctx context.Context, on bool) error
	locked() bool
	signingIn() bool
	windowOpen() bool
	quit()
}

// stagedUpdate is a checked program next to the installed one.
type stagedUpdate struct {
	stage, kept    string // see agent.UpdateRecord
	original, next string
}

type updateController struct {
	world     updateWorld
	in        installer
	runtime   runtimeInfo
	broadcast func(updateState)
	now       func() time.Time
	timing    updateTiming
	opened    time.Time
	turn      operationGate // one attempt at a time
	wake      chan struct{}

	mu       sync.Mutex
	st       updateState
	want     agent.UpdatePolicy
	asked    time.Time // when the server last said that
	refused  bool      // that build did not work here
	here     bool      // the last attempt has failed for a reason on this computer
	byHand   int       // a build that this one is too old for
	delayed  int       // the build whose random delay is over
	failures int
	trial    string    // nonce of the update that this program is on trial for
	settles  time.Time // when that is over
	leaving  bool
	hurried  bool

	lockError string // so that it is not written down every few seconds
}

func newUpdateController(world updateWorld, in installer, rt runtimeInfo, broadcast func(updateState)) *updateController {
	u := &updateController{world: world, in: in, runtime: rt, broadcast: broadcast, now: time.Now, timing: usualUpdateTiming, opened: time.Now(), wake: make(chan struct{}, 1)}
	u.st = updateState{
		Phase:          updIdle,
		CurrentVersion: rt.Version,
		CurrentBuild:   rt.Build,
		CurrentLabel:   fmt.Sprintf("v%s（构建 %d）", rt.Version, rt.Build),
	}
	return u
}

func (u *updateController) state() updateState {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.st
}

func (u *updateController) mutate(fn func(*updateState)) updateState {
	u.mu.Lock()
	old := u.st
	fn(&u.st)
	st := u.st
	u.mu.Unlock()
	if u.broadcast != nil && st != old {
		u.broadcast(st)
	}
	return st
}

// busyUpdating reports that this program is about to be replaced.
func (u *updateController) busyUpdating() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.leaving
}

var (
	errUpdateFirst  = errors.New("正在更新，完成后就可以使用")
	errUpdateLocked = errors.New("需要更新才能继续使用，请在设置的「版本与更新」里查看")
)

// allowHosting refuses to begin hosting with a program that the server does not
// accept any more. Giving accounts back and signing out always work.
func (u *updateController) allowHosting() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case u.st.Locked:
		return errUpdateLocked
	case u.leaving, u.st.Required && u.failures == 0:
		return errUpdateFirst
	}
	return nil
}

// nudge makes the controller look again at once, for example after a push.
func (u *updateController) nudge() {
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

// hurry is a click on 「立即更新」 or 「重试」: no more waiting.
func (u *updateController) hurry() {
	u.mu.Lock()
	u.hurried = true
	u.mu.Unlock()
	u.nudge()
}

func (u *updateController) takeHurry() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	h := u.hurried
	u.hurried = false
	return h
}

// follow hears what the server said along with the accounts.
func (u *updateController) follow(p *agent.UpdatePolicy) {
	if p == nil {
		return
	}
	u.mu.Lock()
	changed := *p != u.want
	u.mu.Unlock()
	if changed {
		u.nudge()
	}
}

// begin takes over what recoverUpdate found out at the start.
func (u *updateController) begin(start updateStart) {
	if start.trial != nil {
		u.mu.Lock()
		u.trial, u.settles = start.trial.Nonce, time.Now().Add(u.timing.settle)
		u.mu.Unlock()
		u.in.welcome(*start.trial)
	}
	n := agent.ReadUpdateNotes(u.in.dir)
	l := n.Last
	if l == nil || l.Told {
		return
	}
	u.mutate(func(s *updateState) {
		switch l.Result {
		case "updated":
			s.Outcome, s.OutcomeTone = "已更新到 v"+l.Version, "success"
		case "undone":
			s.Outcome, s.OutcomeTone = fmt.Sprintf("v%s 打不开，已换回 v%s", l.Version, l.Old), "warning"
		}
	})
	l.Told = true
	_ = n.Save(u.in.dir)
}

// run follows the server until ctx ends. It begins once an update is accepted,
// and does not wait for ever for a Core: the next release may repair it.
func (u *updateController) run(ctx context.Context, accepted, ready <-chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-accepted:
	}
	select {
	case <-ctx.Done():
		return
	case <-ready:
	case <-time.After(u.timing.patience):
	}
	go u.guard(ctx)
	if u.onTrial() != "" {
		go func() {
			select {
			case <-ctx.Done():
			case <-time.After(u.timing.settle):
				u.settle()
				u.nudge()
			}
		}()
	}
	for wait := u.timing.first; ; {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-u.wake:
			timer.Stop()
		}
		wait = u.follows(ctx, u.takeHurry())
	}
}

func (u *updateController) onTrial() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.trial
}

func (u *updateController) settle() {
	if nonce := u.onTrial(); nonce != "" && u.in.settle(nonce) == nil {
		u.mu.Lock()
		u.trial = ""
		u.mu.Unlock()
	}
}

// check is a click on 「检查更新」. It also starts an update that is due.
func (u *updateController) check(ctx context.Context) (updateState, error) {
	if u.busyUpdating() {
		return u.state(), errors.New("更新正在进行中")
	}
	if err := u.ask(ctx, true); err != nil {
		return u.state(), err
	}
	u.nudge()
	return u.state(), nil
}

// ask learns what the server wants.
func (u *updateController) ask(ctx context.Context, manual bool) error {
	u.mutate(func(s *updateState) { s.Checking, s.Manual, s.CheckError = true, false, "" })
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	p, err := u.world.policy(ctx)
	var n agent.UpdateNotes
	if err == nil {
		n, err = agent.LoadUpdateNotes(u.in.dir)
	}
	if err != nil {
		text := agent.UserErrorText(err.Error())
		u.mutate(func(s *updateState) { s.Checking, s.CheckError = false, text })
		return errors.New(text)
	}
	due := p.Build > u.runtime.Build && u.runtime.Build > 0
	refused := due && n.Refuses(p.Build)
	wanted := p.Build
	if !due || refused {
		wanted = 0
	}
	// Only the automatic check owns the turn to write notes. A simultaneous
	// manual check must not overwrite a refusal just saved by recordUndo.
	if !manual && (n.Wanted != wanted || n.Since.After(u.now())) {
		n.Wanted, n.Since, n.Fails = wanted, time.Time{}, 0
		_ = n.Save(u.in.dir)
	}
	block := ""
	if wanted != 0 {
		block = u.world.installBlock()
	}
	u.mu.Lock()
	if wanted != 0 && u.byHand == wanted {
		block = agent.ErrUpdateByHand.Error()
	}
	if u.want.Build != p.Build {
		u.failures, u.here = 0, false
	}
	u.want, u.asked, u.refused = p, u.now(), refused
	u.mu.Unlock()
	u.mutate(func(s *updateState) {
		s.Checking, s.Manual, s.CheckedAt = false, manual, u.now().UTC().Format(time.RFC3339)
		s.Available, s.Beta = due, p.Beta
		s.Required = due && !refused && p.Required
		s.CanSelfUpdate, s.BlockReason = wanted != 0 && block == "", block
		switch {
		case refused:
			s.Phase, s.Updating, s.Error, s.StageText = updUndone, false, "", ""
			s.Title = "新版本打不开，已换回原来的版本"
			if l := n.Last; l != nil && l.Build == p.Build && l.Version != "" {
				s.Title = fmt.Sprintf("v%s 打不开，已换回 v%s", l.Version, l.Old)
			}
		case !due:
			s.Phase, s.Updating, s.Error, s.StageText = updLatest, false, "", ""
			s.Title, s.SizeText, s.Notes, s.DownloadURL, s.LatestVersion = "", "", "", "", ""
		case s.Phase == updIdle || s.Phase == updLatest || s.Phase == updUndone:
			s.Phase = updAvailable
		}
	})
	return nil
}

// errUpdateChanged ends an attempt that the server does not want any more.
var errUpdateChanged = errors.New("更新已暂停或更换，稍后重新检查")

// follows does whatever is due and returns when to look again.
func (u *updateController) follows(ctx context.Context, now bool) time.Duration {
	if u.turn.lock(ctx) != nil {
		return u.timing.every
	}
	defer u.turn.Unlock()
	if u.busyUpdating() {
		return u.timing.every
	}
	defer u.enforce(ctx)
	// Recovery may have started the old program before it could save the refusal.
	r, err := agent.ReadUpdateRecord(u.in.dir)
	if err != nil {
		return u.timing.retry[0]
	}
	if r != nil && r.Phase == agent.UpdateUndo && r.FromBuild == u.runtime.Build && r.App == u.runtime.AppPath {
		if err := u.in.recordUndo(r); err != nil {
			return u.timing.retry[0]
		}
	}
	if u.ask(ctx, false) != nil {
		return u.timing.retry[0]
	}
	u.enforce(ctx)
	u.mu.Lock()
	p, due := u.want, u.want.Build > u.runtime.Build && u.runtime.Build > 0 && !u.refused
	trial := time.Until(u.settles)
	if u.trial == "" {
		trial = 0
	}
	spread := time.Duration(0)
	if u.delayed != p.Build && !now && p.Spread > 0 && time.Since(u.opened) > u.timing.freshlyOpened {
		spread = time.Duration(mrand.Int64N(int64(min(p.Spread, 3600)))+1) * time.Second
	}
	u.mu.Unlock()
	if !due {
		return u.timing.every
	}
	if trial > 0 {
		// The last update still needs the old program next to it.
		return trial
	}
	n, err := agent.LoadUpdateNotes(u.in.dir)
	if err != nil {
		return u.timing.retry[0]
	}
	if l := n.Last; n.Fails > 0 && l != nil && l.Build == p.Build {
		// The installer gave up and has opened this program again. That must not
		// happen every few seconds.
		wait := u.timing.retry[min(n.Fails-1, len(u.timing.retry)-1)] - u.now().Sub(l.At)
		if wait > 0 && wait <= u.timing.every+u.timing.retry[len(u.timing.retry)-1] && !now {
			if u.state().Phase != updFailed {
				err := errors.New(l.Reason)
				if l.Here {
					err = agent.UpdateFailsHere(err)
				}
				u.failed(ctx, p.Build, err)
			}
			return wait
		}
	}
	u.mu.Lock()
	u.delayed = p.Build
	u.mu.Unlock()
	if spread > 0 {
		// Not all computers at once.
		return spread
	}
	err = u.attempt(ctx, p.Build)
	if err == nil || ctx.Err() != nil {
		return u.timing.every
	}
	u.in.log("attempt for build %d: %v", p.Build, err)
	if errors.Is(err, errUpdateChanged) {
		u.mutate(func(s *updateState) {
			s.Phase, s.Updating, s.Percent, s.Determinate, s.StageText = updAvailable, false, 0, false, ""
		})
		return time.Millisecond
	}
	u.mu.Lock()
	wait := u.timing.retry[min(u.failures, len(u.timing.retry)-1)]
	u.mu.Unlock()
	u.failed(ctx, p.Build, err)
	return wait
}

// failed remembers and shows why an attempt did not succeed.
func (u *updateController) failed(ctx context.Context, build int, err error) {
	here := errors.As(err, new(agent.UpdateHereError))
	text := agent.UserErrorText(err.Error())
	u.mu.Lock()
	u.here = here
	u.failures++
	if errors.Is(err, agent.ErrUpdateByHand) {
		u.byHand = build
	}
	tell := u.failures == 3 && !errors.Is(err, agent.ErrUpdateServer)
	u.mu.Unlock()
	n, readErr := agent.LoadUpdateNotes(u.in.dir)
	old := n
	if !here {
		n.Since = time.Time{}
	} else if n.Since.IsZero() {
		n.Since = u.now()
	}
	if tell {
		// The administrator should hear about it, the person sees it anyway.
		n.Last = &agent.UpdateOutcome{Result: "failed", From: u.runtime.Build, Build: build, Old: u.runtime.Version, Reason: text, At: u.now().UTC(), Told: true}
	}
	if readErr == nil && (n.Since != old.Since || tell) {
		_ = n.Save(u.in.dir)
	}
	byHand, download := errors.Is(err, agent.ErrUpdateByHand), u.world.downloadURL(ctx)
	u.mutate(func(s *updateState) {
		s.Phase, s.Updating, s.Percent, s.Determinate, s.StageText, s.Error = updFailed, false, 0, false, "", text
		s.DownloadURL = download
		if byHand {
			s.CanSelfUpdate, s.BlockReason = false, text
		}
	})
}

// changed asks the server whether it still wants a build.
func (u *updateController) changed(ctx context.Context, build int, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	p, err := u.world.policy(ctx)
	if err != nil {
		return err
	}
	if p.Build != build {
		return errUpdateChanged
	}
	return nil
}

// watchPolicy ends an attempt as soon as the server wants something else.
func (u *updateController) watchPolicy(ctx context.Context, build int, stop context.CancelCauseFunc) {
	tick := time.NewTicker(u.timing.every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-u.wake:
		case <-tick.C:
		}
		if errors.Is(u.changed(ctx, build, 35*time.Second), errUpdateChanged) {
			stop(errUpdateChanged)
			return
		}
	}
}

func (u *updateController) attempt(parent context.Context, build int) (err error) {
	if reason := u.world.installBlock(); reason != "" {
		return agent.UpdateFailsHere(errors.New(reason))
	}
	ctx, stop := context.WithCancelCause(parent)
	defer func() {
		if err != nil && context.Cause(ctx) == errUpdateChanged {
			err = errUpdateChanged
		}
		stop(nil)
	}()
	go u.watchPolicy(ctx, build, stop)
	stage := func(phase, text string) {
		u.mutate(func(s *updateState) {
			s.Phase, s.Updating, s.Determinate, s.StageText, s.Error = phase, true, false, text, ""
		})
	}
	stage(updPreparing, "准备更新…")
	// The last update has worked long enough to be followed by another one. Its
	// files go before the next ones come.
	u.settle()
	r, err := u.world.release(ctx, build)
	if err != nil {
		return err
	}
	u.mutate(func(s *updateState) {
		s.LatestVersion, s.Title, s.Notes = r.Version, "新版本 v"+r.Version, r.Notes
	})
	staged, err := u.world.stage(ctx, r, u.progress)
	if err != nil {
		return err
	}
	stage(updInstalling, "等待当前操作完成…")
	record := agent.UpdateRecord{
		HostPID: os.Getpid(), HelperPID: os.Getpid(), App: u.runtime.AppPath, Stage: staged.stage, Kept: staged.kept,
		FromBuild: u.runtime.Build, FromVersion: u.runtime.Version, Build: r.Build, Version: r.Version,
		Original: staged.original, Next: staged.next, Nonce: rand.Text(), Phase: agent.UpdatePrepared,
	}
	var confirmed time.Time
	for began := time.Now(); ; {
		// The administrator may have stopped it while it was on its way or
		// waiting. Without an answer nothing is installed.
		if confirmed.IsZero() || time.Since(confirmed) > u.timing.confirm {
			if err := u.changed(ctx, build, 35*time.Second); err != nil {
				return err
			}
			confirmed = time.Now()
		}
		limit := u.timing.busy
		if u.world.signingIn() {
			limit = u.timing.signin
		}
		force := time.Since(began) > limit
		record.At, record.Reopen = time.Now(), u.world.windowOpen()
		u.setLeaving(true)
		err := u.world.handOver(ctx, record, force)
		if err == nil {
			break
		}
		u.setLeaving(false)
		if !errors.Is(err, agent.ErrUpdateBusy) || force {
			return agent.UpdateFailsHere(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(u.timing.poll):
		}
	}
	// Handing over may take a while, and so may the wait before it. To give up
	// here spares a restart. The installer asks once more.
	if err := u.changed(ctx, build, u.timing.last); err != nil {
		u.world.abandon()
		u.setLeaving(false)
		return err
	}
	if err := u.world.startInstaller(); err != nil {
		u.world.abandon()
		u.setLeaving(false)
		return agent.UpdateFailsHere(fmt.Errorf("无法启动更新程序: %w", err))
	}
	stage(updRelaunching, "即将重启…")
	u.world.quit()
	return nil
}

func (u *updateController) setLeaving(on bool) {
	u.mu.Lock()
	u.leaving = on
	u.mu.Unlock()
}

func (u *updateController) progress(p agent.UpdateProgress) {
	u.mutate(func(s *updateState) {
		s.Updating = true
		switch p.Stage {
		case agent.StageDownloading:
			pct := math.Floor(100 * float64(p.Done) / float64(max(p.Total, 1)))
			s.Phase, s.Determinate, s.Percent = updDownloading, true, pct
			s.StageText, s.SizeText = fmt.Sprintf("下载中 %.0f%%", pct), agent.FormatBytes(p.Total)
		case agent.StageVerifying:
			s.Phase, s.Determinate, s.Percent, s.StageText = updVerifying, true, 100, "校验中…"
		}
	})
}

// guard looks again from time to time whether hosting has to end.
func (u *updateController) guard(ctx context.Context) {
	tick := time.NewTicker(u.timing.guard)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		u.enforce(ctx)
	}
}

// lockFacts is all that decides whether this program is locked.
type lockFacts struct {
	policy  agent.UpdatePolicy
	asked   time.Time // when the server said that
	runs    int       // this build
	refused bool      // the build that the server wants did not work here
	here    bool      // the last attempt failed for a reason on this computer
	since   time.Time // since when that has been so
	now     time.Time
}

// mustLock decides that hosting ends until the update succeeds. It is asked again
// all the time and nothing else remembers a lock, so whatever changes takes it
// away: a push that is held, a server that fails, a new version. In doubt it does
// not lock. The server refuses an old program by itself.
func mustLock(f lockFacts, t updateTiming) bool {
	due := f.runs > 0 && f.policy.Build > f.runs && f.policy.Required && !f.refused
	known := !f.asked.IsZero() && !f.asked.After(f.now) && f.now.Sub(f.asked) <= 3*t.every
	return due && known && f.here && !f.since.IsZero() && f.now.Sub(f.since) >= t.lockAfter
}

// enforce makes the Core do what mustLock says.
func (u *updateController) enforce(ctx context.Context) {
	u.mu.Lock()
	leaving, was := u.leaving, u.st.Locked
	f := lockFacts{policy: u.want, asked: u.asked, runs: u.runtime.Build, refused: u.refused, here: u.here, now: u.now()}
	u.mu.Unlock()
	if leaving {
		return // The Core is about to end, and changes nothing any more.
	}
	if f.here {
		if n := agent.ReadUpdateNotes(u.in.dir); n.Wanted == f.policy.Build {
			f.since = n.Since
		}
	}
	on := mustLock(f, u.timing)
	if on || was || u.world.locked() {
		// A lock lasts for a minute, so this also renews it.
		text := ""
		if err := u.world.lock(ctx, on); err != nil {
			text = fmt.Sprintf("cannot change the lock to %v: %v", on, err)
		}
		u.mu.Lock()
		news := text != u.lockError
		u.lockError = text
		u.mu.Unlock()
		if news && text != "" {
			u.in.log("%s", text)
		}
	}
	if on != was {
		u.in.log("locked: %v", on)
	}
	u.mutate(func(s *updateState) {
		s.Locked, s.LockText = on, ""
		if on {
			s.LockText = "需要更新才能继续使用"
		}
	})
}

// left notes that this program ends in order.
func (u *updateController) left() {
	if nonce := u.onTrial(); nonce != "" {
		u.in.leave(nonce)
	}
}

// prepareHandOver has a Core leave everything as it is for the next program.
func prepareHandOver(ctx context.Context, core coreCaller, r agent.UpdateRecord, force bool) error {
	r.Phase = agent.UpdatePrepared
	raw, err := json.Marshal(map[string]any{"record": r, "force": force})
	if err != nil {
		return err
	}
	if _, err := core.Call(ctx, "prepare_update", raw); err != nil {
		// The text is all that is left of an error from another process.
		if err.Error() == agent.ErrUpdateBusy.Error() {
			return agent.ErrUpdateBusy
		}
		return err
	}
	return nil
}

func lockCore(ctx context.Context, core coreCaller, on bool) error {
	raw, _ := json.Marshal(map[string]bool{"locked": on})
	_, err := core.Call(ctx, "set_update_lock", raw)
	return err
}
