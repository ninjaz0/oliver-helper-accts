package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// The program that was installed before replaces itself: it is known to work on
// this computer. It runs a second time as the installer, exchanges the two
// programs, starts the new one and undoes everything if that does not come up.
//
// The new program does not touch the state on disk before the installer has
// accepted it. For some minutes more the old one stays on disk. If the new one
// keeps crashing in that time, it goes back by itself, see recoverUpdate.

const (
	finishArg = "--finish-accts-update"

	coreStopTimeout  = 5 * time.Second  // of the shell for a Core in its own process
	updateHandOver   = time.Minute      // for a helper to end, which may take a login back first
	updateExitWait   = 45 * time.Second // for the old processes to end, longer than coreStopTimeout
	updateHealthWait = 75 * time.Second // for the new program to come up, virus scanners take their time
	updateLongest    = 5 * time.Minute  // from the first record to the last word of the installer
	updateNoShow     = 20 * time.Second // for a new program to appear, where the system does not name its process
	updateSettleTime = 3 * time.Minute  // of work before the old program is deleted
	updateMaxStarts  = 3                // of a new program that ends without order
)

var (
	errHandoff = errors.New("无法确认更新交接，已暂停更新，请重新打开 Oliver ACCTS")
	// errUpdateRuns tells a program that was opened in the middle of an update to
	// leave. The installer opens the right one.
	errUpdateRuns = errors.New("正在更新，完成后会自动打开")
)

// installOps is what differs between the systems, and what tests replace.
type installOps struct {
	exchange func(app, stage string) error // leaves the installed program in stage
	launch   func(app string, reopen bool) (pid int, err error)
	find     func(app string) []int // processes of the application, nil if launch names them
	alive    func(pid int) bool
	end      func(pid int, app string)
	identify func(app string) string
}

type installer struct {
	dir string
	installOps
	exitWait, healthWait, noShow time.Duration
}

func newInstaller(dir string) installer {
	return installer{dir: dir, installOps: systemInstall, exitWait: updateExitWait, healthWait: updateHealthWait, noShow: updateNoShow}
}

func (in installer) wait(limit time.Duration, ok func() bool) bool {
	for until := time.Now().Add(limit); ; time.Sleep(50 * time.Millisecond) {
		if ok() {
			return true
		}
		if time.Now().After(until) {
			return false
		}
	}
}

func (in installer) lock(limit time.Duration) (func(), error) {
	var unlock func()
	if !in.wait(limit, func() bool { var err error; unlock, err = agent.AcquireStateLock(in.dir); return err == nil }) {
		return nil, errHandoff
	}
	return unlock, nil
}

// busy reports whether a process of an update that just runs is alive.
func (in installer) busy(r *agent.UpdateRecord, pid int) bool {
	age := time.Since(r.At)
	return age > -time.Minute && age < updateLongest && in.alive(pid)
}

func (in installer) log(format string, args ...any) {
	_ = agent.ProcessLog(in.dir, "desktop").Line("INFO", "update", fmt.Sprintf(format, args...))
}

// finish is the whole work of the installer.
func (in installer) finish(app string) error {
	r, err := agent.ReadUpdateRecord(in.dir)
	if err != nil || r == nil || r.App != app || r.Phase != agent.UpdateReady {
		return errHandoff
	}
	r.InstallerPID = os.Getpid()
	if err := r.Save(in.dir); err != nil {
		return err
	}
	in.log("installing %s over %s", r.Version, r.FromVersion)
	gone := in.wait(in.exitWait, func() bool { return !in.alive(r.HostPID) && !in.alive(r.HelperPID) })
	if !gone {
		// Whoever still runs notices that the record is gone and goes on.
		_ = agent.ClearUpdateRecord(in.dir)
		return in.failed(*r, "旧版本没有按时退出")
	}
	unlock, err := in.lock(10 * time.Second)
	if err != nil {
		_ = agent.ClearUpdateRecord(in.dir)
		return errors.Join(in.failed(*r, "本机数据仍被占用"), in.open(app, r.Reopen))
	}
	defer func() { unlock() }()
	// Somebody may have opened the old program again and withdrawn the update.
	now, err := agent.ReadUpdateRecord(in.dir)
	if err != nil || now == nil || now.Nonce != r.Nonce || now.Phase != r.Phase || now.InstallerPID != r.InstallerPID {
		return errHandoff
	}
	_ = agent.ClearUpdateHealth(in.dir)
	r.Original = in.identify(app)
	r.Phase = agent.UpdateSwapping
	if r.Original == "" {
		err = errors.New("无法识别已安装的程序")
	} else if err = r.Save(in.dir); err == nil {
		err = in.exchange(app, r.Stage)
	}
	if err != nil {
		in.log("exchange failed: %v", err)
		_ = agent.ClearUpdateRecord(in.dir)
		return errors.Join(in.failed(*r, "系统不允许替换程序"), in.open(app, r.Reopen))
	}
	r.Phase = agent.UpdateStarted
	if err := r.Save(in.dir); err != nil {
		return errors.Join(err, in.undo(r, 0, "无法保存更新进度"))
	}
	unlock()
	unlock = func() {}

	var before []int
	if in.find != nil {
		before = in.find(app)
	}
	launched, looked := time.Now(), time.Time{}
	pid, err := in.launch(app, r.Reopen)
	if err != nil {
		in.log("launch failed: %v", err)
		return in.undo(r, 0, "系统无法打开新版本")
	}
	reason := "新版本没有按时启动完成"
	ok := false
	in.wait(in.healthWait, func() bool {
		h, found := agent.ReadUpdateHealth(in.dir, r.Nonce)
		if found {
			pid = h.PID
		}
		if found && h.OK {
			ok = true
			return true
		}
		// This process was started from the same place. Unless it is found there,
		// not to find another one means nothing.
		if pid == 0 && slices.Contains(before, os.Getpid()) && time.Since(looked) > 300*time.Millisecond {
			looked = time.Now()
			for _, p := range in.find(app) {
				if !slices.Contains(before, p) {
					pid = p
				}
			}
			if pid == 0 && time.Since(launched) > in.noShow {
				reason = "新版本启动后意外退出"
				return true
			}
		}
		if pid > 0 && !in.alive(pid) {
			reason = "新版本启动后意外退出"
			return true
		}
		return false
	})
	if !ok {
		return in.undo(r, pid, reason)
	}
	r.Phase = agent.UpdateTrial
	if err := r.Save(in.dir); err != nil {
		return errors.Join(err, in.undo(r, pid, "无法保存更新进度"))
	}
	in.log("%s works", r.Version)
	return nil
}

// undo puts the old program back and opens it. Only the program goes back, never
// the state: old credentials would not work any more.
func (in installer) undo(r *agent.UpdateRecord, pid int, reason string) error {
	in.log("going back to %s: %s", r.FromVersion, reason)
	if pid > 0 && in.alive(pid) {
		in.end(pid, r.App)
	}
	if err := in.putBack(r, reason); err != nil {
		return err
	}
	return in.open(r.App, r.Reopen)
}

func (in installer) putBack(r *agent.UpdateRecord, reason string) error {
	unlock, err := in.lock(10 * time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	r.Phase = agent.UpdateSwapping
	if err := r.Save(in.dir); err != nil {
		return err
	}
	if in.identify(r.App) != r.Original {
		if err := in.exchange(r.App, r.Stage); err != nil {
			in.log("cannot go back: %v", err)
			return err
		}
	}
	r.Phase, r.Reason = agent.UpdateUndone, reason
	return r.Save(in.dir)
}

func (in installer) open(app string, reopen bool) error {
	_, err := in.launch(app, reopen)
	return err
}

func (in installer) failed(r agent.UpdateRecord, reason string) error {
	in.log("update failed: %s", reason)
	n := agent.ReadUpdateNotes(in.dir)
	n.Last = outcome(r, "failed", reason)
	return errors.Join(errors.New(reason), n.Save(in.dir))
}

func outcome(r agent.UpdateRecord, result, reason string) *agent.UpdateOutcome {
	return &agent.UpdateOutcome{Result: result, From: r.FromBuild, Build: r.Build, Version: r.Version, Old: r.FromVersion, Reason: reason, At: time.Now().UTC()}
}

// updateStart is what recoverUpdate found out about the program that starts.
type updateStart struct {
	trial   *agent.UpdateRecord // this is a new program on trial
	report  *agent.UpdateRecord // the installer waits for a sign of life
	service bool                // the background service ran before the update
	hold    func()              // releases agent.HoldTrial, for tests. To keep it is what matters.
}

// recoverUpdate runs at the start of every program, before it opens anything. It
// finishes or undoes what an update left, whatever has interrupted it.
func (in installer) recoverUpdate(app string, build int) (updateStart, error) {
	var none updateStart
	r, err := agent.ReadUpdateRecord(in.dir)
	if err != nil {
		// Nobody can tell what it said. The program that runs does work.
		in.log("dropping an unreadable update record")
		return none, agent.ClearUpdateRecord(in.dir)
	}
	if r == nil {
		return none, nil
	}
	if r.App != app {
		if in.busy(r, r.InstallerPID) {
			return none, errUpdateRuns
		}
		// Another copy of the program. The record of the first one means nothing
		// here, and it must not block this one for good.
		in.log("dropping the update record of %s", r.App)
		return none, agent.ClearUpdateRecord(in.dir)
	}
	settled := func(p string) bool {
		return p == agent.UpdateStarted || p == agent.UpdateTrial || p == agent.UpdateUndone
	}
	if !settled(r.Phase) {
		// An installer may be about to start, or in the middle of its work.
		in.wait(3*time.Second, func() bool {
			now, err := agent.ReadUpdateRecord(in.dir)
			if err != nil || now == nil {
				r = nil
				return true
			}
			r = now
			return settled(r.Phase) || in.busy(r, r.InstallerPID) || in.busy(r, r.HostPID)
		})
		if r == nil {
			return none, nil
		}
	}
	switch r.Phase {
	case agent.UpdatePrepared, agent.UpdateReady:
		if in.busy(r, r.InstallerPID) || in.busy(r, r.HostPID) {
			return none, errUpdateRuns
		}
		in.log("the update to %s was interrupted before it began", r.Version)
		return none, agent.ClearUpdateRecord(in.dir)
	case agent.UpdateSwapping:
		if in.busy(r, r.InstallerPID) {
			return none, errUpdateRuns
		}
		if r.Original != "" && in.identify(app) == r.Original {
			in.log("the update to %s was interrupted", r.Version)
			return updateStart{service: r.RestoreService}, agent.ClearUpdateRecord(in.dir)
		}
	}
	if r.Phase == agent.UpdateUndone || build == r.FromBuild {
		n := agent.ReadUpdateNotes(in.dir)
		if !n.Refuses(r.Build) {
			n.Refused = append(n.Refused, r.Build)
		}
		n.Last = outcome(*r, "undone", r.Reason)
		agent.RemoveOldStages(app) // nobody tries that one again
		return updateStart{service: r.RestoreService}, errors.Join(n.Save(in.dir), agent.ClearUpdateRecord(in.dir))
	}
	if build != r.Build {
		// Somebody has installed yet another version by hand.
		return updateStart{service: r.RestoreService}, agent.ClearUpdateRecord(in.dir)
	}
	hold, err := agent.HoldTrial(in.dir)
	if err != nil {
		// It runs already, somebody has clicked on it once more. This process is
		// about to pass that on and leave, which is no crash.
		return none, nil
	}
	if r.Phase == agent.UpdateStarted && in.alive(r.InstallerPID) {
		if err := (agent.UpdateHealth{Nonce: r.Nonce, PID: os.Getpid()}).Save(in.dir); err != nil {
			hold()
			return none, err
		}
		return updateStart{trial: r, report: r, service: r.RestoreService, hold: hold}, nil
	}
	// The new program, and no installer watches any more.
	r.Phase, r.HostPID = agent.UpdateTrial, os.Getpid()
	r.Starts++
	if r.Starts > updateMaxStarts {
		in.log("%s has ended %d times without order", r.Version, r.Starts-1)
		if err := in.undo(r, 0, "新版本多次意外退出"); err == nil {
			hold()
			return none, errUpdateRuns
		}
		// It cannot go back. Try to be of use as it is.
		r.Phase, r.Starts = agent.UpdateTrial, 1
	}
	return updateStart{trial: r, service: r.RestoreService, hold: hold}, r.Save(in.dir)
}

// accepted waits for the word of the installer after the program has shown that
// it works. Until then nothing may change on disk.
func (in installer) accepted(ctx context.Context, r *agent.UpdateRecord) error {
	if err := (agent.UpdateHealth{Nonce: r.Nonce, PID: os.Getpid(), OK: true}).Save(in.dir); err != nil {
		return err
	}
	patience := time.Now().Add(in.healthWait + 15*time.Second)
	for {
		now, err := agent.ReadUpdateRecord(in.dir)
		if err != nil || now == nil || now.Nonce != r.Nonce || now.Phase == agent.UpdateSwapping || now.Phase == agent.UpdateUndone {
			return errUpdateRuns // The installer goes back.
		}
		if now.Phase == agent.UpdateStarted && (!in.alive(now.InstallerPID) || time.Now().After(patience)) {
			now.Phase = agent.UpdateTrial
			if err := now.Save(in.dir); err != nil {
				return err
			}
		}
		if now.Phase == agent.UpdateTrial {
			*r = *now
			_ = agent.ClearUpdateHealth(in.dir)
			r.Starts++
			r.HostPID = os.Getpid()
			return r.Save(in.dir)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// welcome notes a successful update for the person and the server.
func (in installer) welcome(r agent.UpdateRecord) {
	n := agent.ReadUpdateNotes(in.dir)
	if l := n.Last; l != nil && l.Result == "updated" && l.Build == r.Build {
		return
	}
	n.Last, n.Wanted, n.Since = outcome(r, "updated", ""), 0, time.Time{}
	_ = n.Save(in.dir)
}

// settle ends the trial: the new program has worked, the old one can go.
func (in installer) settle(nonce string) error {
	r, err := agent.ReadUpdateRecord(in.dir)
	if err != nil || r == nil || r.Nonce != nonce || r.Phase != agent.UpdateTrial {
		return err
	}
	if err := agent.ClearUpdateRecord(in.dir); err != nil {
		return err
	}
	agent.RemoveOldStages(r.App)
	in.log("%s has settled", r.Version)
	return nil
}

// leave notes that a program on trial ended in order.
func (in installer) leave(nonce string) {
	if r, err := agent.ReadUpdateRecord(in.dir); err == nil && r != nil && r.Nonce == nonce && r.Phase == agent.UpdateTrial && r.Starts > 0 {
		r.Starts = 0
		_ = r.Save(in.dir)
	}
}

// startInstaller runs this program once more, independent of this process.
func startInstaller() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, finishArg)
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// handleInstaller answers the calls of this program that open no window.
func handleInstaller() bool {
	agent.Build = AppBuild
	if agent.AnswerSelfCheck(os.Args) || platformCall(os.Args) || drillCall(os.Args) {
		return true
	}
	if len(os.Args) != 2 || os.Args[1] != finishArg {
		return false
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		os.Exit(1)
	}
	in := newInstaller(filepath.Join(cfg, agent.DataFolder))
	if err := in.finish(detectAppPath()); err != nil {
		in.log("installer: %v", err)
		os.Exit(1)
	}
	return true
}
