package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) loginCard(id string) (store.ExclusiveCard, error) {
	card, err := s.store.Exclusive(id)
	if err == nil && card.Status != "pending" && card.Status != "needs_relogin" {
		err = fmt.Errorf("%w: 账号已授权或已到期，请刷新列表", store.ErrConflict)
	}
	return card, err
}

func (s *Server) validateLogin(work loginWork) error {
	if err := s.store.CheckLogin(work.guard, work.target.reauthID); err != nil {
		return err
	}
	if work.target.exclusiveID == "" {
		return nil
	}
	if work.move != nil {
		return s.store.CheckMovable(work.target.exclusiveID)
	}
	card, err := s.loginCard(work.target.exclusiveID)
	if err != nil {
		return err
	}
	if work.generation != card.Generation {
		return fmt.Errorf("%w: 账号授权已变更，请刷新列表", store.ErrConflict)
	}
	return nil
}

// Record failures only if this operation still owns the transition. A late
// provider error must never undo a cancellation, replacement or commit.
func (m *flowManager) fail(f *loginFlow, phase string, reply *loginReply) *loginReply {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f.status == phase {
		m.finishLocked(f, "failed", reply.reason, reply.message)
	}
	return reply
}

func (s *Server) prepareLogin(ctx context.Context, f *loginFlow, pool poolOptions, actor string) *loginReply {
	m := s.flows
	defer m.fail(f, "starting", loginError(500, "start_failed", "授权准备中断，请重新发起"))
	work := loginWork{target: f.target, actor: actor, pool: pool, move: f.move}
	deadline := f.expires
	var original store.Account
	if f.move != nil {
		if err := s.store.RehearseMove(f.target.exclusiveID, *f.move); err != nil {
			return m.fail(f, "starting", loginStoreError(err))
		}
	} else if f.target.exclusiveID != "" {
		card, err := s.loginCard(f.target.exclusiveID)
		if err != nil {
			return m.fail(f, "starting", loginStoreError(err))
		}
		work.generation = card.Generation
		// A card in stock has no end yet.
		if card.EndsAt != "" {
			ends, err := time.Parse(time.RFC3339, card.EndsAt)
			if err != nil {
				return m.fail(f, "starting", loginStoreError(err))
			}
			if ends.Before(deadline) {
				deadline = ends
			}
		}
	} else if f.target.reauthID != "" {
		var err error
		original, err = s.store.GetAccount(f.target.reauthID)
		if err != nil {
			return m.fail(f, "starting", loginStoreError(err))
		}
		if pool.ProxyURL == "" || pool.ProxyURL == oauth.RedactProxyURL(original.ProxyURL) {
			work.pool.ProxyURL = original.ProxyURL
		}
	}
	work.guard = store.NewLoginGuard(f.request.session, original)
	if err := s.store.CheckLogin(work.guard, work.target.reauthID); err != nil {
		return m.fail(f, "starting", loginStoreError(err))
	}

	var device *oauth.DeviceAuthChallenge
	var link *oauth.PKCEChallenge
	var err error
	if f.method == deviceMethod {
		device, err = s.oauth.StartDeviceAuth(ctx, work.pool.ProxyURL)
		if err == nil && device.ExpiresAt.Before(deadline) {
			deadline = device.ExpiresAt
		}
	} else {
		link, err = s.oauth.StartPKCE()
		if err == nil && link.ExpiresAt.Before(deadline) {
			deadline = link.ExpiresAt
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// Revalidate after the network call, even if logout or deletion
	// cancelled the HTTP request while we waited for a device code.
	if check := s.validateLogin(work); check != nil {
		reply := loginStoreError(check)
		if f.status == "starting" {
			m.finishLocked(f, "failed", reply.reason, reply.message)
		}
		return reply
	}
	if f.status != "starting" || m.closed || ctx.Err() != nil {
		return loginError(409, "start_cancelled", "本次授权已停止，请核对进度")
	}
	if err != nil {
		msg := "暂时无法生成授权链接，请稍后重试"
		if f.method == deviceMethod {
			msg = "上游未返回设备码，请确认该账号已启用设备码登录后重试"
			var network *oauth.RequestError
			if errors.As(err, &network) {
				msg = "服务器无法连接授权服务，请检查服务器网络后重试"
				if f.target.exclusiveID != "" && f.move == nil {
					msg += "。资料已保存，无需重新录入"
				}
			}
		}
		m.finishLocked(f, "failed", "start_failed", msg)
		return loginError(502, "start_failed", msg)
	}
	f.expires = deadline
	m.expireLocked(f)
	if f.status != "starting" {
		return loginError(409, "expired", "授权已过期，请刷新列表")
	}
	if f.replace != "" {
		old := m.replacementLocked(f)
		if old == nil {
			m.finishLocked(f, "failed", "flow_changed", "原授权已结束或正在处理，请核对进度")
			return loginError(409, "flow_changed", f.message)
		}
		if old.work.guard != work.guard || old.work.generation != work.generation {
			m.finishLocked(f, "failed", "target_changed", "原授权已变更，请核对进度")
			return loginError(409, "target_changed", f.message)
		}
		m.finishLocked(old, "cancelled", "replaced", "")
	}
	f.cancel()
	f.cancel = nil
	f.status, f.work = "pending", work
	m.scheduleLocked(f)
	out := f.progress()
	if link != nil {
		f.state, f.work.verifier, f.work.redirect = link.State, link.CodeVerifier, link.RedirectURI
		out["authorizeUrl"], out["redirectUri"] = link.AuthorizeURL, link.RedirectURI
	} else {
		f.userCode, f.verificationURL = device.UserCode, device.VerificationURL
		out["userCode"], out["verificationUrl"], out["intervalSec"] = device.UserCode, device.VerificationURL, device.IntervalSec
		poll, cancel := context.WithCancel(context.Background())
		f.cancel = cancel
		m.wg.Go(func() {
			defer s.errors.RecoverGo("flows")
			defer cancel()
			s.pollDeviceFlow(poll, f, work, device)
		})
	}
	return &loginReply{code: 200, body: out}
}

func (s *Server) pollDeviceFlow(ctx context.Context, f *loginFlow, work loginWork, ch *oauth.DeviceAuthChallenge) {
	m := s.flows
	defer m.fail(f, "pending", loginError(502, "poll_failed", "暂时无法确认设备码授权，请重新发起"))
	interval := time.Duration(min(900, max(2, ch.IntervalSec))) * time.Second
	delay := interval
	misses := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if err := s.validateLogin(work); err != nil {
			m.fail(f, "pending", loginStoreError(err))
			return
		}
		result, err := s.oauth.PollDeviceAuthOnce(ctx, ch.DeviceAuthID, ch.UserCode, work.pool.ProxyURL)
		if err != nil {
			misses++
			delay = max(interval, min(30*time.Second, interval<<misses))
			if misses >= 5 {
				return
			}
			continue
		}
		misses = 0
		delay = max(interval, result.RetryAfter)
		if result.Pending {
			continue
		}
		m.mu.Lock()
		claimed, ok := m.claimLocked(f, "")
		m.mu.Unlock()
		if ok {
			claimed.verifier = result.CodeVerifier
			s.exchangeLogin(f, claimed, result.AuthorizationCode)
		}
		return
	}
}

// Only the successful claimant calls this. From this point browser
// disconnects cannot interrupt a rotation. Logout still fences the write.
func (s *Server) exchangeLogin(f *loginFlow, work loginWork, code string) *loginReply {
	m := s.flows
	defer m.fail(f, "completing", loginError(500, "check_result", "请刷新列表核对授权结果"))
	if err := s.validateLogin(work); err != nil {
		return m.fail(f, "completing", loginStoreError(err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var res *oauth.AuthResult
	var err error
	detail := "通过设备码完成 OAuth 授权"
	if f.method == linkMethod {
		detail = "通过 1455 PKCE 回调完成 OAuth 授权"
		res, err = s.oauth.ExchangeAuthCode(ctx, code, work.verifier, work.redirect, work.pool.ProxyURL)
	} else {
		res, err = s.oauth.ExchangeDeviceCode(ctx, code, work.verifier, work.pool.ProxyURL)
	}
	cancel()
	if err != nil {
		return m.fail(f, "completing", loginError(502, "exchange_failed", "未能完成授权，请核对账号和工作区后重新发起"))
	}
	ui := res.UserInfo
	id := work.target.exclusiveID
	var prev string
	var devices []string
	reason := ""
	if work.move != nil {
		probe, stop := context.WithTimeout(context.Background(), 40*time.Second)
		defer stop()
		moved, err := s.coord.MoveExclusive(probe, id, *work.move, res, work.actor, detail, work.guard)
		if err != nil {
			reply := moveError(err)
			if reply.reason != "check_result" {
				s.noteMoveFailure(id, work.actor, reply.message)
			}
			return m.fail(f, "completing", reply)
		}
		s.afterMove(moved)
		id = moved.MovedTo.AccountID
	} else if id != "" {
		probe, stop := context.WithTimeout(context.Background(), 25*time.Second)
		defer stop()
		saved, err := s.coord.CompleteExclusive(probe, id, work.generation, res, work.actor, work.guard)
		if !saved {
			return m.fail(f, "completing", loginStoreError(err))
		}
		if err != nil {
			reason = "quota_unconfirmed"
		}
	} else {
		p := work.pool
		id, prev, devices, err = s.coord.UpsertReauthAccount(store.AccountUpsertInput{
			Login: &work.guard, ReauthAccountID: p.ReauthAccountID, Label: p.Label, Email: ui.Email,
			ChatGPTAccountID: ui.ChatGPTAccountID, ChatGPTUserID: ui.ChatGPTUserID, OrgID: ui.OrgID, PlanType: ui.PlanType,
			DispatchMode: p.DispatchMode, SetDispatchMode: p.DispatchMode != "", ProxyURL: p.ProxyURL,
			MaxShared: p.MaxShared, SetMaxShared: p.MaxShared > 0, ATExpiresAt: res.ATExpiresAt, Bundle: res.Bundle,
			SourceKind: "login", Detail: detail, Actor: work.actor,
		})
		if err != nil {
			return m.fail(f, "completing", loginStoreError(err))
		}
	}
	m.mu.Lock()
	f.accountID, f.email, f.plan = id, ui.Email, ui.PlanType
	m.finishLocked(f, "completed", reason, "")
	m.mu.Unlock()
	if work.target.exclusiveID == "" {
		s.postReloginCleanup(id, prev, work.pool.ProxyURL, devices)
	}
	return &loginReply{code: 200, body: map[string]any{"ok": true, "accountId": id, "email": ui.Email, "planType": ui.PlanType}}
}
