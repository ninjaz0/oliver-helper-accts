package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// Idle devices learn about late assignments via the existing presence read.
// Only a fresh login can set hosting intent. A stopped device stays stopped.
func (c *Core) followExclusive(ctx context.Context) {
	// Pool users have nothing to follow; never queue behind a long operation.
	c.mu.Lock()
	skip := c.exclusive == nil && !c.exclusiveLogin
	c.mu.Unlock()
	if skip {
		return
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if ctx.Err() == nil {
		c.followExclusiveLocked()
	}
}

func (c *Core) followExclusiveLocked() {
	c.mu.Lock()
	fresh := c.exclusiveLogin
	c.exclusiveLogin = false
	exclusive := c.exclusive != nil && !c.LegacyV1 && c.isEnrolledLocked()
	ready := exclusive && c.connectionState == "disconnected" && len(c.cloudGrants) == 1 &&
		c.cloudGrants[0].Status == "active" && c.cloudGrants[0].Kind == store.GrantShare && c.cloudGrants[0].AccountID == c.exclusive.ExclusiveCurrentID
	c.mu.Unlock()
	if !exclusive || c.HostMode == "none" || c.allowChange("connect") != nil {
		return
	}
	c.lifeMu.Lock()
	if fresh && c.life.Op == nil && c.life.TargetGrant == nil {
		c.life.Intent = "session"
		if c.HostMode == "background" {
			c.life.Intent = "auto"
		}
		c.life.Epoch++
		if err := c.saveLife(); err != nil {
			c.lifeMu.Unlock()
			return
		}
	}
	start := ready && c.permitted() && c.life.TargetGrant == nil && c.desk.phase == ""
	c.lifeMu.Unlock()
	if start {
		if _, err := c.selectCloud(""); err != nil {
			c.mu.Lock()
			c.lastError = UserErrorText(err.Error())
			c.mu.Unlock()
		}
	}
}

func (c *Core) changeExclusive(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	verb, path := http.MethodPost, "current"
	var body any
	if method == "set_exclusive_auto_switch" {
		verb, path = http.MethodPut, "auto-switch"
		var p struct {
			Enabled *bool `json:"enabled"`
		}
		if json.Unmarshal(raw, &p) != nil || p.Enabled == nil {
			return nil, errors.New("请选择是否自动切换账号")
		}
		body = p
	} else {
		var p struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &p) != nil || strings.TrimSpace(p.ID) == "" {
			return nil, errors.New("请选择独享账号")
		}
		body = p
	}
	c.mu.Lock()
	if !c.isEnrolledLocked() {
		c.mu.Unlock()
		return nil, errors.New("请先登录")
	}
	srv := c.cfg.ServerURL
	hc, _, err := c.buildClientLocked()
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	defer hc.CloseIdleConnections()
	data, _ := json.Marshal(body)
	rctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, verb, strings.TrimRight(srv, "/")+"/agent/v1/exclusive/"+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return nil, errors.New("网络连接失败，请稍后重试")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		c.triggerGrantsRefresh()
		if res.StatusCode == 401 || res.StatusCode == 403 {
			return nil, errStateUnauthorized
		}
		return nil, errors.New("账号状态已变化，操作失败，请刷新后重试")
	}
	// Never install credentials or change a current marker from the HTTP reply.
	if _, err = c.refreshCloudGrants(ctx); err != nil {
		c.triggerGrantsRefresh()
	}
	snap := c.Snapshot()
	c.emit("snapshot", snap)
	return snap, nil
}
