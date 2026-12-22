package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
	"golang.org/x/sys/unix"
)

var errRestoreRegistration = errors.New("更新后未能恢复系统后台，请在设置中重新开启")

func restoreNotice(dir string) string { return filepath.Join(dir, "background-registration-failed") }

const finishArg = "--finish-accts-update"

var errHandoff = errors.New("无法确认更新交接，已暂停更新，请重新打开 Oliver ACCTS")

func (h *macHost) applyUpdate(ctx context.Context) (any, error) {
	if h.rt.AppPath == "" || h.client.hello.PID <= 0 || h.client.hello.HostMode == "session" && !h.ownsSession() {
		return nil, errHandoff
	}
	raw, err := withRuntimeParams(nil, h.rt)
	if err != nil {
		return nil, err
	}
	result, err := h.callClient(ctx, "apply_update", raw)
	if err != nil {
		return nil, err
	}
	r, err := agent.ReadUpdateRecord(h.dir)
	if err != nil || r == nil || r.HostPID != os.Getpid() || r.HelperPID != h.client.hello.PID || r.App != h.rt.AppPath || r.Phase != "prepared" {
		return nil, errHandoff
	}
	b, _ := json.Marshal(result)
	var reply applyUpdateResult
	if json.Unmarshal(b, &reply) != nil || !reply.OK {
		return nil, errHandoff
	}
	if status := h.service.status(); status != "enabled" && status != "notRegistered" {
		_ = agent.ClearUpdateRecord(h.dir)
		return nil, errHandoff
	}
	r.RestoreService = h.service.status() == "enabled" && h.client.hello.HostMode == "background" && h.Snapshot().Lifecycle.Intent == "auto"
	if err := r.Save(h.dir); err != nil {
		return nil, errHandoff
	}
	if h.service.status() == "enabled" {
		if err := h.service.unregister(); err != nil {
			_ = agent.ClearUpdateRecord(h.dir)
			return nil, err
		}
	}
	if h.service.status() != "notRegistered" {
		return nil, errHandoff
	}
	h.detach()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if h.waitChild(ctx) != nil || waitExit(ctx, r.HelperPID) != nil {
		return nil, errHandoff
	}
	unlock, err := agent.AcquireStateLock(h.dir)
	if err != nil {
		return nil, errHandoff
	}
	defer unlock()
	r.Phase = "ready"
	if err := r.Save(h.dir); err != nil {
		return nil, errHandoff
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, errHandoff
	}
	cmd := exec.Command(exe, finishArg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() != nil {
		return nil, errHandoff
	}
	_ = cmd.Process.Release()
	reply.Relaunching = true
	return reply, nil
}
func waitExit(ctx context.Context, pid int) error {
	if pid <= 0 {
		return errHandoff
	}
	for !errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
		select {
		case <-ctx.Done():
			return errHandoff
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}
func installedInode(path string) uint64 {
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return 0
	}
	return st.Ino
}

// openApp relaunches the app after an update handoff or rollback. The new
// process starts in the menu bar without popping the main panel.
func openApp(app string) error {
	return exec.Command("/usr/bin/open", "-n", app, "--args", silentLaunchArg).Run()
}

// This process has its own session. It never sends a termination signal.
// Keep the lock through the exchange and launch, so even a racing UI must
// wait for the commit decision before it can start a writer.
type installer struct {
	serviceManager
	verify func(context.Context, string, string, string) error
	launch func(string) error
}

func (in installer) finish(dir, app string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := agent.ReadUpdateRecord(dir)
	if err != nil || r == nil || r.App != app || r.Phase != "ready" || waitExit(ctx, r.HostPID) != nil || waitExit(ctx, r.HelperPID) != nil {
		return errHandoff
	}
	return in.finishReady(ctx, dir, *r)
}

func (in installer) finishReady(ctx context.Context, dir string, expected agent.UpdateRecord) error {
	unlock, err := agent.AcquireStateLock(dir)
	if err != nil {
		return errHandoff
	}
	defer unlock()
	// A concurrently launched UI may have retired the journal while we
	// waited for the old processes. Never revive a cancelled transaction.
	r, err := agent.ReadUpdateRecord(dir)
	if err != nil || r == nil || *r != expected || r.Phase != "ready" {
		return errHandoff
	}
	app := r.App
	if in.status() != "notRegistered" || in.verify(ctx, app, r.Stage, dir) != nil || in.status() != "notRegistered" {
		_ = in.launch(app)
		return errHandoff
	}
	r.Phase = "swapping"
	r.OriginalInode = installedInode(app)
	if r.OriginalInode == 0 || r.Save(dir) != nil || unix.RenamexNp(app, r.Stage, unix.RENAME_SWAP) != nil {
		_ = in.launch(app)
		return errHandoff
	}
	if err := in.launch(app); err != nil {
		if unix.RenamexNp(app, r.Stage, unix.RENAME_SWAP) == nil {
			_ = in.launch(app)
		}
		return errHandoff
	}
	r.Phase = "committed"
	return r.Save(dir)
}

// Resolve an interrupted update before starting an inspector, session or
// service. A committed update can never roll back credential state.
func recoverUpdate(dir, app string, service serviceManager) error {
	r, err := agent.ReadUpdateRecord(dir)
	if err != nil || r == nil {
		return err
	}
	if r.App != app {
		return errHandoff
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if waitExit(ctx, r.HostPID) != nil {
		return errHandoff
	}
	if r.Phase == "prepared" && service.status() == "enabled" && unix.Kill(r.HelperPID, 0) == nil {
		// The UI died before unregister. The original helper still owns the
		// lock and will resume on the next hello after this cancellation.
		return agent.ClearUpdateRecord(dir)
	}
	if waitExit(ctx, r.HelperPID) != nil {
		return errHandoff
	}
	var unlock func()
	for {
		unlock, err = agent.AcquireStateLock(dir)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return errHandoff
		case <-time.After(100 * time.Millisecond):
		}
	}
	previous := r
	r, err = agent.ReadUpdateRecord(dir)
	if err != nil || r == nil || r.App != app || r.HelperPID != previous.HelperPID || r.HostPID != previous.HostPID {
		unlock()
		return errHandoff
	}
	if r.Phase == "swapping" && installedInode(app) != r.OriginalInode {
		defer unlock()
		if r.OriginalInode == 0 || installedInode(r.Stage) != r.OriginalInode || agent.VerifyReplacement(ctx, app, r.Stage, dir) != nil || unix.RenamexNp(app, r.Stage, unix.RENAME_SWAP) != nil {
			return errHandoff
		}
		_ = openApp(app)
		return errHandoff
	}
	if r.Phase == "committed" && r.OriginalInode == installedInode(r.Stage) && r.OriginalInode != 0 {
		_ = os.RemoveAll(r.Stage)
	}
	err = agent.ClearUpdateRecord(dir)
	unlock()
	if err != nil {
		return err
	}
	if r.RestoreService && service.status() == "notRegistered" {
		// Consume the authorization once. Never retry after withdrawal or failure.
		if err := service.register(); err != nil {
			// The notice conveys no authorization to start another service.
			_ = os.Mkdir(restoreNotice(dir), 0700)
			return errRestoreRegistration
		}
	}
	return nil
}

func handleInstaller() bool {
	if len(os.Args) == 2 && os.Args[1] == "--notify-accts-intervention" {
		notifyIntervention()
		return true
	}
	if len(os.Args) != 2 || os.Args[1] != finishArg {
		return false
	}
	cfg, err := os.UserConfigDir()
	in := installer{systemService{}, agent.VerifyReplacement, openApp}
	if err != nil || in.finish(filepath.Join(cfg, "oliver-accts"), detectAppPath()) != nil {
		os.Exit(1)
	}
	return true
}
