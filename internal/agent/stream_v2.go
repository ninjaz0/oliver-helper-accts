package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

var errVerdict = errors.New("无法核准当前授权，已暂停托管")

// errNoGrant ends an interactive start without a chosen account when the
// server has nothing to assign automatically (e.g. a pool_free tenant).
var errNoGrant = errors.New("暂无可自动分配的云端账号，请在下方选择可用账号或联系管理员")
var errReturning = errors.New("授权需要归还")

type sentAt struct{ wall, mono time.Time }

func (c *Core) clock() sentAt { return sentAt{c.Now().Round(0), c.NowMono()} }

// Process-local authorization. Neither persisted contact timestamps nor
// ordinary stream traffic can create or extend a confirmation.
type confirmation struct {
	connID                                   uint64
	reqID, grantID                           string
	deviceSeq, generation                    int64
	deadlineMono, deadlineWall, serverEndsAt time.Time
	last                                     sentAt
	sent                                     sentAt
	serverTime                               time.Time
}

func confirmed(m hub.ServerMessage, send sentAt) (*confirmation, error) {
	server, err := time.Parse(time.RFC3339, m.ServerTime)
	if err != nil || m.Decision != "active" || m.ConnID == 0 || m.ReqID == "" || m.DeviceSeq < 0 {
		return nil, errVerdict
	}
	a := &confirmation{connID: m.ConnID, reqID: m.ReqID, grantID: m.GrantID, deviceSeq: m.DeviceSeq, generation: m.Generation, sent: send, last: send, serverTime: server, deadlineMono: send.mono.Add(120 * time.Second), deadlineWall: send.wall.Add(120 * time.Second)}
	if !a.shorten(m.EndsAt) {
		return nil, errVerdict
	}
	return a, nil
}
func (a *confirmation) shorten(ends string) bool {
	if ends == "" {
		return true
	}
	end, err := time.Parse(time.RFC3339, ends)
	if err != nil || !end.After(a.serverTime) {
		return false
	}
	a.serverEndsAt = end
	if deadline := a.sent.wall.Add(end.Sub(a.serverTime)); deadline.Before(a.deadlineWall) {
		a.deadlineWall = deadline
		a.deadlineMono = a.sent.mono.Add(end.Sub(a.serverTime))
	}
	return true
}
func (a *confirmation) valid(now sentAt) bool {
	if a == nil || now.wall.Before(a.last.wall) || now.mono.Before(a.last.mono) {
		return false
	}
	a.last = now
	return now.wall.Before(a.deadlineWall) && now.mono.Before(a.deadlineMono)
}

func (c *Core) deadlineLoop(ctx context.Context) {
	if c.LegacyV1 {
		return
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		c.lifeMu.Lock()
		expired := c.confirm != nil && !c.confirm.valid(c.clock())
		if expired {
			c.freezeUsage()
			if c.cancelStream != nil {
				c.cancelStream()
			}
			c.mu.Lock()
			d := c.daemon
			c.mu.Unlock()
			if err := c.cleanup(d); err != nil {
				c.invalidate()
			}
		}
		c.lifeMu.Unlock()
		if expired {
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
	core     *Core
	d        *Daemon
	epoch    uint64
	cfg      UIConfig
	conn     *websocket.Conn
	target   TargetGrant
	verified hub.ServerMessage
}

func (s *v2Stream) current(ctx context.Context) bool {
	return ctx.Err() == nil && s.core.life.Epoch == s.epoch && s.core.permitted()
}
func (s *v2Stream) allowed(ctx context.Context) error {
	c := s.core
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if !s.current(ctx) || c.confirm != nil && !c.confirm.valid(c.clock()) {
		return errVerdict
	}
	return c.checkHomes(s.d)
}

func (c *Core) runV2(ctx context.Context, d *Daemon, selected string, epoch uint64) error {
	if d.loadErr != nil {
		return d.loadErr
	}
	for backoff := time.Second; ctx.Err() == nil; backoff = min(backoff*2, 30*time.Second) {
		s := &v2Stream{core: c, d: d, epoch: epoch}
		c.lifeMu.Lock()
		if !s.current(ctx) {
			c.lifeMu.Unlock()
			return errVerdict
		}
		c.mu.Lock()
		s.cfg = c.cfg
		c.mu.Unlock()
		if t := c.life.TargetGrant; t != nil {
			s.target = *t
		}
		streamCtx, cancel := context.WithCancel(ctx)
		c.cancelStream = cancel
		c.lifeMu.Unlock()
		d.emit(DaemonEvent{Kind: "connection", State: "connecting"})
		dial, stop := context.WithTimeout(streamCtx, 15*time.Second)
		opts := &websocket.DialOptions{HTTPClient: d.HTTPClient}
		if d.BearerToken != "" {
			opts.HTTPHeader = http.Header{"Authorization": {"Bearer " + d.BearerToken}}
		}
		conn, res, err := websocket.Dial(dial, d.ServerURL+"/agent/v2/stream", opts)
		stop()
		if err == nil {
			conn.SetReadLimit(1 << 20)
			s.conn = conn
			err = s.handshake(streamCtx, selected)
			if err == nil {
				backoff = time.Second
				d.emit(DaemonEvent{Kind: "connection", State: "online"})
				err = s.active(streamCtx)
			}
			conn.CloseNow()
		}
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		terminal := errors.Is(err, errVerdict) || errors.Is(err, errReturning) || errors.Is(err, errNoGrant)
		var status int
		if res != nil {
			status = res.StatusCode
		}
		cert := status == 401 || status == 403 || websocket.CloseStatus(err) == hub.CloseCodeCertExpired || websocket.CloseStatus(err) == hub.CloseCodeDeviceRevoked
		c.lifeMu.Lock()
		c.cancelStream = nil
		if c.life.Epoch != epoch {
			c.lifeMu.Unlock()
			return errVerdict
		}
		if status == 404 {
			c.upgradeRequired = true
			err = errors.New(oldServer)
			terminal = true
		}
		if cert {
			terminal = true
			err = certExpiredError()
		}
		if terminal || len(c.life.Conflicts) != 0 {
			if errors.Is(err, errReturning) {
				c.queueReturn(d.CurrentState(), "user_return")
				c.life.TargetGrant = nil
			}
			if e := c.cleanup(d); e != nil {
				err = e
			}
			c.lifeMu.Unlock()
			if errors.Is(err, errReturning) {
				select {
				case c.returnRequests <- epoch:
				default:
				}
			}
			if cert {
				d.emit(DaemonEvent{Kind: "cert_expired"})
			}
			return err
		}
		c.lifeMu.Unlock()
		d.emit(DaemonEvent{Kind: "connection", State: "reconnecting", Detail: UserErrorText(oauth.SanitizeError(err))})
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}
	return ctx.Err()
}

func (s *v2Stream) exchange(ctx context.Context, out hub.AgentMessage, kind string) (hub.ServerMessage, sentAt, error) {
	out.ReqID = rand.Text()
	sent := s.core.clock()
	ctx, cancel := context.WithTimeout(ctx, s.d.heartbeatTimeout())
	defer cancel()
	var frame any = out
	if out.Type == "verify" {
		frame = map[string]any{"type": out.Type, "reqId": out.ReqID, "grantId": out.GrantID, "mode": out.Mode, "intent": out.Intent, "generation": out.Generation, "deviceSeq": out.DeviceSeq}
	}
	if err := wsjson.Write(ctx, s.conn, frame); err != nil {
		return hub.ServerMessage{}, sent, err
	}
	for {
		m, err := readV2(ctx, s.conn)
		if err != nil {
			return m, sent, err
		}
		if m.Type == "welcome" && (m.DeviceID != s.cfg.DeviceID || s.cfg.TenantID != "" && m.TenantID != s.cfg.TenantID) {
			return m, sent, errVerdict
		}
		if m.Type == "welcome" || m.Type == "ping" || m.Type == "grants_updated" {
			continue
		}
		if m.ReqID != out.ReqID || m.Type != kind {
			return m, sent, errVerdict
		}
		if kind != "upload_ack" && (m.DeviceID != s.cfg.DeviceID || s.cfg.TenantID != "" && m.TenantID != s.cfg.TenantID || s.target.TenantID != "" && m.TenantID != s.target.TenantID || m.DeviceSeq < out.DeviceSeq) {
			return m, sent, errVerdict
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
	v, _, err := s.exchange(ctx, q, "verify_result")
	if err != nil {
		return err
	}
	if v.Decision == "returning" && v.GrantID == st.GrantID {
		return errReturning
	}
	if interactive && (v.Decision == "none" || v.Mode == "lease" && st.GrantID != v.GrantID && v.Decision == "active") {
		if err = s.allowed(ctx); err != nil {
			return errVerdict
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
	if v.Decision != "active" || v.Generation <= 0 || v.GrantID == "" || v.AccountID == "" || v.Mode != "lease" && v.Mode != "share" || q.GrantID != "" && q.GrantID != v.GrantID || q.Mode != "" && q.Mode != v.Mode || st.Mode == "lease" && st.GrantID != "" && st.GrantID != v.GrantID || st.GrantID == v.GrantID && st.AccountID != v.AccountID {
		return errVerdict
	}
	if v.Mode == "lease" && st.GrantID == v.GrantID {
		if st.OfflineWiped && !d.validateReturn(st, st.Generation) {
			return errVerdict
		}
		if st.Generation > v.Generation {
			if err = s.allowed(ctx); err != nil {
				return errVerdict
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
		return errVerdict
	}
	if v.EndsAt != "" {
		end, err := time.Parse(time.RFC3339, v.EndsAt)
		server, _ := time.Parse(time.RFC3339, v.ServerTime)
		if err != nil || !end.After(server) {
			return errVerdict
		}
	}
	if err = s.allowed(ctx); err != nil {
		return errVerdict
	}
	req := hub.AgentMessage{Type: "activate", GrantID: v.GrantID, AccountID: v.AccountID, Mode: v.Mode, DeviceSeq: v.DeviceSeq, Generation: v.Generation}
	ack, sent, err := s.exchange(ctx, req, "activated")
	if err != nil {
		return err
	}
	if !sameGrant(v, ack) || ack.Generation != v.Generation {
		return errVerdict
	}
	a, err := confirmed(ack, sent)
	if err != nil {
		return err
	}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if !s.current(ctx) || !a.valid(c.clock()) || c.confirm != nil && !c.confirm.valid(c.clock()) || c.checkHomes(d) != nil {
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
	c.freezeUsage()
	s.verified = ack
	c.confirm = a
	c.upgradeRequired = false
	c.life.TargetGrant = &TargetGrant{s.cfg.ServerURL, ack.TenantID, ack.DeviceID, ack.GrantID, ack.Mode}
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
	beat := time.NewTicker(d.HeartbeatSec)
	defer beat.Stop()
	watch := time.NewTicker(d.WatchPeriod)
	defer watch.Stop()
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
		case <-beat.C:
			c.lifeMu.Lock()
			valid := s.current(ctx) && c.confirm.valid(c.clock())
			c.lifeMu.Unlock()
			if !valid {
				return errVerdict
			}
			req = rand.Text()
			sent = c.clock()
			timeout = time.After(d.heartbeatTimeout())
			if err := send(hub.AgentMessage{Type: "heartbeat", ReqID: req, GrantID: v.GrantID, AccountID: v.AccountID, Mode: v.Mode, Generation: d.CurrentState().Generation}); err != nil {
				return err
			}
		case <-d.pullV2:
			if s.allowed(ctx) != nil {
				return errVerdict
			}
			if v.Mode == "share" {
				if err := send(hub.AgentMessage{Type: "pull_request", GrantID: v.GrantID, AccountID: v.AccountID, Generation: d.CurrentState().Generation}); err != nil {
					return err
				}
			}
		case <-watch.C:
			if v.Mode == "share" {
				st := d.CurrentState()
				if !st.OfflineWiped && st.GrantID == v.GrantID {
					c.lifeMu.Lock()
					valid := s.current(ctx) && c.confirm.valid(c.clock()) && c.verifyFiles(d, false) == nil
					c.lifeMu.Unlock()
					if !valid {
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
				if m.Decision == "returning" && m.GrantID == v.GrantID {
					return errReturning
				}
				if !sameGrant(v, m) || m.Generation < v.Generation {
					return errVerdict
				}
				next, err := confirmed(m, sent)
				c.lifeMu.Lock()
				now := c.clock()
				valid := err == nil && s.current(ctx) && c.confirm.valid(now) && next.valid(now) && now.wall.Sub(sent.wall) < d.heartbeatTimeout() && now.mono.Sub(sent.mono) < d.heartbeatTimeout()
				if valid {
					c.confirm = next
					s.extendUsage()
				}
				c.lifeMu.Unlock()
				if !valid {
					return errVerdict
				}
				req = ""
				timeout = nil
			case "token_push", "grant_state":
				ack, err := s.apply(ctx, m)
				if err != nil {
					return errVerdict
				}
				if err = send(ack); err != nil {
					return err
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
			case "grants_updated":
				d.emit(DaemonEvent{Kind: "grants_updated"})
			case "lease_return":
				if m.GrantID == v.GrantID && (m.DeviceSeq == 0 || m.DeviceSeq >= v.DeviceSeq) {
					return errReturning
				}
			case "wipe":
				if m.GrantID == v.GrantID && (m.DeviceSeq == 0 || m.DeviceSeq >= v.DeviceSeq) {
					return errVerdict
				}
			case "revoked", "error":
				return errVerdict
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
	if !s.current(ctx) || !c.confirm.valid(c.clock()) || c.confirm.connID != v.ConnID || m.GrantID != v.GrantID || m.Mode != v.Mode || m.AccountID != v.AccountID || m.DeviceSeq != v.DeviceSeq || m.Generation < c.confirm.generation || !c.confirm.shorten(m.EndsAt) || !c.confirm.valid(c.clock()) || c.checkHomes(d) != nil {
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
			s.activateUsage(st)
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
	if err := c.verifyFiles(d, false); err != nil {
		return ack, err
	}
	c.life.Op = nil
	c.confirm.generation = m.Generation
	if err := c.saveLife(); err != nil {
		return ack, err
	}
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
	if !s.current(ctx) || !c.confirm.valid(c.clock()) {
		return nil, errVerdict
	}
	st := d.CurrentState()
	if st.GrantID != s.verified.GrantID {
		return nil, nil
	}
	if c.verifyFiles(d, false) != nil {
		return nil, errVerdict
	}
	var msg *hub.AgentMessage
	var err error
	d.serial(func() { msg, err = d.scanLease("") })
	return msg, err
}
