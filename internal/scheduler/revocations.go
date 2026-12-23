package scheduler

import (
	"context"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// WakeRevocations is a hint only. Jobs are durable before this is called.
func (c *Coordinator) WakeRevocations() {
	select {
	case c.revokeWake <- struct{}{}:
	default:
	}
}

func (c *Coordinator) lockLogin(token string) func() {
	return c.lockKey("import:" + store.HashSHA256(strings.TrimSpace(token)))
}

func (c *Coordinator) runRevocations(ctx context.Context) {
	if c.Recorder != nil {
		defer c.Recorder.RecoverGo("revocations")
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil {
			did, err := c.store.ProcessRevocation(ctx, func(ctx context.Context, token, proxy string) error {
				defer c.lockLogin(token)()
				return c.oauth.Revoke(ctx, token, proxy)
			})
			if err == nil && !did {
				did, err = c.store.ProcessLoginRevocation(ctx, func(ctx context.Context, token string) error {
					defer c.lockLogin(token)()
					return c.oauth.Revoke(ctx, token, "")
				})
			}
			if err != nil && ctx.Err() == nil {
				c.reportError("", "无法处理账号撤销队列")
			}
			if err != nil || !did {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-c.revokeWake:
		}
	}
}

// Only a response to an in-flight, server-owned rotation is eligible. A
// mismatched workspace, user or login generation must not affect another login.
func (c *Coordinator) revokeDeletedRotation(id string, gen int64, account, user, proxy string, res *oauth.AuthResult) {
	if !res.RotatedRT || !res.Bundle.HasRefreshToken() || account == "" || user == "" ||
		res.UserInfo.ChatGPTAccountID != account || res.UserInfo.ChatGPTUserID != user ||
		(res.Bundle.ChatGPTAccountID != "" && res.Bundle.ChatGPTAccountID != account) {
		return
	}
	queued, err := c.store.QueueDeletedRotation(id, gen, account, user, res.Bundle.RefreshToken, proxy)
	if err != nil {
		c.reportError(id, "未能保存删除期间的上游撤销请求")
	}
	if queued {
		c.WakeRevocations()
	}
}
