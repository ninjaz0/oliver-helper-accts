package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// egressNoticeFile marks a user who has been told what exit address
// observation does. The login window tells everyone who signs in. Those who
// were signed in when this version arrived see a notice once.
const egressNoticeFile = "egress-notice"

func (b *Bridge) desktopState() desktopState {
	s := b.host.desktopState()
	if dir := b.fallback.Dir; dir != "" {
		_, err := os.Stat(filepath.Join(dir, egressNoticeFile))
		s.EgressNotice = os.IsNotExist(err)
	}
	snap := b.snapshot()
	s.serverTarget = loginTarget(snap)
	b.mu.Lock()
	s.ThemeSessionOnly = b.sessionTheme != ""
	b.mu.Unlock()
	s.PreferencesReason = snap.View.Lifecycle.ReadOnlyText
	if !s.Background.Connected && (s.Background.SystemStatus == "requiresApproval" || s.Background.SystemStatus == "enabled") {
		s.PreferencesReason = "请先批准并连接系统后台"
	}
	s.PreferencesWritable = !snap.View.Lifecycle.ReadOnly && s.PreferencesReason == ""
	return s
}

func (b *Bridge) ackEgressNotice() {
	if dir := b.fallback.Dir; dir != "" {
		// Without the file the notice comes back, which is all that happens.
		// Before the first login the directory may not exist yet.
		_ = os.MkdirAll(dir, 0o700)
		_ = os.WriteFile(filepath.Join(dir, egressNoticeFile), nil, 0o600)
	}
}

// egressHelperRetry is the wait after a helper that ended by itself.
const egressHelperRetry = time.Minute

// egressHelper runs "accts-agent observe-egress" for a shell without a Core of
// its own, see docs/egress-ip. The zero value is ready for use, by one
// goroutine at a time.
type egressHelper struct {
	hold  io.Closer     // the helper lives until this closes, at the latest when this process ends
	done  chan struct{} // nil = not running
	tail  *helperTail
	retry time.Time
}

// follow starts or stops the helper. It does not wait for either, so it has to
// be called regularly.
func (e *egressHelper) follow(want bool, helper, dir string, now time.Time) {
	if e.done != nil {
		select {
		case <-e.done:
			e.done = nil
			if !e.tail.expected.Load() {
				e.retry = now.Add(egressHelperRetry)
			}
		default:
			if !want && !e.tail.expected.Swap(true) {
				_ = e.hold.Close()
			}
			return
		}
	}
	if !want || now.Before(e.retry) {
		return
	}
	tail, done := &helperTail{}, make(chan struct{})
	cmd := exec.Command(helper, "observe-egress", "-state-dir", dir)
	cmd.Stderr = tail
	hold, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		e.retry = now.Add(egressHelperRetry)
		return
	}
	e.hold, e.done, e.tail = hold, done, tail
	go func() {
		defer close(done)
		if err := cmd.Wait(); err != nil && cmd.ProcessState != nil {
			tail.exited(dir, cmd.ProcessState.Pid(), cmd.ProcessState.ExitCode())
		}
	}()
}

// wait gives a helper that was told to stop the time to say goodbye.
func (e *egressHelper) wait(ctx context.Context) {
	if e.done == nil {
		return
	}
	select {
	case <-e.done:
	case <-ctx.Done():
	}
}
