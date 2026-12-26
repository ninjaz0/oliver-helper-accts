package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Taking a hosted login back closes ChatGPT. Often the grant is as good as
// before: the computer has slept, the network was gone, or this program has just
// started again. So ask the server first, and take the login back only if it says
// no or does not answer soon. A term that is known to be over ends at once.

const (
	askFirst = 10 * time.Second // to get an answer, see Core.AskFirst
	askDial  = 4 * time.Second  // for one connection, a dead one must not use it all up
	askAgain = time.Second
	// Steps of the deadline loop are 100 ms apart. After a longer one the computer
	// has slept, unless the other clock went on as well: then something held this
	// program up.
	askSlept = 2 * time.Second
	// A computer whose lid is closed wakes up for a few seconds many times a night,
	// often without a network. Each time there is the whole time to ask again, but
	// all of them together may only take this many times as long.
	askWakes = 6
)

// monoSleeps: the clock that Go calls monotonic goes on during sleep. Then a
// program that was held up looks like a computer that has slept, unless Core.awake
// tells.
var monoSleeps = runtime.GOOS == "windows"

// asking is a login that stays in place without a confirmation until the server
// has answered. Protected by lifeMu.
type asking struct {
	prev *confirmation // the one that has lapsed, nil after a start
	seen sentAt
	// How long the computer was awake meanwhile: since it last slept, and in all.
	awake, total time.Duration
	tries        int
	up           func() time.Duration // Core.awake
	upSeen       time.Duration
}

// askFirstLocked begins to ask if the login that is in place may still be good.
// Called with lifeMu held. The caller makes sure that a stream connects anew.
func (c *Core) askFirstLocked(d *Daemon, prev *confirmation) bool {
	if c.asking != nil {
		return true
	}
	now := c.clock()
	if c.life.CheckSpent < 0 || c.life.CheckSpent >= askWakes*c.AskFirst || c.deadlineLocked(prev, now).interrupt || !c.loginInPlaceLocked(d) {
		return false
	}
	// Persist the reservation together with any canceled cleanup. If checking
	// fails while cleanup still waits, it can only use the time left over.
	op, spent := c.life.Op, c.life.CheckSpent
	c.life.Op = nil
	c.life.CheckSpent = askWakes * c.AskFirst
	if !c.permitted() || c.saveLife() != nil {
		c.life.Op, c.life.CheckSpent = op, spent
		return false
	}
	c.beginAskingLocked(prev, spent)
	return true
}

func (c *Core) beginAskingLocked(prev *confirmation, spent time.Duration) {
	now := c.clock()
	c.freezeUsage()
	c.confirm = nil
	c.asking = &asking{prev: prev, seen: now, total: spent, up: c.awake, upSeen: c.awake()}
	c.logHosting("登录暂时保留，先向服务器核对")
}

// loginInPlaceLocked reports that exactly the login of the current target is
// installed and that nobody has begun to take it back. Called with lifeMu held.
func (c *Core) loginInPlaceLocked(d *Daemon) bool {
	l, t := &c.life, c.life.TargetGrant
	if d == nil || t == nil || c.invalidLife || l.PendingReturn != nil || l.ReplacingGrant != "" || len(l.Conflicts) > 0 {
		return false
	}
	if l.Op != nil {
		// An op that only waits for ChatGPT has not touched any file.
		if l.Op.Kind != "restoring" {
			return false
		}
		for _, h := range l.Op.Homes {
			if h.Phase != "restoring" {
				return false
			}
		}
	}
	st := d.CurrentState()
	return st.Mode == store.GrantShare && t.Mode == st.Mode && t.GrantID == st.GrantID && st.AccountID != "" &&
		!st.OfflineWiped && !st.ReturnWiped && !st.Returning && !st.PausedCloud && st.Cleanup == nil && c.provenFiles(d)
}

// askFirstAtStart does the same for the login that an earlier process left when
// it crashed or lost its power. A process that only serves one session does not
// host by itself, so it cannot ask either. Called with lifeMu held.
func (c *Core) askFirstAtStart(d *Daemon) bool {
	st := d.CurrentState()
	if end, ok := ParseISO8601(st.EndsAt); ok && !c.Now().Before(end) {
		return false
	}
	c.mu.Lock()
	cfg, enrolled := c.cfg, c.isEnrolledLocked()
	c.mu.Unlock()
	return enrolled && c.HostMode != "session" && c.life.Intent == "auto" && c.life.TargetGrant.belongs(cfg) && c.askFirstLocked(d, nil)
}

// bootTime is when the computer was started, in Unix seconds.
func (c *Core) bootTime() int64 { return c.Now().Add(-c.uptime()).Unix() }

// sameSession reports that this program follows one that hosted for a session and
// did not come to end it, on a computer that has been on ever since. If somebody
// has set the clock meanwhile it does not look like that, and then nothing starts
// by itself. Called with lifeMu held, before anything is saved.
func (c *Core) sameSession() bool {
	return (c.HostMode == "embedded" || c.HostMode == "session") && c.life.hostedSince(c.bootTime())
}

func (l *Lifecycle) hostedSince(boot int64) bool {
	return l.Intent == "session" && l.SessionBoot != 0 && max(l.SessionBoot-boot, boot-l.SessionBoot) <= 60
}

// restarted reports that the computer was started again since a session has
// hosted. Unlike hostedSince it has to be sure: the clock may have been set by some
// minutes meanwhile, and that ends nothing.
func (l *Lifecycle) restarted(boot int64, up time.Duration) bool {
	return l.Intent == "session" && l.SessionBoot != 0 &&
		(int64(up/time.Second) < l.SessionUp || max(l.SessionBoot-boot, boot-l.SessionBoot) > 10*60)
}

// InterruptedSession tells the shell for macOS whether a session has ended that
// its user did not end. Only the shell can start its process again, which then
// decides what comes of it.
func InterruptedSession(dir string) bool {
	up := computerUptime()
	return interruptedSession(dir, time.Now().Add(-up).Unix(), up)
}

func interruptedSession(dir string, boot int64, up time.Duration) bool {
	// An update ends it too, and has its own way to go on.
	if r, err := ReadUpdateRecord(dir); err != nil || r != nil || pendingTicket(dir, "") {
		return false
	}
	l, err := loadLifecycle(dir)
	if err != nil || l.Intent != "session" || l.PendingReturn != nil || len(l.Conflicts) > 0 {
		return false
	}
	var st LocalState
	raw, err := readOptionalFile(filepath.Join(dir, "agent-state.json"))
	left := err == nil && json.Unmarshal(raw, &st) == nil && st.GrantID != "" && !st.OfflineWiped && !st.ReturnWiped
	if l.Quit != "" || l.restarted(boot, up) {
		return left // Nobody else gives the user their own login back. It does not go on.
	}
	return l.hostedSince(boot) && l.TargetGrant != nil && (l.SessionLost || left && st.GrantID == l.TargetGrant.GrantID && l.Op == nil)
}

// LeaveSession is what the shell sends on its lifetime connection before it ends
// in order, also when its user logs out of the computer. Without it the shell has
// crashed.
const LeaveSession = "leave_session"

func (c *Core) leaveSession() {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.leaving = true
}

// What the shell sends there when its user quits, turns the computer off or logs
// out of it, and when they have thought better of it. Nothing but these ends a
// session for good: the shell also ends for an update, and when it fails.
const (
	QuitSession = "quit_session"
	KeepSession = "keep_session"
)

// click is when somebody has clicked, as the shell counts. Each shell begins anew,
// so that only two from the same Run can be compared. Older shells do not say.
type click struct {
	Run string `json:"run"`
	N   uint64 `json:"n"`
}

func clickOf(raw json.RawMessage) (at click) {
	_ = json.Unmarshal(raw, &at)
	return at
}

func (a click) before(b click) bool { return a.Run != "" && a.Run == b.Run && a.N < b.N }

// endedAt notes that somebody stops hosting. Whatever they had clicked on before
// that is void, however long it still has to wait. Called with lifeMu held.
func (c *Core) endedAt(at click) {
	if at.Run != "" && !at.before(c.lastEnd) {
		c.lastEnd = at
	}
}

// quitTwice is the Quit of a session that has been ended for two reasons. Whoever
// takes one of them back leaves the other.
const quitTwice = "twice"

// QuitSession notes that the user of this session has quit, before anything is
// done about it, and never behind an operation that is under way. From then on
// nothing is installed. It is only done once it is on the disk: until then this
// can be repeated. The name is for KeepSession. A service in the background goes on
// without its shell.
func (c *Core) QuitSession(name string, raw json.RawMessage) error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.endedAt(clickOf(raw))
	if name == "" || c.life.Intent != "session" || c.handoff.Load() || c.invalidLife && !c.unsaved {
		return nil // An update has its own way to go on.
	}
	switch c.life.Quit {
	case "", name:
		c.life.Quit = name
	default:
		c.life.Quit = quitTwice
	}
	c.life.SessionLost = false
	c.freezeUsage()
	return c.writeLife()
}

// KeepSession takes that back, unless there was another reason, or somebody has
// asked for something else since.
func (c *Core) KeepSession(name string) error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if name == "" || c.life.Quit != name || c.handoff.Load() {
		return nil
	}
	c.life.Quit = ""
	return c.saveLife()
}

// asksAgain is a click that asks for an account. It is on the disk before the
// server hears of it.
func (c *Core) asksAgain(raw json.RawMessage) error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if clickOf(raw).before(c.lastEnd) {
		return errStoppedSince
	}
	if c.life.Quit == "" {
		return nil
	}
	c.life.Quit = ""
	return c.saveLife()
}

var errStoppedSince = errors.New("已停止托管，请重新选择账号")

// lostParent notes that the shell of this session has gone without quitting. The
// session ends all the same, but the next one goes on with its account.
func (c *Core) lostParent() {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.leaving || c.handoff.Load() || c.life.Intent != "session" || c.life.TargetGrant == nil || c.confirm == nil && c.asking == nil || !c.permitted() {
		return
	}
	c.life.SessionLost = true
	_ = c.saveLife()
}

// askFirstInSession is askFirstAtStart after a crash in a session. An operation
// that was not finished, like the end of the program, is no reason to go on. Only
// if the shell had crashed, the process has begun to end by itself: as long as
// that has changed nothing, for ChatGPT was open, it is given up. In a process of
// its own the shell has yet to connect, see continueResumed. Called with lifeMu
// held.
func (c *Core) askFirstInSession(d *Daemon) bool {
	st, l := d.CurrentState(), &c.life
	if end, ok := ParseISO8601(st.EndsAt); ok && !c.Now().Before(end) {
		return false
	}
	c.mu.Lock()
	cfg, enrolled := c.cfg, c.isEnrolledLocked()
	c.mu.Unlock()
	if !enrolled || c.updateLocked || l.Op != nil && !c.sessionLost || !l.TargetGrant.belongs(cfg) || !c.loginInPlaceLocked(d) || l.CheckSpent < 0 || l.CheckSpent >= askWakes*c.AskFirst {
		return false
	}
	spent := l.CheckSpent
	l.Op, l.CheckSpent = nil, askWakes*c.AskFirst // saved together with RecoveryCheck
	c.beginAskingLocked(nil, spent)
	c.resumed = true
	return true
}

// advance charges the interval since the last tick, including a partial
// interval when an update takes over. It reports whether the computer slept.
func (a *asking) advance(now sentAt) bool {
	wall, step := now.wall.Sub(a.seen.wall), now.mono.Sub(a.seen.mono)
	// The tick that started this check may precede its first reading.
	if step < 0 || wall < 0 {
		return false
	}
	slept := wall-step > askSlept
	if monoSleeps {
		// Where the time awake is not known, or went on in modern standby, it may
		// be sleep or not: then a part of it counts.
		up := a.up()
		if wall > askSlept {
			slept, step = true, askSlept
			if awake := up - a.upSeen; a.upSeen > 0 && awake >= 0 {
				step = min(awake, askSlept)
			}
		}
		a.upSeen = up
	}
	a.seen, a.awake, a.total = now, a.awake+step, a.total+step
	if slept {
		// What it had begun is dead, and its network needs a moment.
		a.awake, a.tries = 0, 0
	}
	return slept
}

// askedEnoughLocked reports that the login has to go after all. It then puts the
// confirmation back that has lapsed, which knows its terms. Called with lifeMu
// held, every 100 ms while the computer is awake.
func (c *Core) askedEnoughLocked(now sentAt) bool {
	a := c.asking
	if a == nil {
		return false
	}
	slept := a.advance(now)
	if c.handoff.Load() {
		// Nothing on disk may change. If the update is withdrawn, the elapsed
		// time still counts towards this check.
		return false
	}
	if slept && c.cancelStream != nil {
		c.cancelStream()
	}
	if a.awake < c.AskFirst && a.total < askWakes*c.AskFirst && !c.deadlineLocked(a.prev, now).interrupt {
		return false
	}
	c.life.CheckSpent = a.total
	c.asking, c.confirm = nil, a.prev
	c.logHosting("没有得到服务器的答复，收回登录")
	return true
}

// answeredLocked ends the question with a new confirmation. Called with lifeMu held.
func (c *Core) answeredLocked() {
	if c.asking != nil {
		c.asking = nil
		c.life.RecoveryCheck = false
		c.life.CheckSpent = 0
		c.logHosting("服务器确认授权仍有效，登录未改动")
	}
}

// lastConfirmed is the last word of the server about the login in place. Called
// with lifeMu held.
func (c *Core) lastConfirmed() *confirmation {
	if c.asking != nil {
		return c.asking.prev
	}
	return c.confirm
}

// redialAfter returns how long to wait before the next connection, and how long
// it may take. Called with lifeMu held.
func (c *Core) redialAfter(backoff time.Duration) time.Duration {
	if c.asking == nil {
		return backoff
	}
	c.asking.tries++
	if c.asking.tries == 1 {
		return 0
	}
	return min(backoff, askAgain)
}

func (c *Core) dialLimit() time.Duration {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.asking != nil {
		return askDial
	}
	return 15 * time.Second
}

// notFromServer reports a failed connection that says nothing about the grant to
// go on with. A proxy, a sign-in page of a network or a protection service may
// answer anything, also with a certificate of its own. Called with lifeMu held.
func (c *Core) notFromServer(res *http.Response, err error) bool {
	if c.life.TargetGrant == nil {
		return false
	}
	if tlsConfigError(err) != nil {
		return true
	}
	return res != nil && slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound}, res.StatusCode) && !saysRevoked(res)
}

// errAskAgain ends a stream whose server no longer agrees with it. A new
// verification tells what it means.
var errAskAgain = errors.New("正在重新核对授权")

func (c *Core) logHosting(text string) {
	_ = ProcessLog(c.stateDir, "agent").Line("INFO", "hosting", text)
}

// currentDaemon returns the current daemon. Called with lifeMu held, never mu.
func (c *Core) currentDaemon() *Daemon {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.daemon
}

// How often a deferred cleanup may be given up for a new question. Where ChatGPT
// can ask its user before it quits, every cleanup asks again.
const keepWaitingEvery = 5 * time.Minute

// keepWaitingLogin gives up a cleanup that still waits for ChatGPT to quit when
// the server lists the grant as good. Nothing has been changed yet, so the login
// can stay as soon as the server confirms it. A paused computer connects as well:
// its grant is listed too, and only a connection says that the login has to go.
func (c *Core) keepWaitingLogin(ctx context.Context, read grantRead) bool {
	good := func() bool {
		t := &c.desk
		if t.phase != "waiting_cleanup" || t.retry || t.personal != "" || t.cloud != "" || read.answer != grantsListed || c.life.TargetGrant == nil {
			return false
		}
		now := c.clock()
		if !t.keptAt.IsZero() && now.wall.Sub(t.keptAt) < keepWaitingEvery || c.deadlineLocked(t.waitConfirm, now).interrupt {
			return false
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if read.gen != c.identityGen || read.seq != c.appliedStateRefreshSeq {
			return false
		}
		_, active := activeTerm(c.cloudGrants, c.life.TargetGrant.GrantID)
		return active
	}
	c.lifeMu.Lock()
	may := good()
	c.lifeMu.Unlock()
	if !may || !c.opMu.TryLock() {
		return false
	}
	defer c.opMu.Unlock()
	c.lifeMu.Lock()
	if ctx.Err() != nil || !good() {
		c.lifeMu.Unlock()
		return false
	}
	if !c.askFirstLocked(c.currentDaemon(), c.desk.waitConfirm) {
		// There may be no time left to ask. A pause is a clear word of the server,
		// so ChatGPT closes for it now, once.
		c.mu.Lock()
		paused := c.pauseLocked() != nil
		c.mu.Unlock()
		c.desk.retry = paused && c.life.Op != nil && c.life.Op.Kind == "restoring"
		c.lifeMu.Unlock()
		return false
	}
	c.desk.phase, c.desk.waitConfirm, c.desk.keptAt = "", nil, c.clock().wall
	c.lifeMu.Unlock()
	if err := c.startStream(""); err != nil {
		c.mu.Lock()
		c.lastError = UserErrorText(err.Error())
		c.mu.Unlock()
	}
	return true
}
