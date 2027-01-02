package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

var errVerdict = errors.New("无法核准当前授权，已暂停托管")
var errConfirmExpired = errors.New("确认已超时，已暂停托管")
var errDeviceRevoked = errors.New("设备授权已撤销，请重新登录")

// errSessionQuit ends a connection because the user has quit. It is no failure.
var errSessionQuit = errors.New("已退出")

// errNoGrant ends an interactive start without a chosen account when the
// server has nothing to assign automatically (e.g. a pool_free tenant).
var errNoGrant = errors.New("这台设备暂无可用的云端账号，请在门户查看分配情况或联系管理员")
var errReturning = errors.New("授权需要归还")

// errMoved is an errVerdict: the grant is over, but only because the server has
// another account for this user, see followMoved.
var errMoved error = movedError{}

type movedError struct{}

func (movedError) Error() string { return "账号已更换，正在切换" }
func (movedError) Unwrap() error { return errVerdict }

// sentAt is a moment on two clocks. Both measure what has passed, neither
// follows the time that is set on the computer. mono may stand still during
// sleep, wall goes on.
type sentAt struct{ wall, mono time.Time }

// since is how long ago a moment was. Either clock may lag, one during sleep, the
// other by its steps of 16 ms on Windows. So the one that shows more counts.
func (now sentAt) since(then sentAt) time.Duration {
	return max(now.wall.Sub(then.wall), now.mono.Sub(then.mono))
}

func (c *Core) clock() sentAt { return sentAt{c.Steady().Round(0), c.NowMono()} }

// Process-local authorization. Neither persisted contact timestamps nor
// ordinary stream traffic can create or extend a confirmation.
type confirmation struct {
	connID                                   uint64
	reqID, grantID, mode                     string
	deviceSeq, generation                    int64
	deadlineMono, deadlineWall, serverEndsAt time.Time
	last                                     sentAt
	sent                                     sentAt
	serverTime                               time.Time
	secondsOnly                              bool // Older servers omit the fraction. A written .000 is precise.
	// The part of serverEndsAt that is not the grant's term: usage has to be
	// verified again by then. A renewal does not move it.
	verifyBy time.Time
	// The account that comes with the grant, for exclusive cards the card.
	accountID string
}

// A computer that lost contact must stop hosting after this time. With a login
// of its own it may go on for as long as the server allows, but a day at most.
const (
	usualGrace = 120 * time.Second
	maxGrace   = 24 * time.Hour
)

func confirmed(m hub.ServerMessage, send sentAt) (*confirmation, error) {
	server, err := time.Parse(time.RFC3339, m.ServerTime)
	if err != nil || m.Decision != "active" || m.ConnID == 0 || m.ReqID == "" || m.DeviceSeq < 0 {
		return nil, errVerdict
	}
	grace := max(usualGrace, time.Duration(min(m.GraceSeconds, int64(maxGrace/time.Second)))*time.Second)
	a := &confirmation{connID: m.ConnID, reqID: m.ReqID, grantID: m.GrantID, accountID: m.AccountID, mode: m.Mode, deviceSeq: m.DeviceSeq, generation: m.Generation, sent: send, last: send, serverTime: server, deadlineMono: send.mono.Add(grace), deadlineWall: send.wall.Add(grace)}
	a.secondsOnly = !strings.ContainsAny(m.ServerTime, ".,")
	if !a.shorten(m.EndsAt) {
		return nil, errVerdict
	}
	// Servers before 0.5.2 do not tell. Then shorten has assumed the worse.
	if m.VerifyBy != nil {
		a.verifyBy = time.Time{}
		if *m.VerifyBy != "" {
			if a.verifyBy, err = time.Parse(time.RFC3339, *m.VerifyBy); err != nil {
				return nil, errVerdict
			}
		}
	}
	return a, nil
}

// shorten applies the deadline of a further message. It never moves one back,
// only a new confirmation does. For a share it may be a usage check.
func (a *confirmation) shorten(ends string) bool {
	if ends == "" {
		return true
	}
	end, err := time.Parse(time.RFC3339, ends)
	if err != nil || !end.After(a.serverTime) {
		return false
	}
	if a.serverEndsAt.IsZero() || end.Before(a.serverEndsAt) {
		a.serverEndsAt = end
		if a.mode != "lease" {
			a.verifyBy = end
		}
	}
	if deadline := a.sent.wall.Add(end.Sub(a.serverTime)); deadline.Before(a.deadlineWall) {
		a.deadlineWall = deadline
		a.deadlineMono = a.sent.mono.Add(end.Sub(a.serverTime))
	}
	return true
}

// supersede takes over the deadlines of a newer answer that came too late to
// confirm anything. The time this confirmation is valid can only get shorter.
func (a *confirmation) supersede(n *confirmation) {
	a.sent, a.serverTime, a.serverEndsAt, a.verifyBy = n.sent, n.serverTime, n.serverEndsAt, n.verifyBy
	a.secondsOnly = n.secondsOnly
	if n.deadlineWall.Before(a.deadlineWall) {
		a.deadlineWall, a.deadlineMono = n.deadlineWall, n.deadlineMono
	}
}

// Both a verification deadline and the grant's own term may interrupt a
// running app. Only a known end of the grant can release changed files.
type cleanupDeadline struct {
	interrupt bool
	release   bool
}

// deadlineLocked uses a newer list for the grant's term, never for the
// verification deadline. Neither can extend a confirmation. Called with lifeMu.
func (c *Core) deadlineLocked(a *confirmation, now sentAt) cleanupDeadline {
	if a == nil {
		return cleanupDeadline{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	passed := func(end, server time.Time, sent sentAt) bool {
		return !end.IsZero() && now.since(sent) >= end.Sub(server)
	}
	term, ok := activeTerm(c.cloudGrants, a.grantID)
	if ok && !c.listServerTime.IsZero() && c.listNewerLocked(a) {
		ended := passed(term, c.listServerTime, c.listSent)
		return cleanupDeadline{interrupt: ended || passed(a.verifyBy, a.serverTime, a.sent), release: ended}
	}
	// EndsAt is the earlier of the two. If they coincide, only the
	// verification deadline is certain, even after a long sleep.
	due := a.ended(now)
	return cleanupDeadline{interrupt: due, release: due && (a.verifyBy.IsZero() || a.serverEndsAt.Before(a.verifyBy))}
}

func (c *Core) cleanupExpired(d *Daemon, a *confirmation, now sentAt) error {
	due := c.deadlineLocked(a, now)
	return c.cleanupFor(d, due.interrupt, due.release)
}

// listNewerLocked compares by the clock of the server. The list and the stream
// use separate connections, so requests may arrive in another order than they
// were sent. That order only decides if both were made at the same moment. A
// server that tells no more than the second of a decision leaves the whole
// second to it. Called with mu held.
func (c *Core) listNewerLocked(a *confirmation) bool {
	list, decision := c.listServerTime, a.serverTime
	if a.secondsOnly {
		list = list.Truncate(time.Second)
	}
	return list.After(decision) || list.Equal(decision) && c.listSent.mono.After(a.sent.mono)
}

// ended reports that the server's own deadline has passed, as opposed to a
// confirmation that lapsed without contact. It must go by both clocks like
// valid: a lapse that only one of them has seen would be taken for a loss of
// contact, and a paused computer would ask again and keep the login.
func (a *confirmation) ended(now sentAt) bool {
	return !a.serverEndsAt.IsZero() && now.since(a.sent) >= a.serverEndsAt.Sub(a.serverTime)
}
func (a *confirmation) valid(now sentAt) bool {
	if a == nil || now.wall.Before(a.last.wall) || now.mono.Before(a.last.mono) {
		return false
	}
	a.last = now
	return now.wall.Before(a.deadlineWall) && now.mono.Before(a.deadlineMono)
}

func (c *Core) deadlineLoop(ctx context.Context) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		c.lifeMu.Lock()
		now := c.clock()
		// A new check writes its reservation. Leave the frozen files alone.
		expired := !c.handoff.Load() && c.confirm != nil && !c.confirm.valid(now)
		if expired && c.askFirstLocked(c.currentDaemon(), c.confirm) {
			expired = false
			if c.cancelStream != nil {
				c.cancelStream()
			}
		}
		expired = expired || c.askedEnoughLocked(now)
		var waiting cleanupDeadline
		if !expired && c.desk.phase == "waiting_cleanup" {
			waiting = c.deadlineLocked(c.desk.waitConfirm, now)
		}
		if expired {
			prev := c.confirm
			c.freezeUsage()
			if c.cancelStream != nil {
				c.cancelStream()
			}
			c.mu.Lock()
			d := c.daemon
			c.mu.Unlock()
			if err := c.cleanupExpired(d, prev, now); err != nil && !errors.Is(err, context.Canceled) {
				c.invalidate()
			}
		} else if waiting.interrupt {
			c.desk.waitConfirm = nil
			c.mu.Lock()
			d := c.daemon
			c.mu.Unlock()
			var returnEpoch uint64
			if waiting.release && d != nil && c.life.TargetGrant != nil && c.life.TargetGrant.Mode == "lease" && d.CurrentState().Mode == "lease" && d.CurrentState().GrantID == c.life.TargetGrant.GrantID {
				c.queueReturn(d.CurrentState(), "user_return")
				returnEpoch = c.life.Epoch
			}
			if waiting.release {
				c.life.TargetGrant = nil
			}
			if err := c.cleanupFor(d, true, waiting.release); err != nil && !errors.Is(err, context.Canceled) {
				c.invalidate()
			}
			if returnEpoch != 0 && c.life.Op == nil && c.desk.phase != "waiting_cleanup" {
				select {
				case c.returnRequests <- returnEpoch:
				default:
				}
			}
		}
		c.lifeMu.Unlock()
		if expired || waiting.interrupt {
			c.emit("snapshot", c.Snapshot())
		}
	}
}

func readV2(ctx context.Context, conn *websocket.Conn) (hub.ServerMessage, error) {
	var m hub.ServerMessage
	_, raw, err := conn.Read(ctx)
	if err != nil {
		return m, err
	}
	if json.Unmarshal(raw, &m) != nil {
		return m, errVerdict
	}
	switch m.Type {
	case "verify_result", "activated", "heartbeat_ack":
		var fields struct {
			EndsAt                *string
			DeviceSeq, Generation *int64
		}
		if json.Unmarshal(raw, &fields) != nil || fields.EndsAt == nil || fields.DeviceSeq == nil || fields.Generation == nil || m.DeviceID == "" || m.TenantID == "" || m.ReqID == "" {
			return m, errVerdict
		}
		if _, err := time.Parse(time.RFC3339, m.ServerTime); err != nil {
			return m, errVerdict
		}
	}
	return m, nil
}

type v2Stream struct {
	core       *Core
	d          *Daemon
	epoch      uint64
	cfg        UIConfig
	conn       *websocket.Conn
	target     TargetGrant
	verified   hub.ServerMessage
	change     *hub.ServerMessage
	wiped      bool // The server explicitly ended the verified grant.
	waitID     string
	resumeID   string
	firstLease *leaseDelivery
	readFrame  func(context.Context) (hub.ServerMessage, error)
}

func (s *v2Stream) current(ctx context.Context) bool {
	return ctx.Err() == nil && s.core.life.Epoch == s.epoch && s.core.permitted()
}
func (s *v2Stream) allowed(ctx context.Context) error {
	c := s.core
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if !s.current(ctx) {
		return errVerdict
	}
	if c.confirm != nil && !c.confirm.valid(c.clock()) {
		return errConfirmExpired
	}
	return s.checkHomes()
}

// Read-only authorization checks never require an application to quit.
func (s *v2Stream) checkHomes() error {
	c := s.core
	if err := c.verifyFiles(s.d); err != nil {
		return err
	}
	// Never ask an app to quit for a login or config that cannot be taken over.
	// Judge the login like recoverHome does: if only this check refused it,
	// 「重新检查」 would clear a conflict that every new attempt brings back.
	st := s.d.CurrentState()
	for _, home := range s.d.Writer.Homes {
		_, markerErr := ReadMarker(home)
		if markerErr == nil || home != s.d.Writer.PrimaryHome() && firstStr(s.verified.Mode, s.target.Mode) == "lease" && errors.Is(markerErr, os.ErrNotExist) {
			continue
		}
		auth, cfg, err := readHome(home)
		_, configErr := credentialStore(cfg)
		if err != nil || configErr != nil || !c.isLocalLogin(auth, st) {
			c.conflict(home, changedLogin)
			return errors.Join(errors.New(changedLogin), c.saveLife())
		}
	}
	return nil
}

func (c *Core) runV2(ctx context.Context, d *Daemon, selected string, epoch uint64) error {
	if d.loadErr != nil {
		return d.loadErr
	}
	// A stream that ends by itself will not install a login any more. An app
	// closed for that must not stay closed.
	defer func() {
		if ctx.Err() == nil {
			c.lifeMu.Lock()
			if !c.desk.follow {
				c.reopenSoonLocked()
			}
			c.lifeMu.Unlock()
		}
	}()
	for backoff := time.Second; ctx.Err() == nil; backoff = min(backoff*2, 30*time.Second) {
		s := &v2Stream{core: c, d: d, epoch: epoch}
		c.lifeMu.Lock()
		if !s.current(ctx) {
			if c.life.Epoch == epoch && c.life.Op != nil && (c.cleaning > 0 || c.desk.phase == "cleanup" || c.desk.phase == "waiting_cleanup") {
				waiting := c.desk.phase == "waiting_cleanup"
				c.lifeMu.Unlock()
				if waiting {
					return errDesktopBusy
				}
				select {
				case <-time.After(100 * time.Millisecond):
					backoff = time.Second / 2 // This is no attempt, the next one comes soon.
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			quit := len(c.life.Quit) > 0
			c.lifeMu.Unlock()
			if quit {
				return errSessionQuit
			}
			return errVerdict
		}
		c.mu.Lock()
		s.cfg = c.cfg
		c.mu.Unlock()
		if t := c.life.TargetGrant; t != nil {
			s.target = *t
			if pending := c.desk.firstLease; pending != nil && pending.epoch == epoch && t.Mode == "lease" && t.GrantID == pending.grant {
				s.firstLease = pending
			}
		} else if w := c.life.BudgetWait; w != nil {
			if selected != "" || !w.matches(s.cfg, epoch) {
				c.lifeMu.Unlock()
				return errVerdict
			}
			s.resumeID = w.BudgetID
		}
		streamCtx, cancel := context.WithCancel(ctx)
		c.cancelStream = cancel
		c.lifeMu.Unlock()
		d.emit(DaemonEvent{Kind: "connection", State: "connecting"})
		dial, stop := context.WithTimeout(streamCtx, c.dialLimit())
		hello := &http.Request{Header: http.Header{}}
		announce(hello)
		opts := &websocket.DialOptions{HTTPClient: d.HTTPClient, HTTPHeader: hello.Header}
		if d.BearerToken != "" {
			opts.HTTPHeader.Set("Authorization", "Bearer "+d.BearerToken)
		}
		conn, res, err := websocket.Dial(dial, d.ServerURL+"/agent/v2/stream", opts)
		stop()
		if err == nil {
			conn.SetReadLimit(1 << 20)
			s.conn = conn
			err = s.handshake(streamCtx, selected)
			if err == nil {
				before := backoff
				backoff = time.Second
				d.emit(DaemonEvent{Kind: "connection", State: "online"})
				if err = s.active(streamCtx); errors.Is(err, errAskAgain) {
					backoff = before // Do not ask every second if that goes on.
				}
			}
			conn.CloseNow()
		}
		// Deadline cleanup cancels this connection, not the user's target.
		if streamCtx.Err() != nil && ctx.Err() == nil {
			err = context.Canceled
		}
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		budgetStop := errors.Is(err, errBudgetWait) || errors.Is(err, errBudgetExhausted) || errors.Is(err, errBudgetUnavailable)
		terminal := budgetStop || errors.Is(err, errVerdict) || errors.Is(err, errReturning) || errors.Is(err, errNoGrant) || errors.Is(err, errNotNow)
		var status int
		if res != nil {
			status = res.StatusCode
		}
		revoked := errors.Is(err, errDeviceRevoked) || websocket.CloseStatus(err) == hub.CloseCodeDeviceRevoked
		c.lifeMu.Lock()
		if !revoked && c.notFromServer(res, err) {
			status = 0
			if e := tlsConfigError(err); e != nil {
				err = errors.New(e.Error()) // The same words, but no reason to give up.
			}
		}
		denied := status == 401 || status == 403 || revoked
		c.cancelStream = nil
		if c.life.Epoch != epoch {
			c.lifeMu.Unlock()
			return errVerdict
		}
		if len(c.life.Quit) > 0 {
			c.lifeMu.Unlock()
			return errSessionQuit // Whoever quits also takes the login back.
		}
		if websocket.CloseStatus(err) == hub.CloseCodeReplaced {
			terminal = true
			err = errors.New("连接已被替换，自动重连已暂停")
		}
		if e := tlsConfigError(err); e != nil {
			terminal = true
			err = e
		}
		if status == http.StatusUpgradeRequired {
			// Not the end of anything: it goes on once this program is updated.
			err = errors.New("需要更新 Oliver ACCTS 才能继续托管")
		}
		if status == 404 {
			c.upgradeRequired = true
			err = errors.New(oldServer)
			terminal = true
		}
		if denied {
			terminal = true
			err = errAccessDenied
			// A state request sent before the refusal must not bring the
			// previous cards or pause back while cleanup is in progress.
			c.mu.Lock()
			c.supersedeGrantReadsLocked()
			c.forgetCardsLocked()
			if revoked {
				err = errDeviceRevoked
				c.cloudGrants = nil
				c.budgets, c.budgetCleanup = nil, nil
			}
			c.mu.Unlock()
		}
		if errors.Is(err, errDesktopBusy) {
			c.confirm = nil
			c.lifeMu.Unlock()
			return err
		}
		if errors.Is(err, errConfirmExpired) {
			if c.asking != nil || c.confirm != nil && c.askFirstLocked(d, c.confirm) {
				wait := c.redialAfter(backoff)
				backoff = time.Second
				c.lifeMu.Unlock()
				d.emit(DaemonEvent{Kind: "connection", State: "reconnecting", Detail: UserErrorText(oauth.SanitizeError(err))})
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(wait):
				}
				continue
			}
			if e := c.cleanupExpired(d, c.confirm, c.clock()); e != nil && !errors.Is(e, context.Canceled) {
				c.invalidate()
			}
			if c.desk.phase == "waiting_cleanup" {
				c.lifeMu.Unlock()
				return errDesktopBusy
			}
			c.lifeMu.Unlock()
			d.emit(DaemonEvent{Kind: "connection", State: "reconnecting", Detail: UserErrorText(oauth.SanitizeError(err))})
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			continue
		}
		// A replacement confirmation authorizes only the new grant. A
		// network failure before delivery cannot extend the displaced login.
		if !terminal && c.life.ReplacingGrant != "" && c.life.Op == nil {
			if e := c.cleanupFor(d, true, false); e != nil {
				c.lifeMu.Unlock()
				return e
			}
			if c.life.Op != nil {
				c.lifeMu.Unlock()
				return errDesktopBusy
			}
		}
		if terminal || len(c.life.Conflicts) != 0 {
			if errors.Is(err, errBudgetWait) {
				c.beginBudgetWait(s)
			} else if !errors.Is(err, errNoGrant) {
				c.life.BudgetWait = nil
			}
			if errors.Is(err, errReturning) {
				c.queueReturn(d.CurrentState(), "user_return")
				c.life.TargetGrant = nil
			}
			if (errors.Is(err, errVerdict) || errors.Is(err, errNotNow)) && len(c.life.Conflicts) == 0 || denied || budgetStop {
				c.life.TargetGrant = nil
			}
			c.moved = 0
			if errors.Is(err, errMoved) && !denied && len(c.life.Conflicts) == 0 {
				c.moved = epoch
			}
			c.desk.follow = errors.Is(err, errVerdict) && !denied && (c.followsLocked() || c.moved != 0)
			c.desk.followAt = c.clock().mono
			// An outdated server says nothing about the grant.
			// A terminal connection error (e.g. TLS failure) does not end hosting.
			ended := revoked || s.wiped || errors.Is(err, errNoGrant) || errors.Is(err, errReturning)
			if e := c.cleanupFor(d, terminal && status != 404, ended); e != nil {
				err = e
			}
			// The existing revoked notification asserts that local cleanup
			// finished. A blocked cleanup must keep its own recovery prompt.
			restored := errors.Is(err, errDeviceRevoked) && c.life.Op == nil && len(c.life.Conflicts) == 0 && !c.invalidLife
			// If cleanup was refused by the user, let retry/app-exit drive the
			// return instead of immediately re-prompting via returnRequests.
			triggerReturn := errors.Is(err, errReturning) && c.life.Op == nil && c.desk.phase != "waiting_cleanup"
			c.lifeMu.Unlock()
			if triggerReturn {
				select {
				case c.returnRequests <- epoch:
				default:
				}
			}
			if restored {
				d.emit(DaemonEvent{Kind: "revoked", Detail: errDeviceRevoked.Error()})
			} else if denied {
				d.emit(DaemonEvent{Kind: "cert_expired"})
			}
			return err
		}
		// The deadline loop must also be able to interrupt a retry delay:
		// the ordinary backoff can outlast the entire verification window.
		retry, wake := context.WithTimeout(ctx, c.redialAfter(backoff))
		if c.asking != nil {
			// If the login has to go, ChatGPT waits a moment for the server. Do not
			// come back only after that.
			backoff = time.Second
		}
		c.cancelStream = wake
		c.lifeMu.Unlock()
		d.emit(DaemonEvent{Kind: "connection", State: "reconnecting", Detail: UserErrorText(oauth.SanitizeError(err))})
		<-retry.Done()
		wake()
		c.lifeMu.Lock()
		c.cancelStream = nil
		c.lifeMu.Unlock()
	}
	return ctx.Err()
}

func (s *v2Stream) exchange(ctx context.Context, out hub.AgentMessage, kind string) (hub.ServerMessage, sentAt, error) {
	out.ReqID = rand.Text()
	sent := s.core.clock()
	ctx, cancel := context.WithTimeout(ctx, s.d.heartbeatTimeout())
	defer cancel()
	if out.Type == "verify" || out.Type == "allocate" {
		out.BudgetCapable = s.core.usage != nil
		out.BudgetResumeID = s.resumeID
	}
	var frame any = out
	if out.Type == "verify" {
		frame = map[string]any{"type": out.Type, "reqId": out.ReqID, "grantId": out.GrantID, "mode": out.Mode, "intent": out.Intent, "generation": out.Generation, "deviceSeq": out.DeviceSeq, "acceptChanges": true, "budgetCapable": out.BudgetCapable}
		if out.BudgetResumeID != "" {
			frame.(map[string]any)["budgetResumeId"] = out.BudgetResumeID
		}
		if out.Intent == "replace" {
			frame.(map[string]any)["previousGrantId"] = out.PreviousGrantID
			frame.(map[string]any)["accountId"] = out.AccountID
		}
	}
	if err := wsjson.Write(ctx, s.conn, frame); err != nil {
		return hub.ServerMessage{}, sent, err
	}
	for {
		var m hub.ServerMessage
		var err error
		if s.readFrame != nil {
			m, err = s.readFrame(ctx)
		} else {
			m, err = readV2(ctx, s.conn)
		}
		if err != nil {
			return m, sent, err
		}
		if m.Type == "welcome" && (m.DeviceID != s.cfg.DeviceID || s.cfg.TenantID != "" && m.TenantID != s.cfg.TenantID) {
			return m, sent, errVerdict
		}
		if m.Type == "welcome" || m.Type == "ping" || m.Type == "grants_updated" {
			continue
		}
		if s.change != nil && m.Type == "heartbeat_ack" && m.ConnID == s.verified.ConnID && sameGrant(s.verified, m) && m.Decision == "active" {
			continue
		}
		if m.ReqID != out.ReqID || m.Type != kind {
			return m, sent, errVerdict
		}
		if kind != "upload_ack" && (m.DeviceID != s.cfg.DeviceID || s.cfg.TenantID != "" && m.TenantID != s.cfg.TenantID || s.target.TenantID != "" && m.TenantID != s.target.TenantID || m.DeviceSeq < out.DeviceSeq) {
			return m, sent, errVerdict
		}
		if (kind == "verify_result" || kind == "activated") && m.GrantID == out.GrantID && closedDecision(m.Decision) {
			s.core.retireCloudGrant(ctx, s.d, m.GrantID)
		}
		return m, sent, nil
	}
}

func (s *v2Stream) handshake(ctx context.Context, selected string) error {
	c, d := s.core, s.d
	st := d.CurrentState()
	interactive := s.target.GrantID == ""
	q := hub.AgentMessage{Type: "verify", Intent: "resume", GrantID: s.target.GrantID, Mode: s.target.Mode, Generation: st.Generation, DeviceSeq: st.DeviceSeq}
	if interactive {
		q.Intent = "interactive"
		q.GrantID = selected
	}
	if !interactive && (s.target.ServerURL != s.cfg.ServerURL || s.target.DeviceID != s.cfg.DeviceID) {
		return errVerdict
	}
	if p := s.firstLease; p != nil && st.GrantID != p.grant {
		q.Generation = p.generation
		q.DeviceSeq = p.seq
	}
	if m := s.change; m != nil {
		q.Intent = "replace"
		q.PreviousGrantID = m.PreviousGrantID
		q.AccountID = m.AccountID
		q.DeviceSeq = m.DeviceSeq
	}
	v, _, err := s.exchange(ctx, q, "verify_result")
	if err != nil {
		return err
	}
	if s.change != nil && !sameGrant(*s.change, v) {
		return errVerdict
	}
	if s.resumeID != "" && v.Decision != "none" && v.Mode != "share" {
		return errVerdict
	}
	if v.Decision == "returning" && v.GrantID == st.GrantID {
		return errReturning
	}
	if interactive && (v.Decision == "none" || v.Mode == "lease" && st.GrantID != v.GrantID && v.Decision == "active") {
		if err = s.allowed(ctx); err != nil {
			return err
		}
		v, _, err = s.exchange(ctx, hub.AgentMessage{Type: "allocate", GrantID: selected, DeviceSeq: v.DeviceSeq}, "verify_result")
		if err != nil {
			return err
		}
		if selected == "" && v.Decision == "none" {
			// Nothing to assign automatically: show the selectable list.
			c.triggerGrantsRefresh()
			return errNoGrant
		}
	}
	if s.resumeID != "" && v.Mode != "share" {
		return errVerdict
	}
	if !interactive && s.change == nil && v.Decision == "none" && v.Moved && v.GrantID == q.GrantID && st.GrantID == q.GrantID && st.Mode == store.GrantShare {
		return errMoved
	}
	if v.Decision != "active" || v.Generation <= 0 || v.GrantID == "" || v.AccountID == "" || v.Mode != "lease" && v.Mode != "share" || q.GrantID != "" && q.GrantID != v.GrantID || q.Mode != "" && q.Mode != v.Mode || st.Mode == "lease" && st.GrantID != "" && st.GrantID != v.GrantID || st.GrantID == v.GrantID && st.AccountID != v.AccountID {
		return errVerdict
	}
	c.lifeMu.Lock()
	refused := c.refuses(v.AccountID, st)
	c.lifeMu.Unlock()
	if refused {
		return errNotNow
	}
	if v.Mode == "lease" && st.GrantID == v.GrantID {
		if st.OfflineWiped && !d.validateReturn(st, st.Generation) {
			return errVerdict
		}
		if st.Generation > v.Generation {
			if err = s.allowed(ctx); err != nil {
				return err
			}
			var upload hub.AgentMessage
			d.serial(func() {
				if d.pendingUpload != nil {
					upload = *d.pendingUpload
				}
			})
			if upload.Type != "rt_upload" || upload.Generation != st.Generation || upload.AccountID != v.AccountID || upload.GrantID != v.GrantID || hashToken(upload.RefreshToken) != st.LastRTHash {
				return errVerdict
			}
			upload.Type = "sync_upload"
			upload.DeviceSeq = v.DeviceSeq
			ack, _, e := s.exchange(ctx, upload, "upload_ack")
			if e != nil {
				return e
			}
			if !ack.OK || ack.Generation != upload.Generation || ack.GrantID != v.GrantID || ack.AccountID != v.AccountID {
				return errVerdict
			}
			q.DeviceSeq = v.DeviceSeq
			again, _, e := s.exchange(ctx, q, "verify_result")
			if e != nil {
				return e
			}
			if again.Decision != "active" || again.Mode != v.Mode || again.GrantID != v.GrantID || again.AccountID != v.AccountID || again.TenantID != v.TenantID {
				return errVerdict
			}
			v = again
		}
		if st.Generation != v.Generation {
			return errVerdict
		}
	} else if v.Mode == "lease" && !interactive {
		p := s.firstLease
		if p == nil || p.epoch != s.epoch || p.grant != v.GrantID || p.account != v.AccountID || p.generation != v.Generation || p.seq != v.DeviceSeq {
			return errVerdict
		}
	}
	if v.EndsAt != "" {
		end, err := time.Parse(time.RFC3339, v.EndsAt)
		server, _ := time.Parse(time.RFC3339, v.ServerTime)
		if err != nil || !end.After(server) {
			return errVerdict
		}
	}
	if err = s.allowed(ctx); err != nil {
		return err
	}
	req := hub.AgentMessage{Type: "activate", GrantID: v.GrantID, AccountID: v.AccountID, Mode: v.Mode, DeviceSeq: v.DeviceSeq, Generation: v.Generation}
	ack, sent, err := s.exchange(ctx, req, "activated")
	if err != nil {
		return err
	}
	if !sameGrant(v, ack) || ack.Generation != v.Generation || s.change != nil && s.change.ConnID != ack.ConnID {
		return errVerdict
	}
	a, err := confirmed(ack, sent)
	if err != nil {
		return err
	}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if !s.current(ctx) {
		return errVerdict
	}
	now := c.clock()
	if c.confirm != nil && !c.confirm.valid(now) {
		return errConfirmExpired
	}
	if !a.valid(now) {
		if a.ended(now) {
			return errVerdict
		}
		return errConfirmExpired
	}
	if s.checkHomes() != nil {
		return errVerdict
	}
	if v.Mode == "lease" && st.GrantID == v.GrantID {
		// Verification is authoritative for this exact generation. Retire
		// the restricted upload before restoring a parked login.
		d.serial(func() {
			if d.pendingUpload != nil && d.pendingUpload.Type == "rt_upload" && d.pendingUpload.Generation == ack.Generation {
				err = d.clearPending()
			}
		})
		if err != nil {
			return errVerdict
		}
	}
	c.pauseUsage(ack.GrantID)
	s.verified = ack
	s.resumeID = ""
	c.confirm = a
	c.answeredLocked()
	c.upgradeRequired = false
	c.life.TargetGrant = &TargetGrant{s.cfg.ServerURL, ack.TenantID, ack.DeviceID, ack.GrantID, ack.Mode}
	c.life.ReplacingGrant = ""
	if st.Mode == "share" && !st.OfflineWiped && st.GrantID != ack.GrantID {
		c.life.ReplacingGrant = st.GrantID
	}
	c.mu.Lock()
	c.cfg.TenantID = ack.TenantID
	err = c.saveConfigLocked()
	c.mu.Unlock()
	if err != nil || c.saveLife() != nil {
		return errVerdict
	}
	return nil
}
func sameGrant(v, m hub.ServerMessage) bool {
	return m.DeviceID == v.DeviceID && m.TenantID == v.TenantID && m.GrantID == v.GrantID && m.AccountID == v.AccountID && m.DeviceSeq == v.DeviceSeq && m.Mode == v.Mode
}

func closedDecision(decision string) bool {
	return decision == "revoked" || decision == "lost" || decision == "returning"
}

func (s *v2Stream) active(ctx context.Context) error {
	c, d, v := s.core, s.d, s.verified
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		msg hub.ServerMessage
		err error
	}
	frames := make(chan result)
	go func() {
		for {
			m, err := readV2(ctx, s.conn)
			select {
			case <-ctx.Done():
				return
			case frames <- result{m, err}:
			}
			if err != nil {
				return
			}
		}
	}()
	// There is only one websocket reader, including during re-verification.
	s.readFrame = func(ctx context.Context) (hub.ServerMessage, error) {
		select {
		case <-ctx.Done():
			return hub.ServerMessage{}, ctx.Err()
		case r := <-frames:
			return r.msg, r.err
		}
	}
	beat := time.NewTicker(d.HeartbeatSec)
	defer beat.Stop()
	watch := time.NewTicker(d.WatchPeriod)
	defer watch.Stop()
	// File transitions may spend seconds waiting for a graceful quit. Keep
	// this loop reading: a revoke/stop must cancel an in-flight installation.
	type applied struct {
		ack hub.AgentMessage
		err error
	}
	// Do not let heartbeats for a new grant keep a displaced login on
	// disk indefinitely when the corresponding push never arrives.
	deliveryDeadline := func() <-chan time.Time {
		st := d.CurrentState()
		if st.Mode == "share" && st.GrantID != "" && st.GrantID != v.GrantID && !st.OfflineWiped {
			return time.After(d.heartbeatTimeout())
		}
		return nil
	}
	delivery := deliveryDeadline()
	var applying chan applied
	var abort context.CancelFunc
	var queued *hub.ServerMessage
	startApply := func(m hub.ServerMessage) {
		child, stop := context.WithCancel(ctx)
		abort = stop
		done := make(chan applied, 1)
		applying = done
		go func() {
			var ack hub.AgentMessage
			var err error
			if m.Login == store.LoginDevice {
				err = c.cards.fill(child, &m)
			}
			if err == nil {
				ack, err = s.apply(child, m)
			}
			done <- applied{ack, err}
		}()
	}
	cancelApply := func() {
		if applying != nil {
			abort()
			<-applying
			applying = nil
		}
		queued = nil
	}
	defer cancelApply()
	var req, uploadID string
	var sent sentAt
	var timeout <-chan time.Time
	send := func(out hub.AgentMessage) error {
		out.DeviceSeq = v.DeviceSeq
		wctx, stop := context.WithTimeout(ctx, d.heartbeatTimeout())
		defer stop()
		return wsjson.Write(wctx, s.conn, out)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return context.DeadlineExceeded
		case <-delivery:
			return context.DeadlineExceeded
		case a := <-applying:
			abort()
			applying = nil
			if errors.Is(a.err, errDesktopBusy) || errors.Is(a.err, errConfirmExpired) || errors.Is(a.err, errCardTokens) || errors.Is(a.err, errNotNow) {
				return a.err
			}
			if a.err != nil {
				return errVerdict
			}
			if err := send(a.ack); err != nil {
				return err
			}
			if queued != nil {
				startApply(*queued)
				queued = nil
			}
		case <-beat.C:
			c.lifeMu.Lock()
			cur := s.current(ctx)
			valid := cur && c.confirm.valid(c.clock())
			c.lifeMu.Unlock()
			if !cur {
				return errVerdict
			}
			if !valid {
				return errConfirmExpired
			}
			req = rand.Text()
			sent = c.clock()
			timeout = time.After(d.heartbeatTimeout())
			if err := send(hub.AgentMessage{Type: "heartbeat", ReqID: req, GrantID: v.GrantID, AccountID: v.AccountID, Mode: v.Mode, Generation: d.CurrentState().Generation}); err != nil {
				return err
			}
		case <-d.pullV2:
			if err := s.allowed(ctx); err != nil {
				return err
			}
			if v.Mode == "share" {
				if err := send(hub.AgentMessage{Type: "pull_request", GrantID: v.GrantID, AccountID: v.AccountID, Generation: d.CurrentState().Generation}); err != nil {
					return err
				}
			}
		case <-watch.C:
			if applying != nil {
				continue
			}
			if v.Mode == "share" {
				st := d.CurrentState()
				if !st.OfflineWiped && st.GrantID == v.GrantID {
					c.lifeMu.Lock()
					cur := s.current(ctx)
					valid := cur && c.confirm.valid(c.clock())
					filesOK := valid && c.verifyFiles(d) == nil
					c.lifeMu.Unlock()
					if !cur {
						return errVerdict
					}
					if !valid {
						return errConfirmExpired
					}
					if !filesOK {
						return errVerdict
					}
				}
				continue
			}
			if d.CurrentState().OfflineWiped {
				continue
			}
			msg, err := s.rotation(ctx)
			if err != nil {
				if errors.Is(err, errConfirmExpired) {
					return errConfirmExpired
				}
				return errVerdict
			}
			if msg != nil {
				uploadID = rand.Text()
				msg.ReqID = uploadID
				if err := send(*msg); err != nil {
					return err
				}
			}
		case r := <-frames:
			if r.err != nil {
				return r.err
			}
			m := r.msg
			switch m.Type {
			case "heartbeat_ack":
				if req == "" || m.ReqID != req || m.ConnID != v.ConnID {
					continue
				}
				if m.GrantID == v.GrantID && m.DeviceID == v.DeviceID && m.TenantID == v.TenantID && m.DeviceSeq >= v.DeviceSeq && closedDecision(m.Decision) {
					c.retireCloudGrant(ctx, d, v.GrantID)
				}
				if m.Decision == "returning" && m.GrantID == v.GrantID {
					return errReturning
				}
				if !sameGrant(v, m) || m.Generation < v.Generation {
					if closedDecision(m.Decision) {
						return errVerdict
					}
					return errAskAgain
				}
				next, err := confirmed(m, sent)
				c.lifeMu.Lock()
				now := c.clock()
				cur := s.current(ctx)
				confirmValid := cur && c.confirm.valid(now)
				nextValid := err == nil && next.valid(now)
				timely := now.wall.Sub(sent.wall) < d.heartbeatTimeout() && now.mono.Sub(sent.mono) < d.heartbeatTimeout()
				ended := cur && err == nil && next.ended(now)
				switch {
				case ended && c.asking == nil:
					// The answer took longer than the time it had left. It cannot
					// confirm anything, but its deadline replaces the older one.
					c.confirm = next
				case err == nil && confirmValid && nextValid && timely:
					c.confirm = next
					s.extendUsage()
				case err == nil && c.life.Epoch == s.epoch:
					// The deadline loop may have moved the last confirmation
					// into a new check or a deferred cleanup in the meantime.
					if a := cmp.Or(c.lastConfirmed(), c.desk.waitConfirm); a != nil && a.grantID == next.grantID && !a.sent.mono.After(next.sent.mono) {
						a.supersede(next)
					}
				}
				c.lifeMu.Unlock()
				if err != nil || !cur {
					return errVerdict
				}
				if ended || !confirmValid {
					return errConfirmExpired
				}
				if !nextValid || !timely {
					return context.DeadlineExceeded
				}
				req = ""
				timeout = nil
			case "token_push", "grant_state":
				delivery = nil
				if applying != nil {
					if m.GrantID != v.GrantID || m.Mode != v.Mode || m.DeviceSeq != v.DeviceSeq || m.AccountID != v.AccountID {
						return errVerdict
					}
					if queued == nil || m.Generation >= queued.Generation {
						queued = &m
					}
				} else {
					startApply(m)
				}
			case "upload_ack":
				if m.ReqID == uploadID && uploadID != "" && m.OK && m.GrantID == v.GrantID && m.AccountID == v.AccountID {
					c.lifeMu.Lock()
					if s.current(ctx) {
						d.serial(func() {
							if d.pendingUpload != nil && d.pendingUpload.Generation == m.Generation {
								_ = d.clearPending()
							}
						})
					}
					c.lifeMu.Unlock()
				}
			case "grant_changed":
				if m.DeviceSeq <= v.DeviceSeq {
					continue
				}
				if m.ConnID != v.ConnID || m.DeviceID != v.DeviceID || m.TenantID != v.TenantID || m.PreviousGrantID != v.GrantID || v.Mode != m.Mode || m.AccountID == "" || m.GrantID == "" || (v.GrantID == m.GrantID && v.AccountID != m.AccountID) {
					return errVerdict
				}
				if v.Mode == "share" && m.GrantID != v.GrantID {
					c.retireCloudGrant(ctx, d, v.GrantID)
				}
				cancelApply()
				if v.Mode == "lease" {
					if v.GrantID != m.GrantID {
						return errVerdict
					}
					// Resume the same lease on a fresh stream so outstanding restricted
					// uploads are reconciled by the ordinary generation checks.
					return errors.New("正在重新核验独占授权")
				}
				s.target = TargetGrant{s.cfg.ServerURL, m.TenantID, m.DeviceID, m.GrantID, m.Mode}
				s.change = &m
				if err := s.handshake(ctx, ""); err != nil {
					if errors.Is(err, errConfirmExpired) || errors.Is(err, errNotNow) {
						return err
					}
					if v.GrantID == m.GrantID && !errors.Is(err, errVerdict) && !errors.Is(err, errReturning) {
						return err // Only the connection failed. It is still the same grant.
					}
					return errVerdict
				}
				s.change = nil
				v = s.verified
				delivery = deliveryDeadline()
				req, uploadID, timeout = "", "", nil
				d.emit(DaemonEvent{Kind: "grants_updated"})
			case "grants_updated":
				d.emit(DaemonEvent{Kind: "grants_updated"})
			case "lease_return":
				if m.GrantID == v.GrantID && (m.DeviceSeq == 0 || m.DeviceSeq >= v.DeviceSeq) {
					c.retireCloudGrant(ctx, d, v.GrantID)
					return errReturning
				}
			case "wipe":
				if m.GrantID == v.GrantID && (m.DeviceSeq == 0 || m.DeviceSeq >= v.DeviceSeq) {
					c.retireCloudGrant(ctx, d, v.GrantID)
					s.wiped = true
					if v.Mode == "share" && m.DeviceSeq > 0 {
						switch m.Reason {
						case "budget_wait":
							s.waitID = m.ReqID
							return errBudgetWait
						case "budget_exhausted":
							return errBudgetExhausted
						case "budget_unavailable":
							return errBudgetUnavailable
						}
					}
					return errVerdict
				}
			case "revoked":
				return errDeviceRevoked
			case "error":
				return errAskAgain
			}
		}
	}
}

// Apply only the activated grant, after checking the entire group again.
// Keep an op until the final local state rename so recovery can undo a
// partially published push without replaying it.
func (s *v2Stream) apply(ctx context.Context, m hub.ServerMessage) (hub.AgentMessage, error) {
	c, d, v := s.core, s.d, s.verified
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	var ack hub.AgentMessage
	if !s.current(ctx) {
		return ack, errVerdict
	}
	if !c.confirm.valid(c.clock()) {
		return ack, errConfirmExpired
	}
	if c.confirm.connID != v.ConnID || m.GrantID != v.GrantID || m.Mode != v.Mode || m.AccountID != v.AccountID || m.DeviceSeq != v.DeviceSeq || m.Generation < c.confirm.generation || !c.confirm.shorten(m.EndsAt) {
		return ack, errVerdict
	}
	if now := c.clock(); !c.confirm.valid(now) {
		if c.confirm.ended(now) {
			return ack, errVerdict
		}
		return ack, errConfirmExpired
	}
	if s.checkHomes() != nil {
		return ack, errVerdict
	}
	st := d.CurrentState()
	if m.Mode == "lease" {
		if m.Generation != c.confirm.generation {
			return ack, errVerdict
		}
		if st.GrantID == v.GrantID && !st.OfflineWiped {
			if st.Generation < m.Generation {
				return ack, errVerdict
			}
			if st.DeviceSeq != m.DeviceSeq || st.EndsAt != m.EndsAt {
				var err error
				d.serial(func() { d.state.DeviceSeq = m.DeviceSeq; d.state.updateMetadata(m); err = d.saveLocalStateLocked() })
				if err != nil {
					return ack, err
				}
			}
			s.activateUsage(d.CurrentState())
			return hub.AgentMessage{Type: "ack", OK: true, Generation: st.Generation, GrantID: st.GrantID, AccountID: st.AccountID}, nil
		}
		if d.offlinePark == nil && (m.Type == "grant_state" || m.AccessToken == "" || !validLeasePush(m)) {
			return ack, errVerdict
		}
		if d.offlinePark == nil && (m.RefreshToken == "" || m.RefreshToken == vault.PlaceholderRefreshToken) {
			return ack, errVerdict
		}
	} else if m.Type != "token_push" || m.AccessToken == "" {
		return ack, errVerdict
	}
	installed := st.GrantID == m.GrantID && st.AccountID == m.AccountID && st.Mode == m.Mode && !st.OfflineWiped && !st.ReturnWiped
	if !installed {
		if st.Mode == "lease" && st.GrantID != "" && st.GrantID != m.GrantID {
			return ack, errVerdict
		}
		// Moving on from a hosted login is part of hosting. Taking over again
		// by itself, say when the network returns, is not worth a task.
		hosted := st.GrantID != "" && !st.OfflineWiped && !st.ReturnWiped
		finish, err := c.enterDesktopLocked(ctx, "install", hosted || c.desk.chosen)
		if err != nil {
			if errors.Is(err, errDesktopBusy) && m.Mode == "lease" && m.GrantID != st.GrantID {
				c.desk.firstLease = &leaseDelivery{s.epoch, m.GrantID, m.AccountID, m.DeviceSeq, m.Generation}
			}
			return ack, err
		}
		defer finish()
		// The reader continues to process revocations while the app quits.
		if !s.current(ctx) {
			return ack, errVerdict
		}
		if !c.confirm.valid(c.clock()) {
			return ack, errConfirmExpired
		}
		if c.confirm.connID != v.ConnID || c.confirm.grantID != v.GrantID || m.Generation < c.confirm.generation || s.checkHomes() != nil {
			return ack, errVerdict
		}
		if st.GrantID != "" && st.GrantID != m.GrantID && !st.OfflineWiped {
			if err = c.restoreHomes(d, true, true, false); err != nil || !s.current(ctx) {
				return ack, errVerdict
			}
			if !c.confirm.valid(c.clock()) {
				return ack, errConfirmExpired
			}
		}
	}
	if c.refuses(m.AccountID, st) {
		return ack, errNotNow // since ChatGPT was asked to quit for it
	}
	if err := c.beginOp("applying", m.GrantID, d.Writer.Homes); err != nil {
		return ack, err
	}
	d.Writer.expected = c.life.Baselines
	defer func() { d.Writer.expected = nil }()
	var err error
	d.serial(func() {
		if m.Mode == "lease" && d.offlinePark != nil {
			d.state.DeviceSeq = m.DeviceSeq
			d.state.updateMetadata(m)
			err = d.restoreParkedLeaseLocked(m)
			ack = hub.AgentMessage{Type: "ack", OK: true, GrantID: m.GrantID, AccountID: m.AccountID, Generation: m.Generation}
		} else {
			d.state.PausedCloud = false
			ack, err = d.applyPush(m)
		}
	})
	if err != nil {
		return ack, err
	}
	if err = c.verifyFiles(d); err != nil {
		return ack, err
	}
	c.life.Op = nil
	// Another account is in use now, and the server may come back to these.
	c.life.NotNow = slices.DeleteFunc(c.life.NotNow, func(card string) bool { return card != m.AccountID })
	c.desk.firstLease = nil
	c.desk.chosen = false
	c.confirm.generation = m.Generation
	if err := c.saveLife(); err != nil {
		return ack, err
	}
	// A cleanup receipt describes only the previous installation, even
	// when this verified delivery reuses the same grant ID.
	c.mu.Lock()
	c.budgetCleanedGrant = ""
	c.mu.Unlock()
	s.activateUsage(d.CurrentState())
	return ack, nil
}

func validLeasePush(m hub.ServerMessage) bool {
	doc := CodexAuthFile{Tokens: CodexAuthTokens{IDToken: m.IDToken, AccessToken: m.AccessToken, RefreshToken: m.RefreshToken, AccountID: m.ChatGPTAccountID}}
	raw, _ := json.Marshal(doc)
	_, ui, account, ok := personalIdentity(raw)
	return ok && ui.ChatGPTUserID != "" && account != "" && (m.ChatGPTUserID == "" || m.ChatGPTUserID == ui.ChatGPTUserID)
}

func (s *v2Stream) rotation(ctx context.Context) (*hub.AgentMessage, error) {
	c, d := s.core, s.d
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if !s.current(ctx) {
		return nil, errVerdict
	}
	if !c.confirm.valid(c.clock()) {
		return nil, errConfirmExpired
	}
	st := d.CurrentState()
	if st.GrantID != s.verified.GrantID {
		return nil, nil
	}
	if c.verifyFiles(d) != nil {
		return nil, errVerdict
	}
	var msg *hub.AgentMessage
	var err error
	d.serial(func() { msg, err = d.scanLease("") })
	return msg, err
}
