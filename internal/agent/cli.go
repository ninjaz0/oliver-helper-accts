package agent

import (
	"context"
	"errors"
	"slices"
)

// LockCLI keeps both lock sets for the entire command. Never start a
// dispatch stream as a side effect of restore, return or identity repair.
func LockCLI(dir, identity string, homes []string) (*Core, func(), error) {
	unlock, err := AcquireStateLock(dir)
	if err != nil {
		return nil, nil, err
	}
	if err := checkUpdateJournal(dir); err != nil {
		unlock()
		return nil, nil, err
	}
	c, err := NewCore(dir, identity, homes)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	release := func() { c.locks.release(); unlock() }
	if len(homes) > 0 && !slices.Equal(DiscoverCodexHomes(homes), DiscoverCodexHomes(c.cfg.CodexHomes)) {
		release()
		return nil, nil, errors.New("命令行目录与本机配置不符，请先在客户端核对目录")
	}
	if err = c.initializeLocal(); err == nil && (c.invalidLife || c.life.Op != nil || len(c.life.Conflicts) != 0) {
		err = errors.New(c.lastError)
	}
	if err != nil {
		release()
		return nil, nil, err
	}
	return c, release, nil
}
func (c *Core) CLIHomes() []string { return slices.Clone(c.cfg.CodexHomes) }
func (c *Core) RestoreCLI() error {
	c.life.Intent = "stopped"
	c.life.Epoch++
	c.life.TargetGrant = nil
	if err := c.saveLife(); err != nil {
		return err
	}
	if c.daemon.CurrentState().Mode == "share" && c.life.PendingReturn == nil {
		return c.daemon.ClearLocalState()
	}
	return nil
}
func (c *Core) ReturnCLI(ctx context.Context, server, ca string, insecure bool) error {
	if c.life.PendingReturn == nil && c.daemon.CurrentState().GrantID == "" {
		return errors.New("没有待归还的授权")
	}
	if c.cfg.DeviceID != "" && server != "" && c.cfg.ServerURL != server {
		return errors.New("服务端与原设备绑定不符")
	}
	if server != "" {
		c.cfg.ServerURL = server
		c.cfg.InsecureLocal = insecure
	}
	if ca != "" {
		c.cfg.CAPath = ca
	}
	if _, err := ValidateServerURL(c.cfg.ServerURL, c.cfg.InsecureLocal); err != nil {
		return err
	}
	if c.cfg.DeviceID == "" {
		hc, _, err := c.buildClientLocked()
		if err != nil {
			return err
		}
		defer hc.CloseIdleConnections()
		profile, err := FetchRemoteDeviceState(ctx, c.cfg.ServerURL, hc)
		if err != nil {
			return err
		}
		if profile.DeviceID == "" {
			return errors.New("无法核准设备身份")
		}
		c.cfg.DeviceID = profile.DeviceID
		// A retried CLI-only return must retain the authenticated device
		// identity even if the first confirmation response is lost.
		if err := c.saveConfigLocked(); err != nil {
			return err
		}
	}
	result, err := c.stopHosting(ctx, "", "user_return", c.life.PendingReturn != nil)
	if err != nil {
		return err
	}
	if !result.LocalCleaned || !result.CloudReturned {
		return errors.New("归还结果待核实")
	}
	return nil
}
