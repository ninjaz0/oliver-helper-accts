package server

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/oauth"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type deviceFlow struct {
	ID              string
	Label           string
	ProxyURL        string
	DispatchMode    string
	MaxShared       int
	ReauthAccountID string
	exclusive       *exclusiveTarget
	UserCode        string
	VerificationURL string
	IntervalSec     int
	ExpiresAt       time.Time

	Status    string // pending | completing | completed | failed | cancelled
	AccountID string
	Email     string
	PlanType  string
	Error     string

	cancel context.CancelFunc
}

type pkceFlow struct {
	ID              string
	Label           string
	ProxyURL        string
	DispatchMode    string
	MaxShared       int
	ReauthAccountID string
	State           string
	CodeVerifier    string
	RedirectURI     string
	ExpiresAt       time.Time
}

type flowManager struct {
	closed            bool
	wg                sync.WaitGroup
	mu                sync.Mutex
	devices           map[string]*deviceFlow
	pkces             map[string]*pkceFlow
	startingExclusive map[string]bool
}

func newFlowManager() *flowManager {
	return &flowManager{
		devices:           make(map[string]*deviceFlow),
		pkces:             make(map[string]*pkceFlow),
		startingExclusive: make(map[string]bool),
	}
}

func (m *flowManager) cleanupLocked(now time.Time) {
	for id, f := range m.devices {
		if now.After(f.ExpiresAt.Add(10 * time.Minute)) {
			if f.cancel != nil {
				f.cancel()
			}
			delete(m.devices, id)
		}
	}
	for id, f := range m.pkces {
		if now.After(f.ExpiresAt) {
			delete(m.pkces, id)
		}
	}
}

// CancelAll cancels all pending background device-login pollers (used during server shutdown).
func (m *flowManager) CancelAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	clear(m.pkces)
	for _, f := range m.devices {
		if f.Status == "pending" {
			f.Status = "cancelled"
			if f.cancel != nil {
				f.cancel()
			}
		}
	}
}

func (m *flowManager) cancelAccount(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range m.devices {
		if f.ReauthAccountID != id && (f.exclusive == nil || f.exclusive.id != id) {
			continue
		}
		if f.Status == "pending" || f.Status == "completing" {
			f.Status = "failed"
			f.Error = "账号已删除，请刷新列表"
			if f.cancel != nil {
				f.cancel()
			}
		}
	}
	for k, f := range m.pkces {
		if f.ReauthAccountID == id {
			delete(m.pkces, k)
		}
	}
}

// cancelDeviceFlow atomically cancels a device flow only if it is still pending.
// Returns true if the flow was cancelled (or already cancelled), false if already completing/completed.
func (m *flowManager) cancelDeviceFlow(flowID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.devices[flowID]
	if !ok {
		return true
	}
	if f.Status == "pending" {
		f.Status = "cancelled"
		if f.cancel != nil {
			f.cancel()
		}
		return true
	}
	return f.Status == "cancelled"
}

// claimDeviceFlowForCompletion atomically transitions pending -> completing so a concurrent
// cancel cannot race with OAuth token exchange and vault persistence.
func (m *flowManager) claimDeviceFlowForCompletion(flowID string) (label, proxy, dispatchMode string, maxShared int, reauthID string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, exists := m.devices[flowID]
	if !exists || f.Status != "pending" {
		return "", "", "", 0, "", false
	}
	f.Status = "completing"
	return f.Label, f.ProxyURL, f.DispatchMode, f.MaxShared, f.ReauthAccountID, true
}

// claimPKCEFlow atomically claims and removes a non-expired PKCE flow so concurrent
// completion requests cannot redeem the same flow twice.
func (m *flowManager) claimPKCEFlow(flowID string, now time.Time) (*pkceFlow, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pf, ok := m.pkces[flowID]
	if !ok {
		return nil, false
	}
	delete(m.pkces, flowID)
	if now.After(pf.ExpiresAt) {
		return nil, false
	}
	return pf, true
}

func (s *Server) startDeviceFlow(ctx context.Context, label, proxyURL, dispatchMode string, maxShared int, reauthAccountID string, exclusive *exclusiveTarget) (*deviceFlow, error) {
	if exclusive != nil {
		release, err := s.reserveExclusiveStart(exclusive)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	if reauthAccountID != "" {
		acc, err := s.store.GetAccount(reauthAccountID)
		if err != nil {
			return nil, err
		}
		if proxyURL == "" || proxyURL == oauth.RedactProxyURL(acc.ProxyURL) {
			proxyURL = acc.ProxyURL
		}
		if label == "" {
			label = acc.Label
		}
	}
	ch, err := s.oauth.StartDeviceAuth(ctx, proxyURL)
	if err != nil {
		return nil, err
	}

	flowCtx, cancel := context.WithDeadline(context.Background(), ch.ExpiresAt)
	f := &deviceFlow{
		ID:              store.NewID("flow"),
		Label:           label,
		ProxyURL:        proxyURL,
		DispatchMode:    dispatchMode,
		MaxShared:       maxShared,
		ReauthAccountID: reauthAccountID,
		exclusive:       exclusive,
		UserCode:        ch.UserCode,
		VerificationURL: ch.VerificationURL,
		IntervalSec:     ch.IntervalSec,
		ExpiresAt:       ch.ExpiresAt,
		Status:          "pending",
		cancel:          cancel,
	}

	s.flows.mu.Lock()
	s.flows.cleanupLocked(s.store.Now())
	if s.flows.closed {
		s.flows.mu.Unlock()
		cancel()
		return nil, context.Canceled
	}
	if exclusive != nil {
		// Exclude concurrent cancellation between the final check and
		// registering the poller. An invalidated target gets no device code.
		if err := s.validateExclusiveStart(exclusive); err != nil {
			s.flows.mu.Unlock()
			cancel()
			return nil, err
		}
		for _, old := range s.flows.devices {
			if old.exclusive == nil || old.exclusive.id != exclusive.id {
				continue
			}
			if old.Status == "completing" || (old.Status == "pending" && old.exclusive.session != exclusive.session) {
				s.flows.mu.Unlock()
				cancel()
				return nil, errExclusiveFlowInProgress
			}
			if old.Status == "pending" {
				old.Status = "cancelled"
				old.cancel()
			}
		}
	}
	if reauthAccountID != "" {
		if _, err := s.store.GetAccount(reauthAccountID); err != nil {
			s.flows.mu.Unlock()
			cancel()
			return nil, err
		}
	}
	s.flows.devices[f.ID] = f
	s.flows.wg.Go(func() {
		defer s.errors.RecoverGo("flows")
		defer cancel()
		s.pollDeviceFlow(flowCtx, f.ID, ch.DeviceAuthID, ch.UserCode, proxyURL, time.Duration(ch.IntervalSec)*time.Second, exclusive)
	})
	s.flows.mu.Unlock()
	return f, nil
}

func (s *Server) pollDeviceFlow(ctx context.Context, flowID, deviceAuthID, userCode, proxyURL string, interval time.Duration, exclusive *exclusiveTarget) {
	if interval < 2*time.Second {
		interval = 2 * time.Second
	}
	misses := 0
	for {
		select {
		case <-ctx.Done():
			s.flows.mu.Lock()
			if f, ok := s.flows.devices[flowID]; ok && f.Status == "pending" {
				if ctx.Err() == context.DeadlineExceeded {
					f.Status = "failed"
					f.Error = "设备码已过期，请重新发起登录"
				} else {
					f.Status = "cancelled"
				}
			}
			s.flows.mu.Unlock()
			return
		case <-time.After(interval):
		}

		res, err := s.oauth.PollDeviceAuthOnce(ctx, deviceAuthID, userCode, proxyURL)
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			misses++
			if misses >= 5 {
				if exclusive != nil {
					s.finishDeviceFlowError(flowID, "暂时无法确认授权状态，请重新授权")
				} else {
					s.finishDeviceFlowError(flowID, fmt.Sprintf("轮询设备码授权失败: %v", err))
				}
				return
			}
			continue
		}
		misses = 0
		if res.Pending {
			continue
		}

		// Atomically claim pending -> completing before exchanging authorization code.
		label, proxy, dispatchMode, maxSh, reauthID, claimed := s.flows.claimDeviceFlowForCompletion(flowID)
		if !claimed {
			return
		}

		// Protect token exchange & vault persistence from request/poller ctx cancellation.
		exCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		authRes, err := s.oauth.ExchangeDeviceCode(exCtx, res.AuthorizationCode, res.CodeVerifier, proxy)
		cancel()
		if err != nil {
			if exclusive != nil {
				s.finishDeviceFlowError(flowID, "未能完成授权，请核对登录后重试")
			} else {
				s.finishDeviceFlowError(flowID, fmt.Sprintf("换取 OAuth 令牌失败: %v", err))
			}
			return
		}

		if exclusive != nil {
			s.finishExclusiveFlow(flowID, exclusive, authRes)
			return
		}

		accID, prevRT, wipedDevices, err := s.coord.UpsertReauthAccount(store.AccountUpsertInput{
			ReauthAccountID:  reauthID,
			Label:            label,
			Email:            authRes.UserInfo.Email,
			ChatGPTAccountID: authRes.UserInfo.ChatGPTAccountID,
			ChatGPTUserID:    authRes.UserInfo.ChatGPTUserID,
			OrgID:            authRes.UserInfo.OrgID,
			PlanType:         authRes.UserInfo.PlanType,
			DispatchMode:     dispatchMode,
			SetDispatchMode:  dispatchMode != "",
			ProxyURL:         proxy,
			MaxShared:        maxSh,
			SetMaxShared:     maxSh > 0,
			ATExpiresAt:      authRes.ATExpiresAt,
			Bundle:           authRes.Bundle,
			SourceKind:       "login",
			Detail:           "通过设备码完成 OAuth 授权",
			Actor:            "platform",
		})
		if err != nil {
			s.finishDeviceFlowError(flowID, fmt.Sprintf("写入保险库失败: %v", err))
			return
		}

		s.postReloginCleanup(accID, prevRT, proxy, wipedDevices)
		s.finishDeviceFlow(flowID, accID, authRes.UserInfo.Email, authRes.UserInfo.PlanType)
		return
	}
}

func (s *Server) finishDeviceFlow(flowID, id, email, plan string) {
	s.flows.mu.Lock()
	defer s.flows.mu.Unlock()
	if cur := s.flows.devices[flowID]; cur != nil && cur.Status == "completing" {
		cur.Status = "completed"
		cur.AccountID = id
		cur.Email = email
		cur.PlanType = plan
		if cur.cancel != nil {
			cur.cancel()
		}
	}
}

func (s *Server) finishDeviceFlowError(flowID, msg string) {
	s.flows.mu.Lock()
	defer s.flows.mu.Unlock()
	if f, ok := s.flows.devices[flowID]; ok && (f.Status == "pending" || f.Status == "completing") {
		f.Status = "failed"
		f.Error = oauth.SanitizeText(msg)
		if f.cancel != nil {
			f.cancel()
		}
	}
}

func (s *Server) startPKCEFlow(label, proxyURL, dispatchMode string, maxShared int, reauthAccountID string) (*pkceFlow, *oauth.PKCEChallenge, error) {
	if reauthAccountID != "" {
		acc, err := s.store.GetAccount(reauthAccountID)
		if err != nil {
			return nil, nil, err
		}
		if proxyURL == "" || proxyURL == oauth.RedactProxyURL(acc.ProxyURL) {
			proxyURL = acc.ProxyURL
		}
		if label == "" {
			label = acc.Label
		}
	}
	ch, err := s.oauth.StartPKCE()
	if err != nil {
		return nil, nil, err
	}
	pf := &pkceFlow{
		ID:              store.NewID("pkce"),
		Label:           label,
		ProxyURL:        proxyURL,
		DispatchMode:    dispatchMode,
		MaxShared:       maxShared,
		ReauthAccountID: reauthAccountID,
		State:           ch.State,
		CodeVerifier:    ch.CodeVerifier,
		RedirectURI:     ch.RedirectURI,
		ExpiresAt:       ch.ExpiresAt,
	}
	s.flows.mu.Lock()
	s.flows.cleanupLocked(s.store.Now())
	if s.flows.closed {
		s.flows.mu.Unlock()
		return nil, nil, context.Canceled
	}
	if reauthAccountID != "" {
		if _, err := s.store.GetAccount(reauthAccountID); err != nil {
			s.flows.mu.Unlock()
			return nil, nil, err
		}
	}
	s.flows.pkces[pf.ID] = pf
	s.flows.mu.Unlock()
	return pf, ch, nil
}
