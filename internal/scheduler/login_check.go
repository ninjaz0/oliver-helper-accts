package scheduler

import (
	"context"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

const (
	loginCheckBatch   = 20
	loginCheckTimeout = 12 * time.Second
)

// WakeLoginChecks has uploaded sign-ins looked at now. Nobody waits for that.
func (c *Coordinator) WakeLoginChecks() {
	select {
	case c.checkWake <- struct{}{}:
	default:
	}
}

func (c *Coordinator) runLoginChecks(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.RefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.checkWake:
		case <-ticker.C:
		}
		c.CheckOwnLogins(ctx)
	}
}

// CheckOwnLogins looks once at the quota with each sign-in that a computer has
// uploaded and that the server has not seen working yet. A failure only means
// another look later: the computer goes on with its sign-in in any case.
func (c *Coordinator) CheckOwnLogins(ctx context.Context) {
	due, err := c.store.LoginsToCheck(loginCheckBatch)
	if err != nil {
		c.reportError("", "无法读取待核实的登录")
		return
	}
	for _, ref := range due {
		if ctx.Err() != nil {
			return
		}
		if err := c.checkOwnLogin(ctx, ref); err != nil && ctx.Err() == nil {
			c.reportError(ref.CardID, "登录核实失败")
		}
	}
}

func (c *Coordinator) checkOwnLogin(ctx context.Context, ref store.LoginRef) error {
	defer c.lockAccount(ref.CardID)()
	logins, err := c.store.OwnLogins(ref.CardID)
	if err != nil {
		return err
	}
	for _, l := range logins {
		if l.ID != ref.ID {
			continue
		}
		call, cancel := context.WithTimeout(ctx, loginCheckTimeout)
		res, err := c.oauth.FetchUsageResult(call, l.Bundle.AccessToken, l.AccountID, "")
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if blocked(err) {
			if _, err := c.store.ConfirmFault(l, "blocked"); err != nil {
				return err
			}
		}
		// Another plan is not judged here. The computer reads its quota right
		// after the sign-in, and VerifyOwnPlan looks into what it reports.
		return c.store.LoginChecked(l, err == nil && namesAccount(res, l.Email))
	}
	return nil
}

// namesAccount reports whether OpenAI itself said whose quota this is. What the
// tokens say about it was uploaded with them.
func namesAccount(res oauth.UsageResult, email string) bool {
	return !res.IdentityMalformed && res.Email != "" && strings.EqualFold(res.Email, strings.TrimSpace(email))
}
