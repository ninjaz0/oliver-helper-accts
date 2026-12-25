package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
)

// An update must not take the hosted login away: that would close ChatGPT and
// interrupt whatever runs in it. So the old program leaves the login where it is
// together with a ticket, and the new one goes on with it.
//
// The ticket only spares the new program from restoring the person's own login
// first, as it does after a crash. It never replaces the consent of the server:
// the login may stay for as long as the last confirmation was good for, and not
// a moment longer. It works once, for one update, until the computer restarts.
// It holds no credentials.
type updateTicket struct {
	Format        int         `json:"format"`
	Builds        [2]int      `json:"builds"` // from, to. Either may use it: the update can be undone
	WrittenAt     time.Time   `json:"writtenAt"`
	Uptime        int64       `json:"uptime"` // of the computer, nanoseconds
	HostMode      string      `json:"hostMode"`
	Epoch         uint64      `json:"epoch"`
	Intent        string      `json:"intent"`
	Target        TargetGrant `json:"target"`
	AccountID     string      `json:"accountId"`
	DeviceSeq     int64       `json:"deviceSeq"`
	Generation    int64       `json:"generation"`
	ConfirmedFor  int64       `json:"confirmedFor"` // remaining, nanoseconds
	ConfirmedAge  int64       `json:"confirmedAge"`
	ServerTime    time.Time   `json:"serverTime"`
	SecondsOnly   bool        `json:"secondsOnly,omitempty"`
	ServerEndsAt  time.Time   `json:"serverEndsAt"`
	VerifyBy      time.Time   `json:"verifyBy"`
	ConfirmSeq    int64       `json:"confirmSeq"`
	ConfirmGen    int64       `json:"confirmGen"`
	ConfirmedMode string      `json:"confirmedMode"`

	CheckSpent *time.Duration `json:"checkSpent,omitempty"` // elapsed verification time, if interrupted by this update
}

const (
	ticketFormat = 1
	// An update that starts with less than this could run out of time: a new
	// program that hangs is watched for 75 seconds, and the service of the old one
	// may need twelve to come back. Of the usual two minutes there is more left
	// right after a heartbeat, which comes every 15 seconds.
	ticketMinimum = 110 * time.Second
	// Wall clock and uptime may disagree by this much before somebody must have
	// changed the clock.
	ticketClockSlack = 5 * time.Second
	// HandoffPatience is after which time a handoff that nobody finished is given
	// up. The shell for macOS waits less for the helper to end.
	HandoffPatience = 75 * time.Second

	// updateRenewal is how long an update that cannot wait any longer still waits
	// for a login that is just being renewed.
	updateRenewal = 10 * time.Second
)

// ErrUpdateBusy asks the shell to try again in a moment.
var ErrUpdateBusy = errors.New("正在处理账号，稍后自动更新")

func ticketPath(dir string) string { return filepath.Join(dir, "update-ticket.json") }

// takeTicket reads the ticket and makes sure that nobody can read it again.
func takeTicket(dir string) *updateTicket {
	raw, err := readOptionalFile(ticketPath(dir))
	if raw == nil && err == nil {
		return nil
	}
	if removeFile(ticketPath(dir)) != nil || err != nil {
		return nil
	}
	var t updateTicket
	if json.Unmarshal(raw, &t) != nil || t.Format != ticketFormat {
		return nil
	}
	return &t
}

// PendingSession tells the shell for macOS whether the update interrupted a
// session that only the shell can start again. It does not use the ticket up.
func PendingSession(dir string) bool { return pendingTicket(dir, "session") }

// PendingHosting reports the same for hosting of any kind.
func PendingHosting(dir string) bool { return pendingTicket(dir, "") }

func pendingTicket(dir, mode string) bool {
	raw, err := readOptionalFile(ticketPath(dir))
	var t updateTicket
	return err == nil && raw != nil && json.Unmarshal(raw, &t) == nil && t.Format == ticketFormat && (mode == "" || t.HostMode == mode)
}

type prepareUpdateParams struct {
	Record UpdateRecord `json:"record"`
	// Force goes ahead although something waits for the person. The state on
	// disk is safe, but an open question is forgotten.
	Force bool `json:"force"`
}

// PrepareUpdateResult says whether hosting is going to continue.
type PrepareUpdateResult struct {
	Hosting bool `json:"hosting"`
}

// prepareUpdate freezes this Core so that the installer can replace the program.
// From here on nothing changes on disk until the process ends or the shell
// withdraws its record. Requires s.opMu.
func (c *Core) prepareUpdate(raw json.RawMessage) (any, error) {
	var p prepareUpdateParams
	if json.Unmarshal(raw, &p) != nil || !p.Record.valid() || p.Record.Phase != "prepared" {
		return nil, errors.New("更新交接参数无效")
	}
	if c.cards.signingIn() {
		if !p.Force {
			return nil, ErrUpdateBusy
		}
		c.cards.cancelSignin(true)
	}
	c.lifeMu.Lock()
	hosting, err := c.updateReadyLocked(p.Force)
	c.lifeMu.Unlock()
	if err != nil {
		return nil, err
	}

	// No application may be asked to quit or be opened from now on.
	c.handoff.Store(true)
	if !c.cards.settled(p.Force) {
		c.handoff.Store(false)
		return nil, ErrUpdateBusy
	}
	c.stopDaemonLocked()
	if err := c.freezeForUpdate(p.Record, hosting); err != nil {
		c.withdrawUpdate()
		return nil, err
	}
	c.keepHosted.Store(hosting)
	c.mu.Lock()
	run := c.runCtx
	c.mu.Unlock()
	time.AfterFunc(HandoffPatience, func() { c.expireHandoff(run) })
	return PrepareUpdateResult{Hosting: hosting}, nil
}

// freezeForUpdate writes the ticket and then the record, which is what lets the
// installer start.
func (c *Core) freezeForUpdate(r UpdateRecord, hosting bool) error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.freezeUsage()
	if hosting {
		// A message that was being applied may have changed everything.
		if again, err := c.updateReadyLocked(true); err != nil {
			return err
		} else if !again {
			return ErrUpdateBusy
		}
		ticket, err := json.Marshal(c.ticketLocked(r))
		if err != nil {
			return err
		}
		if err := atomicWriteFile(ticketPath(c.stateDir), ticket, 0600); err != nil {
			return err
		}
	}
	return r.Save(c.stateDir)
}

// updateReadyLocked reports whether a hosted login is installed that the next
// program can go on with. Called with lifeMu held.
func (c *Core) updateReadyLocked(force bool) (hosting bool, err error) {
	switch phase := c.desk.phase; {
	case phase == "cleanup" || phase == "install" || phase == "personal" || c.stopping.Load():
		return false, ErrUpdateBusy
	case phase == "open_failed":
	case (phase != "" || len(c.desk.pending) > 0) && !force:
		return false, ErrUpdateBusy
	}
	c.mu.Lock()
	d := c.daemon
	c.mu.Unlock()
	if d == nil || c.life.TargetGrant == nil || !c.permitted() {
		return false, nil
	}
	st := d.CurrentState()
	installed := st.GrantID == c.life.TargetGrant.GrantID && st.Mode == c.life.TargetGrant.Mode && !st.OfflineWiped && !st.ReturnWiped && !st.Returning && st.Cleanup == nil
	now := c.clock()
	if !installed {
		if force {
			return false, nil
		}
		return false, ErrUpdateBusy // It connects.
	}
	if !c.confirm.valid(now) || c.confirm.grantID != st.GrantID ||
		c.confirm.deadlineWall.Sub(now.wall) < ticketMinimum || c.confirm.deadlineMono.Sub(now.mono) < ticketMinimum {
		if !force {
			return false, ErrUpdateBusy // The next heartbeat extends it.
		}
		// The server does not answer. The login may still stay for the next
		// program to ask first, unless its term is over.
		return !c.deadlineLocked(c.lastConfirmed(), now).interrupt && c.loginInPlaceLocked(d), nil
	}
	if !c.provenFiles(d) {
		return false, nil
	}
	return true, nil
}

// provenFiles is verifyFiles without recording a conflict: all login folders hold
// exactly what this program put there.
func (c *Core) provenFiles(d *Daemon) bool {
	st := d.CurrentState()
	if d.Writer.checkPendingPush() != nil {
		return false
	}
	for _, h := range c.lifeHomes() {
		auth, cfg, err := readHome(h)
		if err != nil {
			return false
		}
		m, err := ReadMarker(h)
		if errors.Is(err, os.ErrNotExist) {
			if slices.Contains(d.Writer.TargetHomes(st.Mode), h) || !c.acceptsBaseline(h, auth, cfg, st) {
				return false
			}
			continue
		}
		if err != nil || m.Phase != phaseManaged || !isProvenOwnedByGrant(m, auth, st) || !m.acceptsConfig(cfg) {
			return false
		}
	}
	return true
}

// ticketLocked is called with lifeMu held, right after updateReadyLocked.
func (c *Core) ticketLocked(r UpdateRecord) updateTicket {
	c.mu.Lock()
	st := c.daemon.CurrentState()
	c.mu.Unlock()
	a, now := c.lastConfirmed(), c.clock()
	if a == nil {
		a = &confirmation{sent: now, deadlineWall: now.wall, deadlineMono: now.mono, deviceSeq: st.DeviceSeq, generation: st.Generation, mode: st.Mode}
	}
	var spent *time.Duration
	if c.asking != nil {
		check := *c.asking
		check.advance(now)
		spent = &check.total
	}
	return updateTicket{
		Format: ticketFormat, Builds: [2]int{r.FromBuild, r.Build}, WrittenAt: c.Now().Round(0), Uptime: int64(c.uptime()), HostMode: c.HostMode,
		Epoch: c.life.Epoch, Intent: c.life.Intent, Target: *c.life.TargetGrant,
		AccountID: st.AccountID, DeviceSeq: st.DeviceSeq, Generation: st.Generation,
		ConfirmedFor: int64(max(0, min(a.deadlineWall.Sub(now.wall), a.deadlineMono.Sub(now.mono)))), ConfirmedAge: int64(now.since(a.sent)),
		ServerTime: a.serverTime, SecondsOnly: a.secondsOnly, ServerEndsAt: a.serverEndsAt, VerifyBy: a.verifyBy, ConfirmSeq: a.deviceSeq, ConfirmGen: a.generation, ConfirmedMode: a.mode,
		CheckSpent: spent,
	}
}

// resumeUpdate goes on with the hosted login that an update left in place. It also
// handles cleanup when a matching ticket proves a deadline has passed.
// It reports false if anything is not exactly as the ticket says. The caller then
// recovers as after a crash. Called with lifeMu held, before anything has changed.
func (c *Core) resumeUpdate(t *updateTicket, d *Daemon) (handled bool, err error) {
	if t == nil || c.invalidLife {
		return false, nil
	}
	now, elapsed := c.clock(), c.uptime()-time.Duration(t.Uptime)
	wall := c.Now().Round(0).Sub(t.WrittenAt)
	// The clock may have been set back meanwhile, which changes nothing. More
	// time on it than the computer was up means that it was restarted.
	if elapsed < 0 || wall-elapsed > ticketClockSlack || t.ConfirmedFor < 0 || t.ConfirmedFor > int64(maxGrace) || t.ConfirmedAge < 0 {
		return false, nil
	}
	remaining := time.Duration(t.ConfirmedFor) - max(elapsed, wall)
	build, _ := strconv.Atoi(Build)
	// A session may go on with what a background service hosted that does not
	// come up any more, but not the other way round.
	mode := t.HostMode == c.HostMode || t.HostMode == "background" && c.HostMode == "session"
	if build <= 0 || !slices.Contains(t.Builds[:], build) || !mode {
		return false, nil
	}
	c.mu.Lock()
	cfg := c.cfg
	c.mu.Unlock()
	l, st := &c.life, d.CurrentState()
	if l.TargetGrant == nil || *l.TargetGrant != t.Target || l.Epoch != t.Epoch || l.Intent != t.Intent || l.Intent == "stopped" ||
		l.Op != nil || l.PendingReturn != nil || len(l.Conflicts) > 0 || l.ReplacingGrant != "" ||
		t.Target.ServerURL != cfg.ServerURL || t.Target.DeviceID != cfg.DeviceID {
		return false, nil
	}
	if st.GrantID != t.Target.GrantID || st.Mode != t.Target.Mode || st.AccountID != t.AccountID || st.DeviceSeq != t.DeviceSeq || st.Generation != t.Generation ||
		st.OfflineWiped || st.ReturnWiped || st.Returning || st.Cleanup != nil || t.ConfirmedMode != st.Mode || !c.provenFiles(d) {
		return false, nil
	}
	age := time.Duration(t.ConfirmedAge) + max(elapsed, wall)
	a := &confirmation{
		reqID: "update", grantID: st.GrantID, mode: st.Mode, deviceSeq: t.ConfirmSeq, generation: t.ConfirmGen,
		sent: sentAt{now.wall.Add(-age), now.mono.Add(-age)}, last: now, serverTime: t.ServerTime, secondsOnly: t.SecondsOnly, serverEndsAt: t.ServerEndsAt, verifyBy: t.VerifyBy,
		deadlineWall: now.wall.Add(remaining), deadlineMono: now.mono.Add(remaining),
	}
	if remaining > 0 {
		c.confirm = a
	} else if due := c.deadlineLocked(a, now); due.interrupt {
		// The last push on disk may predate this verification deadline.
		return true, c.cleanupFor(d, true, due.release)
	} else {
		// Only a matching, single-use ticket knows how much of the time
		// reserved by the previous process was actually spent.
		spent := l.CheckSpent
		if t.CheckSpent != nil {
			spent = *t.CheckSpent
		}
		if spent < 0 || spent >= askWakes*c.AskFirst {
			return true, c.cleanup(d, false)
		}
		l.CheckSpent = askWakes * c.AskFirst
		c.beginAskingLocked(a, spent)
	}
	c.resumed = true
	return true, nil
}

// continueResumed connects to the server for a login that an update left. A
// session needs its shell first. Requires s.opMu not to be held.
func (c *Core) continueResumed() {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.lifeMu.Lock()
	resumed := (c.resumed && (c.confirm != nil || c.asking != nil) || c.sessionLost && c.life.TargetGrant != nil) && c.permitted()
	c.resumed, c.sessionLost = c.resumed && !resumed, c.sessionLost && !resumed
	c.lifeMu.Unlock()
	if !resumed {
		return
	}
	if _, err := c.continueHosting(); err != nil {
		c.mu.Lock()
		c.lastError = oauth.SanitizeError(err)
		c.mu.Unlock()
	}
}

// withdrawUpdate goes back to normal after a handoff that did not take place.
// Requires s.opMu, but not lifeMu.
func (c *Core) withdrawUpdate() {
	c.keepHosted.Store(false)
	_ = removeFile(ticketPath(c.stateDir))
	if r, err := ReadUpdateRecord(c.stateDir); err == nil && r != nil && r.HelperPID == os.Getpid() && r.Phase == "prepared" {
		_ = ClearUpdateRecord(c.stateDir)
	}
	if !c.handoff.Swap(false) {
		return
	}
	if _, err := c.continueHosting(); err != nil {
		c.mu.Lock()
		c.lastError = oauth.SanitizeError(err)
		c.mu.Unlock()
	}
	c.emit("snapshot", c.Snapshot())
}

// expireHandoff ends a handoff whose shell has disappeared. Once the installer
// has taken over, only it may decide.
func (c *Core) expireHandoff(run context.Context) {
	if run == nil || run.Err() != nil {
		return
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if run.Err() != nil || !c.handoff.Load() {
		return
	}
	if r, err := ReadUpdateRecord(c.stateDir); err != nil || r != nil && r.Phase != "prepared" {
		return
	}
	c.withdrawUpdate()
}

// isUpdateMethod: an update may be what repairs a state that nothing else works
// with, so these also run where all other changes are refused.
func isUpdateMethod(method string) bool {
	return method == "prepare_update" || method == "set_update_lock"
}

// updateLockLease is how long a lock lasts without the shell that asked for it.
// The shell decides anew all the time. Nothing stays locked because it ended.
const updateLockLease = time.Minute

// expireUpdateLock ends a lock whose shell has disappeared.
func (c *Core) expireUpdateLock() {
	c.lifeMu.Lock()
	over := c.updateLocked && time.Now().After(c.updateLockEnds)
	c.lifeMu.Unlock()
	if !over {
		return
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if _, err := c.setUpdateLock(json.RawMessage(`{"locked":false}`)); err != nil {
		c.mu.Lock()
		c.lastError = oauth.SanitizeError(err)
		c.mu.Unlock()
	}
}

// hostedLoginLeft reports that a login which has to go is still installed, or
// that taking it back was interrupted. Called with lifeMu held.
func (c *Core) hostedLoginLeft(d *Daemon) bool {
	if d == nil {
		return false
	}
	st := d.CurrentState()
	return c.life.Op != nil || st.GrantID != "" && !st.OfflineWiped && !st.ReturnWiped
}

// mayTakeBack reports that trying it again makes sense now. ChatGPT is not asked
// to quit over and over, and what only the person or a restart can solve waits.
func (c *Core) mayTakeBack() bool {
	return !c.invalidLife && len(c.life.Conflicts) == 0 && c.desk.phase != "waiting_cleanup"
}

// setUpdateLock takes the hosted login back while this program is too old, and
// goes on with it afterwards. What the person chose stays as it is. The shell
// repeats a lock to renew it, which also tries again what did not work before,
// and says so as long as the login is still there.
// Requires s.opMu.
func (c *Core) setUpdateLock(raw json.RawMessage) (any, error) {
	var p struct{ Locked *bool }
	if json.Unmarshal(raw, &p) != nil || p.Locked == nil {
		return nil, errors.New("参数格式无效")
	}
	c.lifeMu.Lock()
	c.mu.Lock()
	d := c.daemon
	c.mu.Unlock()
	changed := c.updateLocked != *p.Locked || *p.Locked && c.hostedLoginLeft(d) && c.mayTakeBack()
	session := c.life.Intent == "session"
	if *p.Locked {
		c.updateLockEnds = time.Now().Add(updateLockLease)
	}
	c.lifeMu.Unlock()
	var err error
	switch {
	case !changed:
	case *p.Locked:
		c.stopDaemonLocked()
		c.lifeMu.Lock()
		c.mu.Lock()
		d = c.daemon
		c.connectionState = "disconnected"
		c.mu.Unlock()
		c.updateLocked = true
		if c.hostedLoginLeft(d) && c.mayTakeBack() {
			err = c.cleanupFor(d, true, false)
		}
		c.lifeMu.Unlock()
	default:
		c.lifeMu.Lock()
		c.updateLocked = false
		c.lifeMu.Unlock()
		if session {
			_, err = c.continueHosting()
		} else {
			err = c.startDaemonLocked()
		}
	}
	if *p.Locked && err == nil {
		c.lifeMu.Lock()
		if c.hostedLoginLeft(d) {
			err = errors.New("托管的登录还没有取回")
		}
		c.lifeMu.Unlock()
	}
	snap := c.Snapshot()
	if changed {
		c.emit("snapshot", snap)
	}
	return snap, err
}
