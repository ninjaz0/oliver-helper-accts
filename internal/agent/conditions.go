package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

var errStaleConfirmation = errors.New("操作冲突，设备身份、授权或目录已变化，请刷新后重新确认")

// Version the values actually displayed. Include the binding nonce to reject
// an old confirmation after logout and login to the same device.
func snapshotVersions(cfg UIConfig, grant GrantSnapshot, life LifecycleSnapshot) (string, string) {
	digest := func(fields ...any) string { b, _ := json.Marshal(fields); return store.HashSHA256(string(b)) }
	h := digest(cfg.CodexHomes, cfg.UsageDedicatedHomes)
	return digest(cfg.BindingID, cfg.ServerURL, cfg.TenantID, cfg.DeviceID, cfg.Username, grant.GrantID, grant.AccountID, grant.Generation, life.Epoch, life.PendingReturn, h), h
}

// Called under opMu before any side effects (including stopping hosting).
func (c *Core) checkExpected(method string, raw json.RawMessage) error {
	var p struct {
		ExpectedVersion        string   `json:"expectedVersion"`
		ExpectedHomes          []string `json:"expectedHomes"`
		ExpectedDedicatedHomes []string `json:"expectedDedicatedHomes"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return errStaleConfirmation
	}
	c.mu.Lock()
	cfg, d := c.cfg, c.daemon
	c.mu.Unlock()
	version, homes := snapshotVersions(cfg, toGrantSnapshot(d.CurrentState()), c.lifecycleSnapshot())
	if method == "update_preferences_if_match" && p.ExpectedVersion == "" {
		return errStaleConfirmation
	}
	if method == "set_codex_homes_if_match" || method == "update_preferences_if_match" {
		if p.ExpectedVersion != "" && p.ExpectedVersion != homes && p.ExpectedVersion != version {
			return errStaleConfirmation
		}
		if p.ExpectedHomes != nil && (!slices.Equal(p.ExpectedHomes, cfg.CodexHomes) || !slices.Equal(p.ExpectedDedicatedHomes, cfg.UsageDedicatedHomes)) {
			return errStaleConfirmation
		}
		if p.ExpectedVersion == "" && p.ExpectedHomes == nil {
			return errStaleConfirmation
		}
	} else if p.ExpectedVersion != version {
		return errStaleConfirmation
	}
	return nil
}

// Choosing a cloud account may also turn hosting back on. Starting it changes
// the version, so do both under one opMu hold after the version was checked.
func (c *Core) startHostingForChoice(ctx context.Context, raw json.RawMessage) error {
	var p struct{ Source, ID, HostingIntent string }
	if json.Unmarshal(raw, &p) != nil || p.HostingIntent == "" {
		return nil
	}
	if p.Source != "cloud" || p.ID == "" || p.HostingIntent != "session" && p.HostingIntent != "auto" {
		return errors.New("无效托管选项")
	}
	intent, _ := json.Marshal(map[string]string{"intent": p.HostingIntent})
	_, err := c.lifecycleCall(ctx, "set_hosting_intent", intent)
	return err
}

func (c *Core) requireUnbound() error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	c.mu.Lock()
	cfg, d := c.cfg, c.daemon
	c.mu.Unlock()
	st, pending, _, _ := d.LocalRuntimeInfo()
	if c.life.PendingReturn != nil || c.life.TargetGrant != nil || c.life.Op != nil || len(c.life.Conflicts) > 0 || pending || st.GrantID != "" || cfg.DeviceID != "" || cfg.TenantID != "" || cfg.Username != "" {
		return errors.New("本机已绑定或有待清理事务，请先退出并完成清理")
	}
	for _, path := range []string{c.tokenPath, c.identityPath, c.identityPath + ".pending", c.identityPath + ".pending.json", d.offlineParkPath()} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.New("本机仍有身份材料，请先核实并退出清理")
		}
	}
	return nil
}

type ExitStatus struct {
	LocalCleaned bool   `json:"localCleaned"`
	CloudStatus  string `json:"cloudStatus"`
	SystemStatus string `json:"systemStatus"`
}
