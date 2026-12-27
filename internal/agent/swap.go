package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

var errStateUnauthorized = errors.New("设备登录凭证无效，请重新登录")

// RemoteSwapState is the access-mode part of GET /agent/v1/state.
type RemoteSwapState struct {
	TenantAccessMode string `json:"tenantAccessMode"`
	CanRequestSwap   bool   `json:"canRequestSwap"`
	PendingSwap      bool   `json:"pendingSwap"`
}

// RemoteDeviceProfile is the non-sensitive tenant/device profile part of GET /agent/v1/state.
type RemoteDeviceProfile struct {
	TenantID   string `json:"tenantId"`
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"name"`
	TenantName string `json:"tenantName"`
	Username   string `json:"username"`
}

// RemoteDeviceState is the subset of GET /agent/v1/state the local UI needs.
type RemoteDeviceState struct {
	invalidBulletins bool
	bulletins        bulletinFields
	*store.ExclusiveState
	QuotaWanted    []string                `json:"exclusiveQuotaWanted"`
	Grants         []store.DeviceGrantView `json:"grants"`
	Budgets        []RemoteBudget          `json:"budgets"`
	BudgetResumeID string                  `json:"budgetResumeId"`
	BudgetCleanup  []budgetCleanup         `json:"budgetCleanup"`
	ServerTime     string                  `json:"serverTime"`
	ClientUpdate   *UpdatePolicy           `json:"clientUpdate"`
	Shop           bool                    `json:"shop"`
	RenewOrders    map[string]string       `json:"renewOrders"`
	Address        *AddressQuality         `json:"ip"`
	Pause          *AddressPause           `json:"ipPause"`
	SigninPause    *AddressPause           `json:"ipSignin"`
	RemoteDeviceProfile
	RemoteSwapState
	// revoked: a refusal is the server's own word, not one of something in between.
	revoked bool
}

func deviceStateRequest(ctx context.Context, serverURL, local string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(serverURL, "/")+"/agent/v1/state", nil)
	if err != nil {
		return nil, err
	}
	announce(req)
	if local != "" {
		req.Header.Set("X-ACCTS-Local-State", local)
	}
	return req, nil
}

func fetchRemoteDeviceState(ctx context.Context, serverURL string, hc *http.Client, local string) (RemoteDeviceState, error) {
	var out RemoteDeviceState
	req, err := deviceStateRequest(ctx, serverURL, local)
	if err != nil {
		return out, err
	}
	res, err := hc.Do(req)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if err != nil {
		return out, err
	}
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		res.Body = io.NopCloser(bytes.NewReader(body))
		out.revoked = saysRevoked(res)
		return out, errStateUnauthorized
	}
	if len(body) > 2<<20 {
		return out, errors.New("服务端授权列表超过大小限制")
	}
	if res.StatusCode != http.StatusOK {
		return out, fmt.Errorf("查询授权列表失败 (%d): %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, err
	}
	// Optional presentation data must never invalidate an otherwise valid list.
	if json.Unmarshal(body, &out.bulletins) != nil {
		out.invalidBulletins = true
	} else {
		out.bulletins.bound()
	}
	if out.Grants == nil {
		// Every server sends a list, if only an empty one. Without it the
		// answer must not look as if all grants were gone.
		return out, errors.New("服务端返回的授权列表无效")
	}
	if out.TenantAccessMode == "" {
		out.TenantAccessMode = store.AccessPoolFree
	}
	return out, nil
}

// SwapResult is the response of POST /agent/v1/swap-request.
type SwapResult struct {
	Status          string `json:"status"` // auto_approved | pending | waiting
	AutoSwapped     bool   `json:"autoSwapped"`
	Duplicate       bool   `json:"duplicate"`
	NewAccountLabel string `json:"newAccountLabel,omitempty"`
	Message         string `json:"message"`
}

// RequestRemoteSwap calls POST /agent/v1/swap-request.
func RequestRemoteSwap(ctx context.Context, serverURL string, hc *http.Client, reason string) (SwapResult, error) {
	var out SwapResult
	raw, _ := json.Marshal(map[string]string{"reason": strings.TrimSpace(reason)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(serverURL, "/")+"/agent/v1/swap-request", bytes.NewReader(raw))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if res.StatusCode != http.StatusOK {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errBody) == nil && strings.TrimSpace(errBody.Error) != "" {
			return out, errors.New(strings.TrimSpace(errBody.Error))
		}
		return out, fmt.Errorf("申请换号失败 (%d)", res.StatusCode)
	}
	return out, json.Unmarshal(body, &out)
}

// SwapIPCResult is returned by the request_swap IPC command.
type SwapIPCResult struct {
	Status      string        `json:"status"`
	AutoSwapped bool          `json:"autoSwapped"`
	Message     string        `json:"message"`
	Snapshot    LocalSnapshot `json:"snapshot"`
}

func (c *Core) handleRequestSwap(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Reason string `json:"reason"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errors.New("参数格式无效")
		}
	}
	if r := []rune(strings.TrimSpace(p.Reason)); len(r) > 200 {
		p.Reason = string(r[:200])
	}
	c.mu.Lock()
	srvURL := c.cfg.ServerURL
	enrolled := c.isEnrolledLocked()
	var hc *http.Client
	var err error
	if enrolled {
		hc, _, err = c.buildClientLocked()
	}
	c.mu.Unlock()
	if !enrolled || srvURL == "" {
		return nil, errors.New("请先登录")
	}
	if err != nil {
		return nil, err
	}
	defer hc.CloseIdleConnections()
	rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	res, err := RequestRemoteSwap(rctx, srvURL, hc, p.Reason)
	cancel()
	if err != nil {
		c.mu.Lock()
		c.appendLogLocked("error", "申请换号失败: "+err.Error())
		c.mu.Unlock()
		return nil, err
	}
	_, _ = c.refreshCloudGrants(ctx)
	msg := "已提交换号申请，等待管理员审批"
	switch {
	case res.Status == "waiting":
		msg = "号池内暂无可用账号，正在等待补号或额度恢复"
	case res.AutoSwapped:
		msg = "已自动换号"
		if res.NewAccountLabel != "" {
			msg += "：" + res.NewAccountLabel
		}
	case res.Duplicate:
		msg = "换号申请审批中"
	}
	c.mu.Lock()
	c.appendLogLocked("swap", msg)
	c.mu.Unlock()
	snap := c.Snapshot()
	c.emit("snapshot", snap)
	return SwapIPCResult{Status: res.Status, AutoSwapped: res.AutoSwapped, Message: msg, Snapshot: snap}, nil
}
