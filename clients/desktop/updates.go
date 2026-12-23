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
	lockAfter     time.Duration   // of an update that does not succeed
	lockLatest    time.Duration   // even if the download still moves
	moving        time.Duration   // a download without news for so long has stopped
	busy, signin  time.Duration   // how long an update waits for the person
	poll, guard   time.Duration
	settle        time.Duration
	freshlyOpened time.Duration // no random delay so soon after the start
}

var usualUpdateTiming = updateTiming{
	first: 3 * time.Second, every: 10 * time.Minute,
	retry:     []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute},
	lockAfter: 30 * time.Minute, lockLatest: 2 * time.Hour, moving: 5 * time.Minute,
	busy: 2 * time.Minute, signin: 16 * time.Minute, poll: 2 * time.Second, guard: 15 * time.Second,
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

	// Required: hosting cannot start before the update. Locked: it has ended as
	// well, because the update did not succeed for too long.
	Required bool   `json:"required,omitempty"`
	Locked   bool   `json:"locked,omitempty"`
	LockText string `json:"lockText,omitempty"`
	// Outcome tells once how the last update ended.
	Outcome     string `json:"outcome,omitempty"`
	OutcomeTone string `json:"outcomeTone,omitempty"` // success | warning
}

// updateWorld is what the controller needs from the platform.
type updateWorld interface {
	// policy asks the server, or takes what it last said along with the accounts.
	policy(context.Context) (agent.UpdatePolicy, error)
	release(context.Context, int) (*update.Release, error)
	// stage returns why the program cannot be replaced where it is, if so.
	stage(context.Context, *update.Release, func(agent.UpdateProgress)) (string, error)
	installBlock() string
	downloadURL(context.Context) string
	// handOver stops everything that uses the state on disk. It returns
	// agent.ErrUpdateBusy while the person is in the middle of something.
	handOver(ctx context.Context, r agent.UpdateRecord, force bool) error
	// abandon goes back to normal after a handOver without an installer.
	abandon()
	startInstaller() error
	lock(ctx context.Context, on bool) error
	signingIn() bool
	windowOpen() bool
	quit()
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
	fault    bool // the server cannot deliver, that locks nobody out
	moved    time.Time
	delayed  int // the build whose random delay is over
	failures int
	trial    string // nonce of the update that this program is on trial for
	leaving  bool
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
	case u.leaving, u.st.Required && !u.fault:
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
		u.trial = start.trial.Nonce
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

// run follows the server until ctx ends.
func (u *updateController) run(ctx context.Context, ready <-chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-ready:
	}
	go u.guard(ctx)
	if u.onTrial() != "" {
		go func() {
			select {
			case <-ctx.Done():
			case <-time.After(u.timing.settle):
				u.settle()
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
		wait = u.follows(ctx, false)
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
	if err != nil {
		text := agent.UserErrorText(err.Error())
		u.mutate(func(s *updateState) { s.Checking, s.CheckError = false, text })
		return errors.New(text)
	}
	n := agent.ReadUpdateNotes(u.in.dir)
	due := p.Build > u.runtime.Build && u.runtime.Build > 0
	refused := due && n.Refuses(p.Build)
	switch {
	case !due || refused:
		if n.Wanted != 0 {
			n.Wanted, n.Since = 0, time.Time{}
			_ = n.Save(u.in.dir)
		}
	case n.Wanted != p.Build || n.Since.After(u.now()):
		n.Wanted, n.Since = p.Build, u.now()
		_ = n.Save(u.in.dir)
	}
	u.mu.Lock()
	if u.want != p {
		u.want, u.failures, u.fault = p, 0, false
	}
	u.mu.Unlock()
	u.mutate(func(s *updateState) {
		s.Checking, s.Manual, s.CheckedAt = false, manual, u.now().UTC().Format(time.RFC3339)
		s.Available, s.Beta = due, p.Beta
		s.Required = due && !refused && p.Required
		s.CanSelfUpdate = due && !refused
		switch {
		case refused:
			s.Phase, s.Updating, s.Error, s.StageText = updUndone, false, "", ""
			s.Title, s.BlockReason = "新版本打不开，已换回原来的版本", ""
			if l := n.Last; l != nil && l.Build == p.Build && l.Version != "" {
				s.Title = fmt.Sprintf("v%s 打不开，已换回 v%s", l.Version, l.Old)
			}
		case !due:
			s.Phase, s.Updating, s.Error, s.StageText = updLatest, false, "", ""
			s.Title, s.SizeText, s.Notes, s.BlockReason, s.DownloadURL, s.LatestVersion = "", "", "", "", "", ""
		case s.Phase == updIdle || s.Phase == updLatest || s.Phase == updUndone:
			s.Phase, s.BlockReason = updAvailable, ""
		}
	})
	if !due || refused {
		u.unlock(ctx)
	}
	return nil
}

func (u *updateController) unlock(ctx context.Context) {
	if u.state().Locked && u.world.lock(ctx, false) == nil {
		u.mutate(func(s *updateState) { s.Locked, s.LockText = false, "" })
	}
}

// follows does whatever is due and returns when to look again.
func (u *updateController) follows(ctx context.Context, now bool) time.Duration {
	if u.turn.lock(ctx) != nil {
		return u.timing.every
	}
	defer u.turn.Unlock()
	if u.busyUpdating() {
		return u.timing.every
	}
	if u.ask(ctx, false) != nil {
		return u.timing.retry[0]
	}
	u.mu.Lock()
	p, due := u.want, u.st.CanSelfUpdate
	spread := time.Duration(0)
	if u.delayed != p.Build && !now && p.Spread > 0 && time.Since(u.opened) > u.timing.freshlyOpened {
		spread = time.Duration(mrand.Int64N(int64(min(p.Spread, 3600)))+1) * time.Second
	}
	u.delayed = p.Build
	u.mu.Unlock()
	if !due {
		return u.timing.every
	}
	if spread > 0 {
		// Not all computers at once.
		return spread
	}
	err := u.attempt(ctx, p.Build)
	if err == nil {
		return u.timing.every
	}
	if ctx.Err() != nil {
		return u.timing.every
	}
	u.in.log("attempt for build %d: %v", p.Build, err)
	u.mu.Lock()
	u.fault = errors.Is(err, agent.ErrUpdateServer)
	fault := u.fault
	wait := u.timing.retry[min(u.failures, len(u.timing.retry)-1)]
	u.failures++
	u.mu.Unlock()
	if fault {
		// The time in which nobody could have updated does not count.
		n := agent.ReadUpdateNotes(u.in.dir)
		n.Wanted, n.Since = p.Build, u.now()
		_ = n.Save(u.in.dir)
	}
	text := agent.UserErrorText(err.Error())
	u.mu.Lock()
	tell := u.failures == 3 && !fault
	u.mu.Unlock()
	if tell {
		// The administrator should hear about it, the person sees it anyway.
		n := agent.ReadUpdateNotes(u.in.dir)
		n.Last = &agent.UpdateOutcome{Result: "failed", From: u.runtime.Build, Build: p.Build, Old: u.runtime.Version, Reason: text, At: u.now().UTC(), Told: true}
		_ = n.Save(u.in.dir)
	}
	download := u.world.downloadURL(ctx)
	u.mutate(func(s *updateState) {
		s.Phase, s.Updating, s.Percent, s.Determinate, s.StageText, s.Error = updFailed, false, 0, false, "", text
		s.DownloadURL = download
	})
	return wait
}

func (u *updateController) attempt(ctx context.Context, build int) error {
	stage := func(phase, text string) {
		u.mutate(func(s *updateState) {
			s.Phase, s.Updating, s.Determinate, s.StageText, s.Error, s.BlockReason = phase, true, false, text, "", ""
		})
	}
	stage(updPreparing, "准备更新…")
	if reason := u.world.installBlock(); reason != "" {
		u.mutate(func(s *updateState) { s.BlockReason = reason })
		return errors.New(reason)
	}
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
		HostPID: os.Getpid(), HelperPID: os.Getpid(), App: u.runtime.AppPath, Stage: staged,
		FromBuild: u.runtime.Build, FromVersion: u.runtime.Version, Build: r.Build, Version: r.Version,
		Nonce: rand.Text(), Phase: agent.UpdatePrepared,
	}
	// The last update has worked long enough to be followed by another one.
	u.settle()
	for began := time.Now(); ; {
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
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(u.timing.poll):
		}
	}
	if err := u.world.startInstaller(); err != nil {
		u.world.abandon()
		u.setLeaving(false)
		return fmt.Errorf("无法启动更新程序: %w", err)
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
	u.mu.Lock()
	u.moved = u.now()
	u.mu.Unlock()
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

// guard ends hosting once the update has not succeeded for too long.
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

func (u *updateController) enforce(ctx context.Context) {
	u.mu.Lock()
	st, fault, moved, leaving := u.st, u.fault, u.moved, u.leaving
	u.mu.Unlock()
	if st.Locked && st.Required && !leaving {
		// The Core may have been started again since.
		_ = u.world.lock(ctx, true)
		return
	}
	if !st.Required || fault || leaving {
		return
	}
	n := agent.ReadUpdateNotes(u.in.dir)
	if n.Since.IsZero() {
		return
	}
	now := u.now()
	late := now.Sub(n.Since)
	if late < u.timing.lockAfter || late < u.timing.lockLatest && st.Phase == updDownloading && now.Sub(moved) < u.timing.moving {
		return
	}
	if err := u.world.lock(ctx, true); err != nil {
		u.in.log("cannot lock: %v", err)
		return
	}
	u.in.log("locked, the update has not succeeded since %s", n.Since.Format(time.RFC3339))
	download := st.DownloadURL
	if download == "" {
		download = u.world.downloadURL(ctx)
	}
	u.mutate(func(s *updateState) {
		s.Locked, s.LockText = true, "需要更新才能继续使用"
		if s.DownloadURL == "" {
			s.DownloadURL = download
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
