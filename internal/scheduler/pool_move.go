package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// How often the plan is asked for before a move gives up, and how long it waits
// in between.
const (
	planTries = 3
	planPause = time.Second
)

// MoveExclusive puts the account of an expired card into a pool, with the login
// that the administrator has just made. If it does not come to that, the login
// is revoked again and the card stays as it is.
func (c *Coordinator) MoveExclusive(ctx context.Context, id string, to store.MoveTarget, res *oauth.AuthResult, actor, detail string, guard store.LoginGuard) (store.AccountDeletion, error) {
	defer c.lockAccount(id)()
	ui := res.UserInfo
	in := store.AccountUpsertInput{Login: &guard, Email: ui.Email, ChatGPTAccountID: ui.ChatGPTAccountID, ChatGPTUserID: ui.ChatGPTUserID,
		OrgID: ui.OrgID, ATExpiresAt: res.ATExpiresAt, Bundle: res.Bundle, Detail: detail, Actor: actor}
	done, err := c.moveLocked(ctx, id, to, res, in)
	if err == nil {
		return done, nil
	}
	if dropped, dropErr := c.store.DropLogin(id, in); dropErr != nil {
		c.reportError(id, "未能撤销没有用上的登录")
	} else if dropped {
		c.WakeRevocations()
	}
	return done, err
}

func (c *Coordinator) moveLocked(ctx context.Context, id string, to store.MoveTarget, res *oauth.AuthResult, in store.AccountUpsertInput) (store.AccountDeletion, error) {
	var none store.AccountDeletion
	if err := c.store.CheckMovable(id); err != nil {
		return none, err
	}
	a, err := c.store.Exclusive(id)
	if err != nil {
		return none, err
	}
	access := oauth.ExtractUserInfo("", in.Bundle.AccessToken)
	if !strings.EqualFold(in.Email, a.Email) || a.AccountID != "" && a.AccountID != in.ChatGPTAccountID ||
		access.ChatGPTAccountID != "" && access.ChatGPTAccountID != in.ChatGPTAccountID ||
		access.ChatGPTUserID != "" && access.ChatGPTUserID != in.ChatGPTUserID ||
		access.Email != "" && !strings.EqualFold(access.Email, in.Email) {
		return none, fmt.Errorf("%w: 登录的不是这个账号，请核对邮箱和工作区", store.ErrConflict)
	}
	plan, usage, err := c.readPlan(ctx, in, cmp.Or(res.UserInfo.PlanType, access.PlanType))
	if err != nil {
		return none, err
	}
	in.PlanType = plan
	done, err := c.store.MoveToPool(id, store.PoolMove{MoveTarget: to, Login: in, Quota: usage})
	if err != nil {
		return none, err
	}
	c.clearFailure(id)
	c.WakeRevocations()
	c.emitQuotaSample(done.MovedTo.AccountID, c.store.Now().Unix(), usage)
	return done, nil
}

// readPlan asks OpenAI what the account is now. The login names a plan as well.
// It fills in for an answer that leaves the plan out, and both have to be paid.
func (c *Coordinator) readPlan(ctx context.Context, in store.AccountUpsertInput, claimed string) (string, store.QuotaSnapshot, error) {
	unknown := fmt.Errorf("%w: 暂时读不到套餐，请稍后再试", store.ErrConflict)
	for try := 1; ; try++ {
		usage, err := c.oauth.FetchUsageResult(ctx, in.Bundle.AccessToken, in.ChatGPTAccountID, "")
		if err == nil && !usage.IdentityMalformed {
			if usage.AccountID != "" && usage.AccountID != in.ChatGPTAccountID || usage.Email != "" && !strings.EqualFold(usage.Email, in.Email) {
				return "", store.QuotaSnapshot{}, fmt.Errorf("%w: 登录的不是这个账号，请核对邮箱和工作区", store.ErrConflict)
			}
			plan := cmp.Or(strings.TrimSpace(usage.PlanType), strings.TrimSpace(claimed))
			for _, p := range []string{plan, claimed} {
				if p != "" && store.ExclusivePlan(p) == "" {
					return "", store.QuotaSnapshot{}, fmt.Errorf("%w: %s", store.ErrConflict, otherPlan(p))
				}
			}
			if plan == "" {
				return "", store.QuotaSnapshot{}, unknown
			}
			return plan, usage.Quota, nil
		}
		if err != nil && blocked(err) {
			return "", store.QuotaSnapshot{}, fmt.Errorf("%w: %s", store.ErrConflict, store.NoteBlocked)
		}
		var up *oauth.UpstreamError
		if try == planTries || errors.As(err, &up) && up.Status == http.StatusUnauthorized {
			return "", store.QuotaSnapshot{}, unknown
		}
		select {
		case <-ctx.Done():
			return "", store.QuotaSnapshot{}, unknown
		case <-time.After(planPause):
		}
	}
}

func otherPlan(plan string) string {
	names := map[string]string{"free": "免费版", "go": " Go 套餐", "team": " Team 套餐", "business": " Business 套餐", "enterprise": " Enterprise 套餐", "edu": " Edu 套餐"}
	if name := names[strings.ToLower(strings.TrimSpace(plan))]; name != "" {
		return "这个账号现在是" + name + "。"
	}
	return "这个账号现在不是 Plus 或 Pro。"
}
