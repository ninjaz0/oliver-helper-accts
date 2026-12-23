package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// The program that was installed before is the installer: it is known to work on
// this computer. It runs a second time without a window, exchanges the two
// programs, starts the new one and brings itself back if that does not come up.
// The same installer runs if the new program gives up later.
//
// One rename exchanges the programs, so there is always a complete one
// installed. Which one that is and the phase of the record say all there is to
// know, whatever has interrupted an update: see docs/auto-update/states.md. The
// tests cut the power at every step of that table.

const (
	finishArg = "--finish-accts-update"
	// releaseArg has the installed program end the background service, which only
	// it can. The installer runs from another place.
	releaseArg = "--release-accts-service"

	coreStopTimeout   = 5 * time.Second  // of the shell for a Core in its own process
	updateHandOver    = time.Minute      // for a helper to end, which may take a login back first
	updateExitWait    = 45 * time.Second // for the old processes to end, longer than coreStopTimeout
	updateReleaseWait = 45 * time.Second // for the background service to end, which may take a login back first
	updateHealthWait  = 75 * time.Second // for the window of the new program, virus scanners take their time
	updateCoreWait    = 2 * time.Minute  // for its Core after that, macOS may need three attempts for the service
	updateLongest     = 8 * time.Minute  // from the first record to the last word of the installer
	updateNoShow      = 20 * time.Second // for a new program to appear, where the system does not name its process
	updateAskWait     = 5 * time.Second  // for the last word of the server, the hosted login waits
	updateSettleTime  = 3 * time.Minute  // of work before the old program is deleted
	updateMaxStarts   = 3                // of a new program that ends without order
	updateMaxUndos    = 3                // attempts to go back
)

var (
	errHandoff = errors.New("无法确认更新交接，已暂停更新，请重新打开 Oliver ACCTS")
	// errUpdateRuns tells a program that was opened in the middle of an update to
	// leave. The installer opens the right one.
	errUpdateRuns = errors.New("正在更新，完成后会自动打开")
)

// installOps is what differs between the systems, and what tests replace.
type installOps struct {
	// keep makes sure that the old program will still be there after the exchange
	// and says where. install and restore are one rename each.
	keep    func(app, stage string) (string, error)
	install func(app, stage string) error
	restore func(app, kept string) error
	launch  func(app string, reopen bool) (pid int, err error)
	find    func(app string) []int // processes of the application, nil if launch names them
	alive   func(pid int) bool
	end     func(pid int, app string)
	release func(app string) error        // ends the background service
	wanted  func(build int) (bool, error) // asks the server
	begin   func(program string) error    // runs a program as the installer
	hold    func(dir string) (release func(), err error)
	step    func(what string, do func() error) error // everything that lasts, tests interrupt it
}

type installer struct {
	dir string
	installOps
	exitWait, healthWait, coreWait, noShow, releaseWait time.Duration

	grace time.Duration // for an installer to begin or to end
	poll  time.Duration
}

func newInstaller(dir string) installer {
	in := installer{dir: dir, installOps: systemInstall, exitWait: updateExitWait, healthWait: updateHealthWait, coreWait: updateCoreWait, noShow: updateNoShow, releaseWait: updateReleaseWait, grace: 3 * time.Second, poll: 50 * time.Millisecond}
	in.hold = agent.HoldTrial
	in.wanted = func(build int) (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), updateAskWait)
		defer cancel()
		return agent.StillWanted(ctx, dir, build)
	}
	in.step = drillStep(dir, func(_ string, do func() error) error { return do() })
	return in
}

func (in installer) wait(limit time.Duration, ok func() bool) bool {
	for until := time.Now().Add(limit); ; time.Sleep(in.poll) {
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

func (in installer) save(r *agent.UpdateRecord) error {
	return in.step("save "+r.Phase, func() error { return r.Save(in.dir) })
}

func (in installer) clear() error {
	return in.step("clear", func() error { return agent.ClearUpdateRecord(in.dir) })
}

func (in installer) note(n agent.UpdateNotes) error {
	return in.step("note", func() error { return n.Save(in.dir) })
}

// programIn is the executable of an application, which is a folder on macOS.
func programIn(app string) string {
	if fi, err := os.Stat(app); err == nil && fi.IsDir() {
		return filepath.Join(app, "Contents", "MacOS", "OliverACCTS")
	}
	return app
}

// start runs the old program as the installer of the update on record.
func (in installer) start() error {
	// An installer that cannot take its lock would end at once. That has to come
	// out before the working program leaves.
	release, err := agent.HoldInstaller(in.dir)
	if err != nil {
		return err
	}
	defer release()
	r, err := agent.ReadUpdateRecord(in.dir)
	if err != nil || r == nil {
		return errHandoff
	}
	return in.call(r, release)
}

// call starts the installer. The caller holds the lock that release gives to it.
func (in installer) call(r *agent.UpdateRecord, release func()) error {
	from := r.Kept
	if r.Phase != agent.UpdateUndo && r.Kept == r.Stage {
		from = r.App // the old program gets there only with the exchange
	}
	// It has waited there for some time. Nothing runs that nobody has checked.
	if is, err := agent.Fingerprint(from); err != nil || is != r.Original {
		return errors.Join(errors.New("保留的旧版本已损坏"), err)
	}
	return in.step("begin", func() error {
		release()
		program := programIn(from)
		if in.begin != nil {
			return in.begin(program)
		}
		return in.beginInstaller(program, r)
	})
}

// finish is the whole work of the installer. build is the one of this program.
func (in installer) finish(build int) error {
	// A second installer must not claim or clear a ready record while the
	// first waits for the new program, which needs the state lock itself.
	release, err := agent.HoldInstaller(in.dir)
	if err != nil {
		return err
	}
	defer release()
	r, err := agent.ReadUpdateRecord(in.dir)
	if err != nil || r == nil || r.FromBuild != build || r.Phase != agent.UpdateReady && r.Phase != agent.UpdateUndo {
		return errHandoff
	}
	r.InstallerPID = os.Getpid()
	err = in.save(r)
	gone := in.wait(in.exitWait, func() bool { return !in.alive(r.HostPID) && !in.alive(r.HelperPID) })
	if r.Phase == agent.UpdateUndo {
		return in.undo(r, r.HostPID, r.Reason)
	}
	in.log("installing %s over %s", r.Version, r.FromVersion)
	if !gone {
		// Whoever still runs notices that the record is gone and goes on.
		return in.failed(*r, "旧版本没有按时退出")
	}
	if err != nil {
		return errors.Join(in.failed(*r, "无法保存更新进度"), in.open(r.App, r.Reopen))
	}
	reason, err := in.replace(r)
	switch {
	case errors.Is(err, errHeldBack):
		// That is no failure. The old program asks what it has to run now.
		in.log("%s is not wanted any more", r.Version)
		return errors.Join(in.clear(), in.open(r.App, r.Reopen))
	case errors.Is(err, errNoAnswer):
		in.log("cannot ask the server: %v", err)
		return errors.Join(in.gaveUp(*r, reason, false), in.open(r.App, r.Reopen))
	case err != nil && reason == "":
		return err
	case err != nil:
		in.log("cannot replace: %v", err)
		return errors.Join(in.failed(*r, reason), in.open(r.App, r.Reopen))
	}
	return in.watch(r)
}

var (
	errHeldBack = errors.New("推送已暂停或更换")
	errNoAnswer = errors.New("问不到更新服务器")
)

// replace exchanges the two programs. Nothing has changed if it fails. Without a
// reason, somebody else has taken over.
func (in installer) replace(r *agent.UpdateRecord) (reason string, err error) {
	unlock, err := in.lock(10 * time.Second)
	if err != nil {
		return "本机数据仍被占用", err
	}
	defer unlock()
	// Somebody may have opened the old program again and withdrawn the update.
	now, err := agent.ReadUpdateRecord(in.dir)
	if err != nil {
		return "无法读取更新进度", err
	}
	if now == nil || now.Nonce != r.Nonce || now.Phase != r.Phase || now.InstallerPID != r.InstallerPID {
		return "", errHandoff
	}
	// It has been some time since both were looked at.
	if is, err := agent.Fingerprint(r.App); err != nil || is != r.Original {
		return "已安装的程序在更新前发生了变化", errors.Join(errHandoff, err)
	}
	if is, err := agent.Fingerprint(r.Stage); err != nil || is != r.Next {
		agent.RemoveOldStages(r.App)
		return "下载的文件在安装前发生了变化", errors.Join(errHandoff, err)
	}
	if r.Kept != r.Stage {
		if is, err := agent.Fingerprint(r.Kept); err != nil || is != r.Original {
			return "已安装的程序没有备份好", errors.Join(errHandoff, err)
		}
	}
	// The push may have been held since the old program asked, or the computer has
	// slept. After this answer there is only the exchange. Who does not know
	// whether it is still wanted does not install it.
	yes := false
	if err := in.step("ask", func() (err error) { yes, err = in.wanted(r.Build); return err }); err != nil {
		return "安装前无法确认更新", errors.Join(errNoAnswer, err)
	}
	if !yes {
		return "", errHeldBack
	}
	_ = agent.ClearUpdateHealth(in.dir)
	return "系统不允许替换程序", in.step("install", func() error { return in.install(r.App, r.Stage) })
}

// watch starts the new program and waits until it works.
func (in installer) watch(r *agent.UpdateRecord) error {
	var before []int
	if in.find != nil {
		before = in.find(r.App)
	}
	pid := 0
	if err := in.step("launch", func() (err error) { pid, err = in.launch(r.App, r.Reopen); return err }); err != nil {
		in.log("launch failed: %v", err)
		r.Again = true
		return in.undo(r, 0, "系统无法打开新版本")
	}
	launched, looked := time.Now(), time.Time{}
	reason, ok := "新版本没有按时启动完成", false
	deadline, shown := launched.Add(in.healthWait), false
	for ; !ok && time.Now().Before(deadline); time.Sleep(in.poll) {
		h, found := agent.ReadUpdateHealth(in.dir, r.Nonce)
		if found {
			pid = h.PID
		}
		if found && h.OK {
			ok = true
			break
		}
		if found && h.Failed != "" {
			reason = "新版本的后台无法启动：" + h.Failed
			break
		}
		if found && h.Shown && !shown {
			shown, deadline, reason = true, time.Now().Add(in.coreWait), "新版本的后台没有按时启动"
		}
		// This process was started from the same place. Unless it is found there,
		// not to find another one means nothing.
		if pid == 0 && slices.Contains(before, os.Getpid()) && time.Since(looked) > 300*time.Millisecond {
			looked = time.Now()
			for _, p := range in.find(r.App) {
				if !slices.Contains(before, p) {
					pid = p
				}
			}
			if pid == 0 && time.Since(launched) > in.noShow {
				reason = "新版本启动后意外退出"
				break
			}
		}
		if pid > 0 && !in.alive(pid) {
			reason = "新版本启动后意外退出"
			break
		}
	}
	if !ok {
		// After a long sleep of the computer the new program does not wait for this
		// one any more. It is on trial and counts its own crashes.
		if now, err := agent.ReadUpdateRecord(in.dir); err == nil && now != nil && now.Nonce == r.Nonce && now.Phase == agent.UpdateTrial {
			in.log("%s goes on by itself", r.Version)
			return nil
		}
		return in.undo(r, pid, reason)
	}
	r.Phase = agent.UpdateTrial
	if err := in.save(r); err != nil {
		// The new program finds that nobody watches it any more, and does it.
		in.log("cannot write down that it works: %v", err)
	}
	in.log("%s works", r.Version)
	return nil
}

// undo puts the old program back and opens it. Only the program goes back, never
// the state: old credentials would not work any more. It goes on without the
// record if that cannot be written: which program is installed says enough.
func (in installer) undo(r *agent.UpdateRecord, pid int, reason string) error {
	in.log("going back to %s: %s", r.FromVersion, reason)
	if r.Phase != agent.UpdateUndo {
		r.Phase, r.Reason = agent.UpdateUndo, reason
		r.Undos++
	}
	r.InstallerPID, r.At = os.Getpid(), time.Now()
	saved := in.save(r)
	if saved != nil {
		in.log("cannot write down to go back: %v", saved)
	}
	if pid > 0 && in.alive(pid) {
		in.end(pid, r.App)
	}
	if err := in.putBack(r, saved == nil); errors.Is(err, errOvertaken) {
		return err
	} else if err != nil {
		// The new program is asked to try again, see recoverUpdate.
		in.log("cannot go back: %v", err)
		return errors.Join(err, in.open(r.App, r.Reopen))
	}
	if saved != nil {
		_ = in.clear() // It still says that this program works. A file can go even if the disk is full.
	}
	return in.open(r.App, r.Reopen)
}

// errOvertaken: another installer does the same, or has done it already.
var errOvertaken = errors.New("另一个更新程序正在处理")

// putBack exchanges the programs once more. recorded says that the record on
// disk is the one of this installer.
func (in installer) putBack(r *agent.UpdateRecord, recorded bool) error {
	back := func() bool { is, err := agent.Fingerprint(r.App); return err == nil && is == r.Original }
	if back() {
		return nil
	}
	if in.release != nil {
		if err := in.step("release", func() error { return in.release(r.App) }); err != nil {
			in.log("the background service: %v", err)
		}
	}
	unlock, err := in.lock(in.releaseWait)
	if err != nil {
		return err
	}
	defer unlock()
	// Two starts of the new program may each have called an installer. Only the
	// last one that wrote its name goes on, and to exchange twice would bring the
	// new program back.
	if recorded {
		now, err := agent.ReadUpdateRecord(in.dir)
		if err != nil {
			return err
		}
		if now == nil || now.Nonce != r.Nonce || now.Phase != r.Phase || now.InstallerPID != r.InstallerPID {
			return errOvertaken
		}
	}
	if back() {
		return nil
	}
	if is, err := agent.Fingerprint(r.Kept); err != nil || is != r.Original {
		// Whatever that is, nobody has checked it.
		return errors.Join(errors.New("保留的旧版本已损坏"), err, in.stay(r))
	}
	return in.step("restore", func() error { return in.restore(r.App, r.Kept) })
}

// stay ends an update that can neither go on nor back. The new program goes on
// as it is, and follows the server to the next release.
func (in installer) stay(r *agent.UpdateRecord) error {
	n, err := agent.LoadUpdateNotes(in.dir)
	if err != nil {
		return errors.Join(err, in.clear())
	}
	n.Last = outcome(*r, "failed", r.Reason+"，且无法换回旧版本")
	return errors.Join(in.note(n), in.clear())
}

// open starts the application for the person. If the system does not do it, this
// program does.
func (in installer) open(app string, reopen bool) error {
	return in.step("open", func() error {
		_, err := in.launch(app, reopen)
		if in.find == nil {
			return err
		}
		if in.wait(in.noShow/4, func() bool {
			return slices.ContainsFunc(in.find(app), func(p int) bool { return p != os.Getpid() })
		}) {
			return nil
		}
		cmd := exec.Command(programIn(app))
		if !reopen {
			cmd.Args = append(cmd.Args, silentLaunchArg)
		}
		detachProcess(cmd)
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	})
}

// failed gives an update up that has changed nothing, for a reason that lies on
// this computer.
func (in installer) failed(r agent.UpdateRecord, reason string) error {
	return in.gaveUp(r, reason, true)
}

func (in installer) gaveUp(r agent.UpdateRecord, reason string, here bool) error {
	in.log("update failed: %s", reason)
	n, err := agent.LoadUpdateNotes(in.dir)
	if err != nil {
		return errors.Join(err, in.clear())
	}
	n.Last = outcome(r, "failed", reason)
	n.Last.Here = here
	n.Fails++
	return errors.Join(errors.New(reason), in.note(n), in.clear())
}

func outcome(r agent.UpdateRecord, result, reason string) *agent.UpdateOutcome {
	return &agent.UpdateOutcome{Result: result, From: r.FromBuild, Build: r.Build, Version: r.Version, Old: r.FromVersion, Reason: reason, At: time.Now().UTC()}
}

// updateStart is what recoverUpdate found out about the program that starts.
type updateStart struct {
	trial  *agent.UpdateRecord // this is a new program on trial
	report *agent.UpdateRecord // the installer waits for a sign of life
	hold   func()              // releases agent.HoldTrial, for tests. To keep it is what matters.
}

// recoverUpdate runs at the start of every program, before it opens anything. It
// finishes or undoes what an update left, whatever has interrupted it. Every
// line of the table in docs/auto-update/states.md is one case below.
func (in installer) recoverUpdate(app string, build int) (updateStart, error) {
	var none updateStart
	r, err := agent.ReadUpdateRecord(in.dir)
	if err != nil {
		// Nobody can tell what it said. The program that runs does work.
		in.log("dropping an unreadable update record")
		return none, in.clear()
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
		return none, in.clear()
	}
	fresh := build == r.Build
	if !fresh && build != r.FromBuild {
		in.log("another version was installed by hand")
		return none, in.clear()
	}
	if !fresh && (r.Phase == agent.UpdatePrepared || r.Phase == agent.UpdateReady) {
		// An installer may be about to start, or in the middle of its work.
		in.wait(in.grace, func() bool {
			now, err := agent.ReadUpdateRecord(in.dir)
			if err != nil || now == nil {
				r = nil
				return true
			}
			r = now
			return in.busy(r, r.InstallerPID) || in.busy(r, r.HostPID)
		})
		if r == nil {
			return none, nil
		}
	}
	switch {
	case !fresh && r.Phase == agent.UpdateUndo:
		return none, in.recordUndo(r)
	case !fresh && r.Phase == agent.UpdateTrial:
		in.log("the old version was installed again by hand")
		return none, in.clear()
	case !fresh:
		if in.busy(r, r.HostPID) {
			return none, errUpdateRuns
		}
		if in.busy(r, r.InstallerPID) {
			// The installer may be opening us after a failed clear. If it
			// actually replaced us while we waited, leave its journal alone.
			if !in.wait(in.grace, func() bool { return !in.busy(r, r.InstallerPID) }) {
				return none, errUpdateRuns
			}
			now, err := agent.ReadUpdateRecord(in.dir)
			if err != nil || now == nil {
				return none, err
			}
			if now.Nonce != r.Nonce || now.Phase != r.Phase || now.InstallerPID != r.InstallerPID {
				return none, errUpdateRuns
			}
			if is, err := agent.Fingerprint(app); err != nil || is != r.Original {
				return none, errUpdateRuns
			}
		}
		in.log("the update to %s was interrupted before it began", r.Version)
		return none, in.clear()
	case r.Phase == agent.UpdatePrepared:
		in.log("the new version was installed by hand")
		return none, in.clear()
	case r.Phase == agent.UpdateUndo:
		// An installer that has failed opens this program and ends.
		if !in.wait(in.grace, func() bool { return !in.busy(r, r.InstallerPID) && !in.busy(r, r.HostPID) }) {
			return none, errUpdateRuns
		}
		if r.Undos >= updateMaxUndos {
			in.log("%s cannot be replaced, it goes on as it is", r.Version)
			return none, in.stay(r)
		}
		if in.goBack(r, r.Reason) == nil {
			return none, errUpdateRuns
		}
		return none, in.stay(r)
	}
	hold, err := in.hold(in.dir)
	if err != nil {
		// It runs already, somebody has clicked on it once more. This process is
		// about to pass that on and leave, which is no crash.
		return none, nil
	}
	if r.Phase == agent.UpdateReady && in.busy(r, r.InstallerPID) {
		if err := (agent.UpdateHealth{Nonce: r.Nonce, PID: os.Getpid()}).Save(in.dir); err != nil {
			hold()
			return none, err
		}
		return updateStart{trial: r, report: r, hold: hold}, nil
	}
	// The new program, and no installer watches any more.
	r.Phase, r.HostPID = agent.UpdateTrial, os.Getpid()
	r.Starts++
	if r.Starts > updateMaxStarts {
		in.log("%s has ended %d times without order", r.Version, r.Starts-1)
		if in.goBack(r, "新版本多次意外退出") == nil {
			hold()
			return none, errUpdateRuns
		}
		// It cannot go back. Try to be of use as it is.
		r.Phase, r.Starts = agent.UpdateTrial, 1
	}
	return updateStart{trial: r, hold: hold}, in.save(r)
}

// recordUndo keeps the journal until the refusal is durable.
func (in installer) recordUndo(r *agent.UpdateRecord) error {
	n, err := agent.LoadUpdateNotes(in.dir)
	if err != nil {
		return err
	}
	if r.Again {
		n.Last = outcome(*r, "failed", r.Reason)
		n.Last.Here = true
		n.Fails++
	} else {
		if !n.Refuses(r.Build) {
			n.Refused = append(n.Refused, r.Build)
		}
		n.Last = outcome(*r, "undone", r.Reason)
	}
	if err := in.note(n); err != nil {
		return err
	}
	agent.RemoveOldStages(r.App) // nobody tries that one again
	return in.clear()
}

// goBack has the old program replace this one once it has ended.
func (in installer) goBack(r *agent.UpdateRecord, reason string) error {
	release, err := agent.HoldInstaller(in.dir)
	if errors.Is(err, agent.ErrInstallerRuns) {
		return nil // Another start of this program has called one, which must keep its record.
	}
	if err != nil {
		in.log("cannot go back: %v", err)
		return err
	}
	defer release()
	r.Phase, r.Reason, r.At = agent.UpdateUndo, reason, time.Now()
	r.HostPID, r.HelperPID, r.InstallerPID = os.Getpid(), os.Getpid(), 0
	r.Undos++
	if err = in.save(r); err == nil {
		err = in.call(r, release)
	}
	if err != nil {
		in.log("cannot go back: %v", err)
	}
	return err
}

// tell reports to the installer how far this new program has come.
func (in installer) tell(r *agent.UpdateRecord, h agent.UpdateHealth) error {
	h.Nonce, h.PID = r.Nonce, os.Getpid()
	return h.Save(in.dir)
}

// accepted waits for the word of the installer after the program has shown that
// it works.
func (in installer) accepted(ctx context.Context, r *agent.UpdateRecord) error {
	patience := time.Now().Add(15 * time.Second)
	for {
		now, err := agent.ReadUpdateRecord(in.dir)
		if err != nil {
			// Not to be able to read it says nothing. An installer that goes back
			// ends this program itself.
			if time.Now().After(patience) && !in.busy(r, r.InstallerPID) {
				in.log("cannot read what the installer says: %v", err)
				return nil
			}
			now = &agent.UpdateRecord{Nonce: r.Nonce}
		}
		if now == nil || now.Nonce != r.Nonce || now.Phase == agent.UpdateUndo {
			return errUpdateRuns // The installer goes back.
		}
		// A slow installer still needs the health report to decide.
		if now.Phase == agent.UpdateReady && !in.busy(now, now.InstallerPID) {
			now.Phase = agent.UpdateTrial
		}
		if now.Phase == agent.UpdateTrial {
			*r = *now
			_ = agent.ClearUpdateHealth(in.dir)
			r.Starts++
			r.HostPID = os.Getpid()
			if err := in.save(r); err != nil {
				in.log("cannot count this start: %v", err)
			}
			return nil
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
	n, err := agent.LoadUpdateNotes(in.dir)
	if err != nil {
		return
	}
	if l := n.Last; l != nil && l.Result == "updated" && l.Build == r.Build {
		return
	}
	n.Last, n.Wanted, n.Since, n.Fails = outcome(r, "updated", ""), 0, time.Time{}, 0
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

// beginInstaller runs a program as the installer, independent of this process.
func (in installer) beginInstaller(program string, r *agent.UpdateRecord) error {
	cmd := exec.Command(program, finishArg)
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	if r.Phase == agent.UpdateUndo {
		return cmd.Process.Release() // Going back must work even on a full disk.
	}
	// A successful Start says nothing about the child's first read. Keep
	// the old shell alive until this installer has taken this handoff.
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	claimed := false
	if !in.wait(10*time.Second, func() bool {
		select {
		case <-done:
			return true
		default:
		}
		now, err := agent.ReadUpdateRecord(in.dir)
		claimed = err == nil && now != nil && now.Nonce == r.Nonce && now.Phase == agent.UpdateReady && now.InstallerPID == cmd.Process.Pid
		return claimed
	}) {
		// Only our own child, still waiting for this process to exit.
		_ = cmd.Process.Kill()
	}
	if !claimed {
		return errHandoff
	}
	return nil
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
	build, _ := strconv.Atoi(AppBuild)
	if err := in.finish(build); err != nil {
		in.log("installer: %v", err)
		os.Exit(1)
	}
	return true
}
