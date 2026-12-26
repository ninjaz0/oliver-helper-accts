package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/hub"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type helloParams struct {
	SchemaVersion   int             `json:"schemaVersion"`
	ProtocolVersion int             `json:"protocolVersion"`
	ClientType      string          `json:"clientType"`
	ClientBuild     json.RawMessage `json:"clientBuild"`
	SessionParent   bool            `json:"sessionParent"`
}

func (c *Core) hello(raw json.RawMessage) (any, error) {
	var p helloParams
	if json.Unmarshal(raw, &p) != nil {
		return nil, errors.New("握手参数无效")
	}
	return handshake(c.HostMode, p.ProtocolVersion, p.SchemaVersion), nil
}
func (c *Core) permitted() bool {
	return (c.HostMode != "session" || c.parent.Load()) && !c.invalidLife && !c.updateLocked && len(c.life.Quit) == 0 && len(c.life.Conflicts) == 0 && c.life.PendingReturn == nil && c.life.Op == nil &&
		(c.life.Intent == "auto" || c.life.Intent == "session" && (c.HostMode == "embedded" || c.HostMode == "session" && c.parent.Load()))
}
func (c *Core) canResume(cfg UIConfig) bool {
	// A parent belongs to this process only. A session on disk from a
	// previous UI is never enough to resume on a new login.
	if c.HostMode == "session" || c.life.Intent == "session" {
		return false
	}
	return c.permitted() && c.life.TargetGrant.belongs(cfg)
}

// belongs reports a target that was chosen with the login of these settings.
func (t *TargetGrant) belongs(cfg UIConfig) bool {
	return t != nil && t.ServerURL == cfg.ServerURL && t.TenantID != "" && (cfg.TenantID == "" || cfg.TenantID == t.TenantID) && t.DeviceID != "" && t.DeviceID == cfg.DeviceID && t.GrantID != "" && (t.Mode == "share" || t.Mode == "lease")
}

// usableLocked reports a core that is read-only or not attached yet. The
// caller holds lifeMu.
func (c *Core) usableLocked() error {
	if c.invalidLife {
		return errors.New(badState)
	}
	if c.upgradeRequired {
		return errors.New(oldServer)
	}
	if c.HostMode == "session" && !c.parent.Load() {
		return ErrCoreNotReady
	}
	return nil
}

// awaitDesktop waits for a change of the login that is just being made, for
// example because the server has ended the grant. It is over in a moment, and
// nobody would repeat what was refused because of it. Called with opMu held, which
// such a change does not need.
func (c *Core) awaitDesktop(ctx context.Context) {
	for until := time.Now().Add(20*time.Second + desktopStart); time.Now().Before(until); {
		c.lifeMu.Lock()
		phase := c.desk.phase
		c.lifeMu.Unlock()
		if phase != "cleanup" && phase != "install" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// signOutError: the login goes back by itself once ChatGPT has quit, but the
// computer does not sign out by itself then.
func signOutError(method string, err error) error {
	if (method == "logout" || method == "reset_identity") && errors.Is(err, errDesktopBusy) {
		return errors.New("请先退出 ChatGPT，再退出登录")
	}
	return err
}

// desktopWaits reports that a change of the login waits for ChatGPT to quit.
func (c *Core) desktopWaits() bool {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	return strings.HasPrefix(c.desk.phase, "waiting_")
}

func (c *Core) allowChange(method string) error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if err := c.usableLocked(); err != nil && !(isUpdateMethod(method) && !errors.Is(err, ErrCoreNotReady)) {
		return err
	}
	switch method {
	case "retry_desktop", "prepare_update", "set_update_lock":
		return nil
	case "stop_hosting", "retry_pending_return", "resolve_conflict", "set_hosting_intent", "prepare_shutdown", "disconnect", "update_preferences":
		return nil
	}
	// Signing out ends hosting, and that settles a conflict, see releases.
	if len(c.life.Conflicts) > 0 && method != "logout" && method != "reset_identity" {
		return errors.New(changedLogin)
	}
	busy := c.desk.phase != "" && c.desk.phase != "open_failed"
	if c.life.PendingReturn != nil && !(busy && (method == "logout" || method == "reset_identity")) {
		return errors.New(pendingHint)
	}
	if busy {
		return errDesktopBusy
	}
	if method == "login" {
		c.mu.Lock()
		d := c.daemon
		c.mu.Unlock()
		if c.life.TargetGrant != nil || d.CurrentState().GrantID != "" {
			return errors.New("请先停止托管")
		}
	}
	return nil
}
func (c *Core) clearChoice(release bool) error {
	c.lifeMu.Lock()
	c.life.Epoch++
	c.life.TargetGrant = nil
	c.life.ExclusiveHold, c.life.Quit = true, nil // That says more.
	if release {                                  // they sign out, and the cards are theirs
		c.life.NotNow = nil
	}
	err := c.saveLife()
	c.lifeMu.Unlock()
	if err != nil {
		return err
	}
	return c.prepareShutdownFor(true, release)
}
func (c *Core) selectCloud(id string) (any, error) {
	c.lifeMu.Lock()
	allowed := c.permitted()
	c.lifeMu.Unlock()
	if !allowed {
		return nil, errors.New("请先明确开启托管并处理待办")
	}
	// Do not take down a working desktop just to discover that the
	// requested target is unavailable. Retire the old share at commit.
	c.stopDaemonLocked()
	c.lifeMu.Lock()
	c.life.Epoch++
	c.life.TargetGrant = nil
	c.life.ExclusiveHold = false
	st := c.daemon.CurrentState()
	var err error
	if st.GrantID == "" || st.OfflineWiped {
		// An explicit choice may follow a personal login made since startup.
		// Capture that login before the network round trip, never afterwards.
		err = c.cleanupFor(c.daemon, true, false)
		if err == nil && !c.permitted() {
			err = errors.New(changedLogin)
		}
	} else {
		err = c.saveLife()
	}
	c.lifeMu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := c.startStream(id); err != nil {
		return nil, err
	}
	// Keep the selectable list current while the explicit choice connects.
	c.triggerGrantsRefresh()
	return c.Snapshot(), nil
}
func (c *Core) lifecycleCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var p struct{ Intent, Action, Path, OpID, ID string }
	if len(raw) > 0 && json.Unmarshal(raw, &p) != nil {
		return nil, errors.New("参数格式无效")
	}
	switch method {
	case "stop_hosting":
		return c.stopHosting(ctx, p.OpID, "stop", false)
	case "retry_pending_return":
		return c.stopHosting(ctx, "", "", true)
	case "set_hosting_intent":
		if !validIntent(p.Intent) {
			return nil, errors.New("无效托管选项")
		}
		if p.Intent == "stopped" {
			return c.stopHosting(ctx, p.OpID, "stop", false)
		}
		c.lifeMu.Lock()
		if clickOf(raw).before(c.lastEnd) {
			c.lifeMu.Unlock()
			return nil, errStoppedSince
		}
		if clickOf(raw).before(c.cancelledAt[p.ID]) { // ahead of asking for that card
			c.lifeMu.Unlock()
			return nil, errNotNow
		}
		if c.life.PendingReturn != nil || len(c.life.Conflicts) > 0 || c.life.Op != nil {
			c.lifeMu.Unlock()
			return nil, errors.New("请先完成归还或处理本机冲突")
		}
		c.life.LastStopID = ""
		c.life.Receipt = ""
		c.life.Quit = nil
		// A live session may be promoted without losing its verified target.
		// If that got stuck on the way, a retry goes on with the same target.
		// Any other choice since then has moved the epoch.
		// The background may also have failed to start after this was saved, and
		// the process that saved it is gone. Then the choice is still on disk.
		c.mu.Lock()
		cfg := c.cfg
		c.mu.Unlock()
		saved := c.promoteEpoch == 0 && c.life.Intent == "auto" && c.life.TargetGrant.belongs(cfg)
		promote := c.HostMode == "session" && c.parent.Load() && p.Intent == "auto" &&
			(saved || c.life.Intent == "session" && (c.confirm != nil || c.asking != nil) || c.promoteEpoch != 0 && c.promoteEpoch == c.life.Epoch && c.life.TargetGrant != nil)
		c.life.Epoch++
		c.promoteEpoch = 0
		if promote {
			c.promoteEpoch = c.life.Epoch
		}
		c.life.Intent = p.Intent
		if !promote {
			c.life.TargetGrant = nil
		}
		err := c.saveLife()
		c.lifeMu.Unlock()
		if err != nil {
			return nil, err
		}
		if err := c.prepareShutdownLocked(true); err != nil {
			return nil, err
		}
		if promote {
			if err := c.finishDesktop(ctx); err != nil {
				return nil, err
			}
		}
	case "resolve_conflict":
		if p.Action != "keep_local" && p.Action != "recheck" {
			return nil, errors.New("无效冲突操作")
		}
		c.lifeMu.Lock()
		if p.Action == "keep_local" {
			c.life.Intent = "stopped"
			c.life.TargetGrant = nil
		}
		c.life.Epoch++
		err := c.saveLife()
		c.lifeMu.Unlock()
		if err != nil {
			return nil, err
		}
		c.stopDaemonLocked()
		c.lifeMu.Lock()
		for path := range c.life.Conflicts {
			if p.Path == "" || p.Path == path {
				delete(c.life.Conflicts, path)
			}
		}
		err = c.cleanup(c.daemon, true)
		resolved := len(c.life.Conflicts) == 0 && c.life.Op == nil
		c.lifeMu.Unlock()
		if err != nil {
			return nil, err
		}
		if resolved {
			c.mu.Lock()
			c.lastError = ""
			c.mu.Unlock()
			if err = c.startDaemonLocked(); err != nil {
				return nil, err
			}
		}
	}
	snap := c.Snapshot()
	c.emit("snapshot", snap)
	return snap, nil
}

type StopResult struct {
	Exit          ExitStatus     `json:"exit"`
	OpID          string         `json:"opId"`
	LocalCleaned  bool           `json:"localCleaned"`
	CloudReturned bool           `json:"cloudReturned"`
	PendingReturn *PendingReturn `json:"pendingReturn"`
	ReceiptStatus string         `json:"receiptStatus"`
	Snapshot      LocalSnapshot  `json:"snapshot"`
}

func (c *Core) queueReturn(st LocalState, reason string) {
	if c.life.PendingReturn != nil || st.GrantID == "" {
		return
	}
	c.mu.Lock()
	device := c.cfg.DeviceID
	c.mu.Unlock()
	p := &PendingReturn{DeviceID: device, GrantID: st.GrantID, AccountID: st.AccountID, Stage: "uploading", Reason: reason, ReceiptStatus: "unknown", UpdatedAt: time.Now(), FinalGeneration: st.ReturnUploadedGen}
	if p.FinalGeneration > 0 {
		p.Stage = "confirming"
	}
	c.life.PendingReturn = p
}
func (c *Core) returnCurrent(ctx context.Context) (any, error) {
	res, err := c.stopHosting(ctx, "", "user_return", false)
	if err != nil {
		return nil, err
	}
	if !res.LocalCleaned {
		if res.Snapshot.Lifecycle.DesktopPhase != "" {
			return nil, errDesktopBusy
		}
		return nil, errors.New("本机文件尚未清理完成，请先处理本机冲突")
	}
	if !res.CloudReturned {
		return nil, errors.New("归还结果待核实")
	}
	return res.Snapshot, nil
}
func (c *Core) stopHosting(ctx context.Context, id, reason string, retry bool) (StopResult, error) {
	c.lifeMu.Lock()
	c.mu.Lock()
	d := c.daemon
	c.mu.Unlock()
	l := &c.life
	same := id != "" && id == l.LastStopID
	if same && l.PendingReturn == nil {
		reopen := l.Op == nil && len(c.desk.pending) > 0
		c.lifeMu.Unlock()
		// Stopping is done, but the app it closed was not opened again.
		if reopen {
			if err := c.finishDesktop(ctx); err != nil {
				return c.stopResult(), err
			}
		}
		return c.stopResult(), nil
	}
	if retry && l.PendingReturn == nil {
		c.lifeMu.Unlock()
		return c.stopResult(), nil
	}
	if !retry && !same {
		if id == "" {
			id = rand.Text()
		}
		if reason == "stop" {
			l.Intent = "stopped"
		}
		l.Epoch++
		c.desk.phase, c.desk.personal, c.desk.cloud, c.desk.retry = "", "", "", false
		c.desk.firstLease = nil
		l.TargetGrant = nil
		l.LastStopID = id
		l.Receipt = "unknown"
		c.queueReturn(d.CurrentState(), reason)
		if l.PendingReturn != nil && reason == "stop" {
			l.PendingReturn.Reason = reason
		}
		if l.Op == nil {
			l.Op = &LocalOp{id, "stop", "restoring", map[string]HomeOpState{}}
		}
		if err := c.saveLife(); err != nil {
			c.lifeMu.Unlock()
			return StopResult{}, err
		}
	}
	epoch := l.Epoch
	c.lifeMu.Unlock()
	if reason == "stop" {
		c.stopping.Store(true)
		c.emit("snapshot", c.Snapshot())
		defer func() {
			if c.stopping.Swap(false) {
				c.emit("snapshot", c.Snapshot())
			}
		}()
	}
	c.stopDaemonLocked()
	c.Desktop.CancelPending()
	c.mu.Lock()
	c.connectionState = "disconnected"
	hc, _, hcErr := c.buildClientLocked()
	cfg := c.cfg
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second+desktopStart)
	defer cancel()
	if hc != nil {
		defer hc.CloseIdleConnections()
	}
	c.lifeMu.Lock()
	var p PendingReturn
	if l.PendingReturn != nil {
		p = *l.PendingReturn
	}
	_, urlErr := ValidateServerURL(cfg.ServerURL, cfg.InsecureLocal)
	remoteOK := hcErr == nil && hc != nil && urlErr == nil && (p.GrantID == "" || p.DeviceID != "" && p.DeviceID == cfg.DeviceID)
	status := "unknown"
	if p.ReceiptStatus == "lease_lost" || p.ReceiptStatus == "returned" || p.ReceiptStatus == "revoked" {
		status = p.ReceiptStatus
	}
	// Stop dispatch concurrently with the graceful quit. A stop receipt for
	// a share does not establish that local cleanup succeeded.
	var stopped chan bool
	// Without its local record a pending return may well be a lease.
	st := d.CurrentState()
	lease := p.GrantID != "" && (st.GrantID != p.GrantID || st.Mode != "share")
	if remoteOK && status == "unknown" && (p.GrantID == "" || p.Reason == "stop") {
		stopped = make(chan bool, 1)
		go func() { _, e := postJSON(ctx, hc, cfg.ServerURL+"/agent/v1/stop", struct{}{}); stopped <- e == nil }()
	}
	err := c.cleanup(d, true)
	clean := err == nil && len(l.Conflicts) == 0 && l.Op == nil
	c.lifeMu.Unlock()
	if stopped != nil {
		if <-stopped && !lease {
			status = "returned"
		}
	}
	// Disabling dispatch can never substitute for a lease return receipt.
	if clean && remoteOK && status == "unknown" && (stopped == nil || lease) {
		status = c.sendReturn(ctx, hc, cfg.ServerURL, d, p, epoch)
	}
	if err != nil {
		return StopResult{}, err
	}
	c.lifeMu.Lock()
	if epoch != l.Epoch {
		c.lifeMu.Unlock()
		return StopResult{}, errors.New("托管选择已改变")
	}
	if l.PendingReturn != nil {
		l.PendingReturn.ReceiptStatus = status
		l.PendingReturn.UpdatedAt = time.Now()
		if status == "lease_lost" {
			l.PendingReturn.Stage = "isolated"
		}
	}
	l.Receipt = status
	gone := false
	if (status == "returned" || status == "lease_lost" && p.Kept) && len(l.Conflicts) == 0 && l.Op == nil {
		// Record a verified receipt before retiring the only private copy.
		// Recovery can finish the retirement after either file rename.
		if err := c.saveLife(); err != nil {
			c.lifeMu.Unlock()
			return StopResult{}, err
		}
		// The user may have finished signing in while saveLife synced the
		// receipt. Check for local copies after that write, just before clearing.
		gone = status == "lease_lost" && c.leaseGone(d, p)
		if status == "returned" || gone {
			if err := d.ClearLocalState(); err != nil {
				c.lifeMu.Unlock()
				return StopResult{}, err
			}
			l.PendingReturn = nil
		}
	}
	if err := c.saveLife(); err != nil {
		c.lifeMu.Unlock()
		return StopResult{}, err
	}
	c.mu.Lock()
	if len(l.Conflicts) == 0 {
		switch {
		case status == "lease_lost" && !gone:
			c.lastError = lostHint
		case l.PendingReturn != nil && l.PendingReturn.Stage == "confirming":
			c.lastError = "归还结果待核实"
		case l.PendingReturn != nil:
			c.lastError = pendingHint
		default:
			c.lastError = ""
		}
	}
	c.mu.Unlock()
	c.lifeMu.Unlock()
	if reason == "stop" && clean {
		if e := c.finishDesktop(ctx); e != nil {
			return c.stopResult(), e
		}
	}
	c.triggerGrantsRefresh()
	return c.stopResult(), nil
}
func (c *Core) stopResult() StopResult {
	c.stopping.Store(false)
	s := c.Snapshot()
	c.lifeMu.Lock()
	r := StopResult{ExitStatus{}, c.life.LastStopID, len(c.life.Conflicts) == 0 && c.life.Op == nil, c.life.Receipt == "returned", s.Lifecycle.PendingReturn, c.life.Receipt, s}
	c.lifeMu.Unlock()
	r.Exit = ExitStatus{r.LocalCleaned, "unconfirmed", "unknown"}
	if r.CloudReturned {
		r.Exit.CloudStatus = "confirmed"
	}
	c.emit("snapshot", s)
	return r
}

func returnRequest(ctx context.Context, hc *http.Client, path string, body, out any) error {
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		method = http.MethodPost
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New("归还结果待核实")
	}
	// A complete JSON prefix is not a receipt if the transfer failed.
	raw, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(raw) > 65536 {
		return errors.New("归还结果待核实")
	}
	return json.Unmarshal(raw, out)
}
func receipt(ctx context.Context, hc *http.Client, base string, p PendingReturn) string {
	var r store.ReturnReceipt
	endpoint := base + "receipt?grantId=" + url.QueryEscape(p.GrantID)
	if returnRequest(ctx, hc, endpoint, nil, &r) != nil || r.DeviceID != p.DeviceID || r.GrantID != p.GrantID {
		return "unknown"
	}
	if r.Status == "lease_lost" {
		return r.Status
	}
	if r.Status == "returned" && p.FinalGeneration > 0 && r.FinalGeneration == p.FinalGeneration {
		return r.Status
	}
	return "unknown"
}
func (c *Core) sendReturn(ctx context.Context, hc *http.Client, server string, d *Daemon, p PendingReturn, epoch uint64) string {
	base := server + "/agent/v1/lease/return/"
	st := d.CurrentState()
	if st.GrantID == "" && p.GrantID != "" {
		return receipt(ctx, hc, base, p)
	}
	if st.GrantID != p.GrantID || st.AccountID != p.AccountID || !st.OfflineWiped {
		return "unknown"
	}
	if p.ReceiptStatus == "lease_lost" {
		return "lease_lost"
	}
	if st.Mode == "lease" {
		if status := receipt(ctx, hc, base, p); status != "unknown" {
			return status
		}
		if p.FinalGeneration == 0 || p.FinalGeneration < st.Generation {
			c.lifeMu.Lock()
			safe := c.life.Epoch == epoch && c.life.Op == nil && c.verifyFiles(d) == nil && d.validateReturn(st, st.Generation)
			c.lifeMu.Unlock()
			if !safe {
				return "unknown"
			}
			var upload *hub.AgentMessage
			var err error
			d.serial(func() { upload, err = d.scanLeaseFromPark("return_upload") })
			if err != nil || upload == nil {
				return "unknown"
			}
			msg := *upload
			msg.Reason = p.Reason
			var ack struct {
				OK         bool
				Generation int64
			}
			if returnRequest(ctx, hc, base+"upload", msg, &ack) != nil || !ack.OK || ack.Generation < msg.Generation {
				return receipt(ctx, hc, base, p)
			}
			p.FinalGeneration = ack.Generation
			p.Stage = "confirming"
			c.lifeMu.Lock()
			if epoch != c.life.Epoch {
				c.lifeMu.Unlock()
				return "unknown"
			}
			*c.life.PendingReturn = p
			err = c.saveLife()
			c.lifeMu.Unlock()
			if err != nil {
				return "unknown"
			}
		}
	} else {
		p.FinalGeneration = st.Generation
	}
	c.lifeMu.Lock()
	safe := c.life.Epoch == epoch && c.life.Op == nil && c.verifyFiles(d) == nil && d.validateReturn(st, p.FinalGeneration)
	c.lifeMu.Unlock()
	if !safe {
		return "unknown"
	}
	confirm := hub.AgentMessage{GrantID: p.GrantID, AccountID: p.AccountID, Generation: p.FinalGeneration, Wiped: true, RestoredBackup: st.RestoredBackup, Reason: p.Reason}
	var ack struct {
		OK     bool
		Status string
	}
	err := returnRequest(ctx, hc, base+"confirm", confirm, &ack)
	if st.Mode == "share" && err == nil && ack.OK && ack.Status == "returned" {
		return "returned"
	}
	return receipt(ctx, hc, base, p)
}

func (d *Daemon) validateReturn(st LocalState, gen int64) bool {
	if st.Mode == "share" {
		return true
	}
	latest := NewDaemon("", nil, d.StateDir, d.Writer.Homes)
	if latest.loadErr != nil || latest.state.GrantID != st.GrantID || latest.state.Generation != st.Generation || latest.state.LastRTHash != st.LastRTHash || gen < st.Generation {
		return false
	}
	if latest.offlinePark == nil {
		return latest.state.ReturnWiped && latest.state.ReturnUploadedGen == gen
	}
	park := latest.offlinePark
	if park.Generation != st.Generation || park.AccountID != st.AccountID || hashToken(park.Tokens.RefreshToken) != st.LastRTHash {
		return false
	}
	doc, _ := json.Marshal(CodexAuthFile{Tokens: park.Tokens})
	marker := ManagedMarker{ChatGPTAccountID: st.ChatGPTAccountID, ChatGPTUserID: st.ChatGPTUserID}
	return marker.matchesLease(doc)
}
