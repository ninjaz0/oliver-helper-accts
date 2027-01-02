package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Idle devices learn about late assignments via the existing presence read.
// Following resumes only a computer that its user signed in: a stopped device
// stays stopped, and so does one switched to a personal login.
func (c *Core) followExclusive(ctx context.Context) {
	// Pool users have nothing to follow; never queue behind a long operation.
	c.mu.Lock()
	skip := c.exclusive == nil
	c.mu.Unlock()
	// A login, switch or restart in progress holds opMu. The next state
	// read retries, so this never queues behind it.
	if skip || !c.opMu.TryLock() {
		return
	}
	defer c.opMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	started := c.followExclusiveLocked()
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.mu.Lock()
	// Only a list that was asked for after the end of the last card tells that
	// there is no other, and only once its connection has ended. Until then
	// ChatGPT stays closed, or it would have to close again for the next card.
	knows := c.connectionState == "disconnected" && c.desk.phase == "" && c.listSent.mono.After(c.desk.followAt)
	c.mu.Unlock()
	if c.desk.follow && !started {
		if !knows {
			return // The next list decides, or the time that ChatGPT may wait.
		}
		c.reopenSoonLocked() // There is no other card, so the own login it is.
	}
	c.desk.follow = false
}

// followMoved goes on with the account that the server has chosen instead of the
// one that this computer was hosting. While it was away nobody could tell it. That
// is no other choice than the one its user has made, who has no say in the
// account. Anything that they did since ends it.
func (c *Core) followMoved(ctx context.Context) {
	c.lifeMu.Lock()
	if c.moved != c.life.Epoch {
		c.moved = 0
	}
	wanted := c.moved != 0
	c.lifeMu.Unlock()
	if !wanted || !c.opMu.TryLock() {
		return
	}
	defer c.opMu.Unlock()
	c.mu.Lock()
	ready := c.isEnrolledLocked() && c.connectionState == "disconnected" && c.exclusive == nil && c.pauseLocked() == nil &&
		(c.swapState.TenantAccessMode == store.AccessSingle || c.swapState.TenantAccessMode == store.AccessPoolManaged)
	c.mu.Unlock()
	if ctx.Err() != nil || !ready || c.allowChange("connect") != nil {
		return
	}
	c.lifeMu.Lock()
	start := c.moved == c.life.Epoch && c.permitted() && c.life.TargetGrant == nil && c.desk.phase == ""
	if start {
		c.moved = 0
	}
	c.lifeMu.Unlock()
	if !start {
		return
	}
	if _, err := c.selectCloud(""); err != nil {
		c.mu.Lock()
		c.lastError = UserErrorText(err.Error())
		c.mu.Unlock()
	}
}

// followsLocked reports that this computer goes on by itself with the card that
// the server selects next. ChatGPT then stays closed until that is clear, which
// spares it from opening with the own login in between. Called with lifeMu held.
func (c *Core) followsLocked() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	mine := c.HostMode != "session" || c.life.Intent == "session"
	return c.exclusive != nil && c.pauseLocked() == nil && mine && c.HostMode != "none" && c.life.Intent != "stopped" && !c.life.ExclusiveHold && !c.updateLocked &&
		!slices.Contains(c.life.NotNow, c.exclusive.ExclusiveCurrentID)
}

// errNotNow ends a connection quietly that would install a card whose user has
// cancelled.
var errNotNow = errors.New("已取消上号")

// CancelNotSaved is for whoever has cancelled when the disk does not take it.
const CancelNotSaved = "取消没有存上，重新打开后可能会自己上号。请检查磁盘空间后重试"

// cancelled is what follows when somebody cancels a sign-in to a card, or its
// installation. From then on nothing installs that card, whatever this computer
// knows about what the server has selected. That is settled where the server names
// the account of a connection, and once more before the login is written, see
// refuses.
//
// While an account is in use here, the server decides which one comes next.
// Otherwise this computer would be left without any later on.
func (c *Core) cancelled(card string, at click) error {
	release, err := c.enter() // Run waits for it
	if err != nil {
		return err
	}
	c.lifeMu.Lock()
	if card == "" || at.before(c.wantedAt[card]) {
		c.lifeMu.Unlock()
		release()
		return nil
	}
	// What that click still has to do is void in any case.
	if c.cancelledAt == nil {
		c.cancelledAt = map[string]click{}
	}
	c.cancelledAt[card] = at
	if c.invalidLife || c.usesAccount() {
		c.lifeMu.Unlock()
		release()
		return nil
	}
	if !slices.Contains(c.life.NotNow, card) {
		c.life.NotNow = append(c.life.NotNow, card)
	}
	aside := c.life.Op == nil && c.life.Intent != "stopped" && c.mayBring(card)
	if aside {
		c.life.Epoch++ // a connection that waits for the login installs nothing any more
		c.life.TargetGrant = nil
		c.confirm, c.asking = nil, nil
		// An installation that waits for ChatGPT to quit is given up as well.
		c.desk.phase, c.desk.personal, c.desk.cloud, c.desk.retry = "", "", "", false
		c.desk.firstLease = nil
	}
	epoch := c.life.Epoch
	if !c.handoff.Load() && c.saveLife() != nil {
		err = errors.New(CancelNotSaved)
	}
	c.lifeMu.Unlock()
	if !aside {
		release()
		return err
	}
	go func() {
		defer release()
		c.opMu.Lock()
		defer c.opMu.Unlock()
		c.lifeMu.Lock()
		still := c.life.Epoch == epoch // Nothing else has begun since.
		c.lifeMu.Unlock()
		if !still {
			return
		}
		c.stopDaemonLocked()
		c.Desktop.CancelPending()
		c.lifeMu.Lock()
		c.reopenSoonLocked() // if it was closed for that
		c.lifeMu.Unlock()
		c.mu.Lock()
		if c.isEnrolledLocked() {
			c.connectionState, c.lastError = "disconnected", ""
		}
		c.mu.Unlock()
		c.refreshIdlePresence()
		c.publishSnapshot()
	}()
	return err
}

// usesAccount reports that the login of an account is in place here, and stays.
// Called with lifeMu held.
func (c *Core) usesAccount() bool {
	d := c.currentDaemon()
	if d == nil {
		return false
	}
	st := d.CurrentState()
	return st.GrantID != "" && !st.OfflineWiped && !st.ReturnWiped && c.life.Op == nil
}

// mayBring reports whether what is under way here could install the card. Before
// the server has named the account, that is what the last list says, and a
// connection that turns out to bring it after all ends then. Called with lifeMu
// held.
func (c *Core) mayBring(card string) bool {
	if c.confirm != nil {
		return c.confirm.accountID == card
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exclusive == nil || c.exclusive.ExclusiveCurrentID == "" || c.exclusive.ExclusiveCurrentID == card
}

// refuses reports that an account must not be installed, because its user has
// cancelled. One that is in place already stays. Called with lifeMu held.
func (c *Core) refuses(account string, st LocalState) bool {
	return slices.Contains(c.life.NotNow, account) && (st.AccountID != account || st.OfflineWiped || st.ReturnWiped)
}

// wantedSince reports that somebody has asked for the card after that.
func (c *Core) wantedSince(card string, at click) bool {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	return at.before(c.wantedAt[card])
}

// wants notes a click that asks for a card. It brings no other one back that was
// cancelled. It reports false if its user has cancelled since the click.
func (c *Core) wants(card string, at click) (bool, error) {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if at.before(c.cancelledAt[card]) {
		return false, nil
	}
	if c.wantedAt == nil {
		c.wantedAt = map[string]click{}
	}
	if !at.before(c.wantedAt[card]) {
		c.wantedAt[card] = at
	}
	n := slices.Index(c.life.NotNow, card)
	if n < 0 {
		return true, nil
	}
	c.life.NotNow = slices.Delete(c.life.NotNow, n, n+1)
	return true, c.saveLife()
}

func (c *Core) followExclusiveLocked() (started bool) {
	c.mu.Lock()
	ready := c.exclusive != nil && c.isEnrolledLocked() && c.connectionState == "disconnected" && len(c.cloudGrants) == 1 &&
		c.cloudGrants[0].Status == "active" && c.cloudGrants[0].Kind == store.GrantShare && c.cloudGrants[0].AccountID == c.exclusive.ExclusiveCurrentID
	c.mu.Unlock()
	if !ready || c.HostMode == "none" || c.allowChange("connect") != nil {
		return false
	}
	c.lifeMu.Lock()
	// As in canResume, "auto" on disk belongs to the background helper: a
	// session process that only shows card details must not host for it.
	mine := c.HostMode != "session" || c.life.Intent == "session"
	start := mine && c.permitted() && c.life.TargetGrant == nil && c.desk.phase == "" && !c.life.ExclusiveHold
	c.mu.Lock()
	start = start && c.exclusive != nil && !slices.Contains(c.life.NotNow, c.exclusive.ExclusiveCurrentID)
	c.mu.Unlock()
	c.lifeMu.Unlock()
	if !start {
		return false
	}
	if _, err := c.selectCloud(""); err != nil {
		c.mu.Lock()
		c.lastError = UserErrorText(err.Error())
		c.mu.Unlock()
		return false
	}
	return true
}

// refusal is the server's answer to a request that it did not carry out. The
// text is ready to show.
type refusal struct {
	status     int
	code, text string
	pause      *AddressPause // the same about the address, from servers since 0.7.3
}

func (r *refusal) Error() string { return r.text }

// final reports that asking again later cannot help.
func (r *refusal) final() bool {
	return r.status >= 400 && r.status < 500 && r.status != http.StatusTooManyRequests && r.status != http.StatusRequestTimeout
}

// endsLogin reports that the server says in so many words that it does not want
// a renewed login. This computer has the only copy of that, and any other
// refusal may be about the moment, or from something on the way to the server.
func (r *refusal) endsLogin() bool {
	switch r.code {
	case "login_ended", "login_reused", "wrong_account":
		return true
	case "card_fault":
		return true // The service has ended as well, or the server would take it.
	}
	return false
}

// endsSignin reports that our server does not take what somebody has signed in
// to, now or later. A gateway or a proxy on the way refuses as well, but in words
// of its own. That must not cost a login that OpenAI has just given.
func (r *refusal) endsSignin() bool {
	switch r.code {
	case "flow_missing", "client_login_off", "client_update", "signin_refused":
		return true
	}
	return r.endsLogin()
}

// exclusiveRequest sends one request about the user's cards and decodes a
// successful reply into out. Errors are ready to show.
func (c *Core) exclusiveRequest(ctx context.Context, verb, path string, body, out any) error {
	return c.deviceRequest(ctx, verb, "exclusive/"+path, body, out)
}

func (c *Core) deviceRequest(ctx context.Context, verb, path string, body, out any) error {
	c.mu.Lock()
	if !c.isEnrolledLocked() {
		c.mu.Unlock()
		return errors.New("请先登录")
	}
	// Validate the question under the same lock that selects this identity.
	if consent, ok := body.(addressConsent); ok {
		if !consent.askedLocked(c) {
			c.mu.Unlock()
			return errors.New("状态已变化，请刷新后重试")
		}
	}
	field := path == "exclusive/secret"
	if field && c.pauseLocked() != nil {
		c.mu.Unlock()
		return errors.New("状态已变化，请刷新后重试")
	}
	epoch, gen := c.secretEpoch, c.identityGen
	srv := c.cfg.ServerURL
	hc, _, err := c.buildClientLocked()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	defer hc.CloseIdleConnections()
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, verb, strings.TrimRight(srv, "/")+"/agent/v1/"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if start, ok := body.(signinStartRequest); ok && start.Private {
		req.Header.Set("X-ACCTS-Features", "hidden-info,covered-mail")
	}
	res, err := hc.Do(req)
	if err != nil {
		return errors.New("网络连接失败，请稍后重试")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		if out != nil && json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(out) != nil {
			return errors.New("服务器响应无效，请稍后重试")
		}
		if field {
			c.mu.Lock()
			changed := epoch != c.secretEpoch
			c.mu.Unlock()
			if changed {
				return errors.New("状态已变化，请刷新后重试")
			}
		}
		return nil
	}
	c.triggerGrantsRefresh()
	var reply struct {
		Error string        `json:"error"`
		Code  string        `json:"code"`
		Pause *AddressPause `json:"ipPause"`
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&reply)
	no := &refusal{status: res.StatusCode, code: reply.Code, text: UserErrorText(reply.Error)}
	if reply.Code == "ip_paused" && reply.Pause != nil && reply.Pause.Text != "" {
		no.pause = reply.Pause
		c.mu.Lock()
		if gen == c.identityGen {
			c.hearSigninLocked(no.pause, c.clock())
		}
		c.mu.Unlock()
	}
	switch {
	case no.status == http.StatusUnauthorized:
		return errStateUnauthorized
	case no.text != "":
	case no.status == http.StatusForbidden:
		no.text = "账号已停用或设备已失效，请联系管理员"
	default:
		no.text = "账号状态已变化，操作失败，请刷新后重试"
	}
	return no
}

func exclusiveID(raw json.RawMessage) (string, error) {
	var p struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &p) != nil || strings.TrimSpace(p.ID) == "" {
		return "", errors.New("请选择独享账号")
	}
	return strings.TrimSpace(p.ID), nil
}

// exclusiveSecret passes one login field from the server to the window that
// asked. It is never stored, logged, or added to a snapshot.
func (c *Core) exclusiveSecret(ctx context.Context, raw json.RawMessage) (any, error) {
	id, err := exclusiveID(raw)
	if err != nil {
		return nil, err
	}
	var p struct {
		Field string `json:"field"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Field != store.ExclusiveFieldPassword && p.Field != store.ExclusiveFieldCode {
		return nil, errors.New("请选择要查看的资料")
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var out store.ExclusiveSecret
	err = c.exclusiveRequest(ctx, http.MethodPost, "secret", map[string]string{"id": id, "field": p.Field}, &out)
	if err == nil && out.Value == "" {
		err = errors.New("服务器响应无效，请稍后重试")
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Core) refreshExclusive(ctx context.Context, raw json.RawMessage) (any, error) {
	id, err := exclusiveID(raw)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	own, err := c.cards.refresh(rctx, id)
	if !own {
		err = c.exclusiveRequest(rctx, http.MethodPost, "refresh", map[string]string{"id": id}, nil)
	}
	if err != nil {
		return nil, err
	}
	if _, err := c.refreshCloudGrants(ctx); err != nil {
		c.triggerGrantsRefresh()
	}
	return c.publishSnapshot(), nil
}

func (c *Core) publishSnapshot() LocalSnapshot {
	snap := c.Snapshot()
	c.emit("snapshot", snap)
	return snap
}

// changeExclusive never installs credentials or changes a current marker from
// the reply of the change itself; it reads the state again.
func (c *Core) changeExclusive(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	rctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if method == "set_exclusive_auto_switch" {
		var p struct {
			Enabled *bool `json:"enabled"`
		}
		if json.Unmarshal(raw, &p) != nil || p.Enabled == nil {
			return nil, errors.New("请选择是否自动切换账号")
		}
		if err := c.exclusiveRequest(rctx, http.MethodPut, "auto-switch", p, nil); err != nil {
			return nil, err
		}
		if _, err := c.refreshCloudGrants(ctx); err != nil {
			c.triggerGrantsRefresh()
		} else {
			// dispatch already holds opMu, so followExclusive would skip.
			c.followExclusiveLocked()
		}
		return c.publishSnapshot(), nil
	}
	id, err := exclusiveID(raw)
	if err != nil {
		return nil, err
	}
	// The shell sets the hosting intent before it calls this method.
	if err := c.asksAgain(raw); err != nil {
		return nil, err
	}
	c.lifeMu.Lock()
	allowed := c.permitted()
	c.lifeMu.Unlock()
	if !allowed {
		return nil, errors.New("请先明确开启托管并处理待办")
	}
	if yes, err := c.wants(id, clickOf(raw)); err != nil {
		return nil, err
	} else if !yes {
		return nil, errNotNow
	}
	if err := c.exclusiveRequest(rctx, http.MethodPost, "current", map[string]string{"id": id}, nil); err != nil {
		return nil, err
	}
	if _, err := c.refreshCloudGrants(ctx); err != nil {
		c.triggerGrantsRefresh()
		return nil, errors.New("已选择账号，但暂时无法开始上号，请稍后重试")
	}
	c.mu.Lock()
	grant := ""
	for _, g := range c.cloudGrants {
		if g.AccountID == id && selectableGrant(g) {
			grant = g.ID
		}
	}
	idle := c.connectionState == "disconnected"
	c.mu.Unlock()
	// A connection without a confirmed grant still asks for the previous
	// choice, which the server has withdrawn: start again on this one.
	c.lifeMu.Lock()
	if slices.Contains(c.life.NotNow, id) {
		c.lifeMu.Unlock()
		return nil, errNotNow // meanwhile
	}
	confirmed := c.life.TargetGrant != nil
	if !idle && confirmed {
		st := c.daemon.CurrentState()
		if c.life.TargetGrant.GrantID != grant || st.OfflineWiped || st.ReturnWiped {
			// Honor this explicit user click if the live stream delivers the switch.
			c.desk.chosen = true
		}
	}
	c.lifeMu.Unlock()
	switch {
	case !idle && confirmed:
		// The live stream installs the server's new selection.
	case grant == "":
		return nil, errors.New("账号正在准备，请稍后重试")
	default:
		// A stopped or personal computer starts on this card now, not at the
		// next poll.
		if _, err := c.selectCloud(grant); err != nil {
			return nil, err
		}
	}
	return c.publishSnapshot(), nil
}
