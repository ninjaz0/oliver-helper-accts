package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/agent"
)

// egressNoticeFile lists the users of this computer who have been told what exit
// address observation does. Each of them sees a notice once, as soon as the
// server observes.
const egressNoticeFile = "egress-notice"

func (b *Bridge) desktopState() desktopState {
	s := b.host.desktopState()
	snap := b.snapshot()
	if dir, user := b.fallback.Dir, egressUser(snap); dir != "" && user != "" {
		told := toldAboutEgress(dir, user)
		s.EgressNotice = !told && agent.EgressObserved(dir, snap.Config.ServerURL)
	}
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

// egressUser stands for the signed-in user without naming them.
func egressUser(s agent.LocalSnapshot) string {
	who := cmp.Or(s.Config.TenantID, s.Config.DeviceID)
	if who == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s.Config.ServerURL + "\n" + who))
	return hex.EncodeToString(sum[:8])
}

// toldAboutEgress reports whether user has read the notice. Up to 0.6 the file
// was empty and the login window told everyone who signed in. That counts for
// whoever is signed in now, not for those who come later.
func toldAboutEgress(dir, user string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, egressNoticeFile))
	if err != nil {
		return false
	}
	if len(raw) == 0 {
		rememberEgressUser(dir, user)
		return true
	}
	return slices.Contains(strings.Fields(string(raw)), user)
}

// Without the file the notice comes back, which is all that happens.
func rememberEgressUser(dir, user string) {
	f, err := os.OpenFile(filepath.Join(dir, egressNoticeFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(user + "\n")
}

func (b *Bridge) ackEgressNotice() {
	dir, user := b.fallback.Dir, egressUser(b.snapshot())
	if dir != "" && user != "" && !toldAboutEgress(dir, user) {
		rememberEgressUser(dir, user)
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
