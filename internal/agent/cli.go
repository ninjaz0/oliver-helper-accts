package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
)

// LockCLI serializes local writers. Recovery is always explicit.
func LockCLI(dir, identity string, homes []string) (*Core, func(), error) {
	return lockCLI(dir, identity, homes, true)
}
func LockIdentityCLI(dir, identity string, homes []string) (*Core, func(), error) {
	return lockCLI(dir, identity, homes, false)
}
func lockCLI(dir, identity string, homes []string, lockHomes bool) (*Core, func(), error) {
	unlock, err := AcquireStateLock(dir)
	if errors.Is(err, errLockBusy) {
		return nil, nil, fmt.Errorf("%w，请先停止该实例，维护后重新启动", err)
	}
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
	c.life, err = loadLifecycle(dir)
	if err != nil || c.invalidLife || c.daemon.loadErr != nil {
		release()
		return nil, nil, errors.New(badState)
	}
	if lockHomes {
		if err = c.locks.acquire(c.lifeHomes()); err != nil {
			release()
			return nil, nil, err
		}
	} else {
		if c.life.Op != nil || len(c.life.Conflicts) > 0 {
			release()
			return nil, nil, errors.New("请先处理本机未完成的恢复或冲突")
		}
		unlockID, e := acquireFileLock(c.identityPath + ".lock")
		if e != nil {
			release()
			return nil, nil, e
		}
		release = func() { unlockID(); unlock() }
	}
	return c, release, nil
}
func (c *Core) CLIHomes() []string { return slices.Clone(c.cfg.CodexHomes) }
func (c *Core) InitializeCLI() error {
	if err := c.initializeLocal(); err != nil {
		return err
	}
	if c.invalidLife {
		return errors.New(badState)
	}
	if len(c.life.Conflicts) > 0 {
		return errors.New(changedLogin)
	}
	if c.life.Op != nil {
		return errors.New("本机恢复尚未完成，请退出相关桌面应用后重试")
	}
	return nil
}
func (c *Core) RestoreCLI() error {
	if err := c.InitializeCLI(); err != nil {
		return err
	}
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
	if (c.cfg.DeviceID != "" || c.life.PendingReturn != nil) && server != "" && strings.TrimRight(c.cfg.ServerURL, "/") != server {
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
	if p := c.life.PendingReturn; p != nil {
		if p.DeviceID != "" && p.DeviceID != c.cfg.DeviceID {
			return errors.New("归还设备身份不符")
		}
	} else {
		c.queueReturn(c.daemon.CurrentState(), "user_return")
		c.life.TargetGrant = nil
		c.life.Epoch++
		if c.cfg.DeviceID == "" {
			c.life.PendingReturn.Stage = "awaiting_identity"
			if err := c.saveConfigLocked(); err != nil {
				return err
			}
		}
		if err := c.saveLife(); err != nil {
			return err
		}
	}
	if err := c.InitializeCLI(); err != nil {
		return err
	}
	if server != "" {
		c.cfg.ServerURL = server
		c.cfg.InsecureLocal = insecure
	}
	if ca != "" {
		c.cfg.CAPath = ca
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
		if profile.DeviceID == "" || c.cfg.TenantID != "" && profile.TenantID != c.cfg.TenantID {
			return errors.New("无法核准设备身份")
		}
		c.cfg.DeviceID = profile.DeviceID
		// A retried CLI-only return must retain the authenticated device
		// identity even if the first confirmation response is lost.
		if err := c.saveConfigLocked(); err != nil {
			return err
		}
	}
	if p := c.life.PendingReturn; p != nil && p.DeviceID == "" {
		p.DeviceID = c.cfg.DeviceID
		if p.Stage == "awaiting_identity" {
			p.Stage = "uploading"
		}
		if err := c.saveLife(); err != nil {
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

func (c *Core) CheckCLIIdentity(action, server string) error {
	if c.cfg.DeviceID != "" && strings.TrimRight(c.cfg.ServerURL, "/") != server {
		return errors.New("服务端与原设备绑定不符")
	}
	if c.life.PendingReturn != nil && action != "renew" {
		return errors.New(pendingHint)
	}
	if action != "renew" && InspectIdentity(c.identityPath).HasPendingRenew {
		return errors.New("设备续期尚未核实")
	}
	if action == "enroll" {
		if c.cfg.DeviceID != "" || c.cfg.TenantID != "" || c.life.TargetGrant != nil || c.daemon.CurrentState().GrantID != "" {
			return errors.New("已有设备绑定，请先退出清理")
		}
		for _, p := range []string{c.identityPath, c.tokenPath} {
			if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
				return errors.New("已有本机身份材料，请先核实设备绑定")
			}
		}
	}
	return nil
}

func (c *Core) EnrollCLI(ctx context.Context, server, ca string, insecure bool, hc *http.Client, code, name string) error {
	var tenant string
	id, label, err := registerDevice(ctx, server, hc, code, name, c.CLIHomes(), &tenant, false)
	if err != nil || id == "" || tenant == "" {
		return errors.New("未确认登记结果，已保留设备证书，请核实绑定")
	}
	c.cfg.ServerURL, c.cfg.PortalURL, c.cfg.InsecureLocal, c.cfg.CAPath = server, server+"/", insecure, ca
	c.cfg.DeviceID, c.cfg.DeviceName, c.cfg.TenantID, c.cfg.TenantName = id, name, tenant, label
	if err = c.saveConfigLocked(); err != nil {
		return fmt.Errorf("已登记但绑定保存失败 %w", err)
	}
	return nil
}

func ReadCLIStatus(dir, identity string, homes []string) (map[string]any, error) {
	c := loadCore(dir, identity, homes)
	d := c.daemon
	st := d.CurrentState()
	if c.invalidLife || d.loadErr != nil || st.GrantID != "" && (st.AccountID == "" || st.Mode != "share" && st.Mode != "lease") || st.GrantID == "" && (st.AccountID != "" || st.Mode != "") {
		return nil, errors.New(badState)
	}
	if _, err := loadLifecycle(dir); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(d.offlineParkPath()); !errors.Is(err, os.ErrNotExist) && d.offlinePark == nil {
		return nil, errors.New(badState)
	}
	phase := "none"
	if r, err := ReadUpdateRecord(dir); err != nil {
		phase = "invalid"
	} else if r != nil {
		phase = r.Phase
	}
	binding := "none"
	if InspectIdentity(c.identityPath).Exists || c.cfg.DeviceID != "" {
		binding = "unverified"
	}
	if c.authModeLocked() != "" {
		binding = "unverified"
		if c.cfg.DeviceID != "" {
			binding = "bound"
		}
	}
	return map[string]any{"localState": toGrantSnapshot(st), "hasStash": d.Writer.HasStash(), "appInfo": cachedAppInfo(c.cfg.CodexHomes), "inventoryStatus": "not_probed", "handoff": phase, "binding": binding, "runProtocol": 1, "runUsageSupported": false}, nil
}
